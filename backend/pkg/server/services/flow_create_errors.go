package services

import (
	"errors"
	"strconv"
	"time"

	"opsagi/pkg/controller"
	"opsagi/pkg/server/response"

	"github.com/gin-gonic/gin"
)

type flowCreateHTTPMapping struct {
	response   *response.HttpError
	retryAfter time.Duration
}

// flowCreateHTTPMappingFor turns the controller's stable create error codes
// into answers a REST caller can act on. Capacity pressure is retryable; an
// idempotency conflict is not.
func flowCreateHTTPMappingFor(err error) (flowCreateHTTPMapping, bool) {
	var createErr *controller.FlowCreateError
	if !errors.As(err, &createErr) {
		return flowCreateHTTPMapping{}, false
	}

	switch createErr.Code {
	case controller.CodeFlowCapacityExceeded:
		return flowCreateHTTPMapping{response: response.ErrFlowsCapacityExceeded, retryAfter: 30 * time.Second}, true
	case controller.CodeFlowCapacityCheck:
		return flowCreateHTTPMapping{response: response.ErrFlowsCapacityUnavailable, retryAfter: 15 * time.Second}, true
	case controller.CodeFlowIdempotency:
		return flowCreateHTTPMapping{response: response.ErrFlowsIdempotencyConflict}, true
	case controller.CodeFlowReservationFailed:
		return flowCreateHTTPMapping{response: response.ErrFlowsCreateFailed, retryAfter: 10 * time.Second}, true
	default:
		return flowCreateHTTPMapping{response: response.ErrFlowsCreateFailed, retryAfter: 10 * time.Second}, true
	}
}

// respondFlowCreateError writes the typed REST answer and reports whether it
// handled the error. The caller keeps its generic 500 path for everything else.
func respondFlowCreateError(c *gin.Context, err error) bool {
	mapping, ok := flowCreateHTTPMappingFor(err)
	if !ok {
		return false
	}
	if mapping.retryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(int(mapping.retryAfter/time.Second)))
	}
	response.Error(c, mapping.response, err)

	return true
}

// flowCreateGQLMappingFor keeps the controller code in the GraphQL extensions
// so the UI can branch on capacity instead of parsing a message.
func flowCreateGQLMappingFor(err error) (message, code string, ok bool) {
	var createErr *controller.FlowCreateError
	if !errors.As(err, &createErr) {
		return "", "", false
	}

	switch createErr.Code {
	case controller.CodeFlowCapacityExceeded:
		return "flow capacity exceeded; retry later", controller.CodeFlowCapacityExceeded, true
	case controller.CodeFlowCapacityCheck:
		return "flow capacity is temporarily unavailable; retry later", controller.CodeFlowCapacityCheck, true
	case controller.CodeFlowIdempotency:
		return "the idempotency key was already used with a different request", controller.CodeFlowIdempotency, true
	case controller.CodeFlowReservationFailed:
		return "the flow could not be created; retry later", controller.CodeFlowReservationFailed, true
	default:
		return "internal server error", gqlCodeInternal, true
	}
}

func flowCreateGQLCodeIsRetryable(code string) bool {
	return code == controller.CodeFlowCapacityExceeded || code == controller.CodeFlowCapacityCheck
}
