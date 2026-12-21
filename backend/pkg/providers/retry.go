package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/vxcontrol/langchaingo/llms"
	"github.com/vxcontrol/langchaingo/llms/reasoning"
)

var vendorStatusPattern = regexp.MustCompile(`API returned unexpected status code: (\d{3})`)

// retryBackoffFactors turns the first retry delay into the capped exponential
// schedule used by both simple and agent chains. With delayBetweenRetries=5s
// this is 5s, 15s, 45s, 90s, 150s, then 150s for any further attempts.
var retryBackoffFactors = [...]int{1, 3, 9, 18, 30}

// retryBackoffDelay returns the wait after the given failed attempt. Attempts
// are 1-based, so the first retry waits one base delay and later retries grow
// to the 30x cap.
func retryBackoffDelay(base time.Duration, failedAttempt int) time.Duration {
	if base <= 0 || failedAttempt <= 0 {
		return 0
	}

	index := failedAttempt - 1
	if index >= len(retryBackoffFactors) {
		index = len(retryBackoffFactors) - 1
	}

	return base * time.Duration(retryBackoffFactors[index])
}

// isDeterministicError reports whether the same request with the same options
// can only fail the same way again.
func isDeterministicError(err error) bool {
	if err == nil {
		return false
	}

	return isLocalRefusal(err) || llms.IsContentFilterError(err) || isRejectedRequestStatus(err)
}

// isLocalRefusal reports whether the library decided the request cannot succeed
// before it reached the network.
func isLocalRefusal(err error) bool {
	var (
		structuredUnsupported *llms.ErrStructuredOutputUnsupported
		structuredConflict    *llms.ErrStructuredOutputConflict
		reasoningOff          *reasoning.ErrReasoningOffUnsupported
		forcedToolUse         *reasoning.ErrForcedToolUseWithThinking
		assistantPrefill      *reasoning.ErrAssistantPrefillUnsupported
		effortHasNoBudget     *reasoning.ErrEffortHasNoBudget
		effortWithTools       *reasoning.ErrEffortWithTools
		budgetUnsupported     *reasoning.ErrThinkingBudgetUnsupported
		thinkingNeedsStream   *reasoning.ErrThinkingRequiresStream
	)

	return errors.As(err, &structuredUnsupported) ||
		errors.As(err, &structuredConflict) ||
		errors.As(err, &reasoningOff) ||
		errors.As(err, &forcedToolUse) ||
		errors.As(err, &assistantPrefill) ||
		errors.As(err, &effortHasNoBudget) ||
		errors.As(err, &effortWithTools) ||
		errors.As(err, &budgetUnsupported) ||
		errors.As(err, &thinkingNeedsStream) ||
		errors.Is(err, llms.ErrStructuredOutputConfig)
}

func isRejectedRequestStatus(err error) bool {
	match := vendorStatusPattern.FindStringSubmatch(err.Error())
	if match == nil {
		return false
	}

	status, convErr := strconv.Atoi(match[1])
	if convErr != nil {
		return false
	}

	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	case http.StatusForbidden:
		// A gateway in front of the model refuses a share of the calls it does not
		// like, and the next attempt of the very same request is answered: a setup
		// call that treats that refusal as final ends the flow over one unlucky
		// request, and nothing about the request made it fail. The body is the
		// gateway's, not the vendor's, so there is no reason to keep the answer.
		return false
	default:
		return status >= 400 && status < 500
	}
}

func retryTransient[T any](ctx context.Context, delay time.Duration, call func() (T, error)) (T, error) {
	var zero T
	for attempt := 1; ; attempt++ {
		result, err := call()
		switch {
		case err == nil:
			return result, nil
		case errors.Is(err, context.DeadlineExceeded):
			// A deadline that has already been reached cannot pass on a retry.
			// Prefer the context error when the caller's context is also done,
			// so cancellation and expiry stay distinguishable.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return zero, ctxErr
			}
			return zero, err
		case errors.Is(err, context.Canceled) || isDeterministicError(err):
			return zero, err
		case attempt == maxRetriesToCallSimpleChain:
			return zero, fmt.Errorf("gave up after %d attempts: %w", attempt, err)
		}

		timer := time.NewTimer(retryBackoffDelay(delay, attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, ctx.Err()
		case <-timer.C:
		}
	}
}
