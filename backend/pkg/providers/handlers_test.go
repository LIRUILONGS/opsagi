package providers

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"opsagi/pkg/database"
	"opsagi/pkg/providers/pconfig"
	"opsagi/pkg/providers/provider"
	"opsagi/pkg/providers/tester/mock"
	"opsagi/pkg/templates"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vxcontrol/langchaingo/llms"
	"github.com/vxcontrol/langchaingo/llms/streaming"
)

// summarizerBudgetProvider stalls a summarizer call until its context is done,
// the shape of a custom-provider call waiting on a dead model door.
type summarizerBudgetProvider struct {
	*mock.Provider

	delay   time.Duration
	content string
	err     error
	calls   int
}

func (p *summarizerBudgetProvider) CallEx(
	ctx context.Context, _ pconfig.ProviderOptionsType, _ []llms.MessageContent, _ streaming.Callback,
) (*llms.ContentResponse, error) {
	p.calls++
	if p.err != nil {
		return nil, p.err
	}
	if p.delay <= 0 {
		content := p.content
		if content == "" {
			content = "short summary"
		}

		return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: content}}}, nil
	}

	timer := time.NewTimer(p.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		content := p.content
		if content == "" {
			content = "short summary"
		}

		return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: content}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type summarizerBudgetQuerier struct {
	database.Querier

	created int
	msgLogs []database.Msglog
}

func (q *summarizerBudgetQuerier) CreateMsgChain(
	context.Context, database.CreateMsgChainParams,
) (database.Msgchain, error) {
	q.created++

	return database.Msgchain{}, nil
}

func (q *summarizerBudgetQuerier) GetTaskMsgLogs(
	context.Context, sql.NullInt64,
) ([]database.Msglog, error) {
	return q.msgLogs, nil
}

func newSummarizerBudgetFlow(prv *summarizerBudgetProvider) (*flowProvider, *summarizerBudgetQuerier) {
	fp := newFlowProvider()
	db := &summarizerBudgetQuerier{}
	fp.db = db
	fp.Provider = prv
	fp.prompter = templates.NewDefaultPrompter()

	return fp, db
}

func TestSummarizer_HandlerBudgetDegradesAStalledModelCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &summarizerBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			delay:    maxSummarizerModelCallBudget + time.Minute,
		}
		fp, db := newSummarizerBudgetFlow(prv)
		input := "HEAD-EVIDENCE-" + strings.Repeat("x", maxSummarizerFallbackRunes*2) + "-TAIL-EVIDENCE"

		started := time.Now()
		summary, err := fp.GetSummarizeResultHandler(nil, nil)(context.Background(), input)
		elapsed := time.Since(started)

		require.NoError(t, err,
			"a summarizer budget failure must degrade instead of blocking the reporter")
		assert.Equal(t, maxSummarizerModelCallBudget, elapsed,
			"the summarizer must stop exactly at its own wall-clock budget")
		assert.Equal(t, 1, prv.calls, "a stalled door must not be retried inside the summarizer budget")
		assert.Zero(t, db.created, "a failed summarizer must not persist a chain")

		parts := strings.SplitN(summary, "\n", 2)
		require.Len(t, parts, 2, "the degraded summary must have a header and an excerpt")
		assert.Contains(t, parts[0], "[summarizer degraded:")
		assert.Contains(t, parts[0], "summarizer model call budget exhausted")
		assert.LessOrEqual(t, len([]rune(parts[1])), maxSummarizerFallbackRunes,
			"the fallback excerpt must stay bounded")
		assert.Equal(t, maxSummarizerFallbackRunes, len([]rune(parts[1])),
			"a long input must be cut to the fallback excerpt limit")
		assert.Contains(t, parts[1], "HEAD-EVIDENCE-")
		assert.Contains(t, parts[1], "[middle omitted]")
		assert.Contains(t, parts[1], "-TAIL-EVIDENCE")
	})
}

func TestSummarizer_HandlerBudgetDoesNotLimitANormalCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &summarizerBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
		}
		fp, db := newSummarizerBudgetFlow(prv)

		started := time.Now()
		summary, err := fp.GetSummarizeResultHandler(nil, nil)(context.Background(), "result to summarize")
		elapsed := time.Since(started)

		require.NoError(t, err)
		assert.Equal(t, "short summary", summary)
		assert.Zero(t, elapsed, "a quick summarizer must not pay any budget delay")
		assert.Equal(t, 1, prv.calls)
		assert.Equal(t, 1, db.created, "a successful summary must still be persisted")
	})
}

func TestSummarizer_ParentDeadlineWinsOverTheBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &summarizerBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			delay:    20 * time.Minute,
		}
		fp, _ := newSummarizerBudgetFlow(prv)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		started := time.Now()
		_, err := fp.performSummarizerChain(
			ctx, nil, nil, pconfig.OptionsTypeSimple, database.MsgchainTypeSummarizer,
			"system", "user", 10*time.Minute,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotErrorIs(t, err, ErrSummarizerBudget,
			"an operator deadline must stay distinguishable from the internal summarizer budget")
		assert.Equal(t, time.Minute, elapsed)
		assert.Equal(t, 1, prv.calls)
	})
}

func TestSummarizer_ParentCancellationWinsOverTheBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &summarizerBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			delay:    20 * time.Minute,
		}
		fp, _ := newSummarizerBudgetFlow(prv)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(time.Minute, cancel)

		started := time.Now()
		_, err := fp.performSummarizerChain(
			ctx, nil, nil, pconfig.OptionsTypeSimple, database.MsgchainTypeSummarizer,
			"system", "user", 10*time.Minute,
		)
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, ErrSummarizerBudget,
			"flow cancellation must keep its original error semantics")
		assert.Equal(t, time.Minute, elapsed)
		assert.Equal(t, 1, prv.calls)
	})
}

func TestSummarizer_HandlerParentDeadlineIsNotDegraded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prv := &summarizerBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			delay:    20 * time.Minute,
		}
		fp, db := newSummarizerBudgetFlow(prv)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		started := time.Now()
		_, err := fp.GetSummarizeResultHandler(nil, nil)(ctx, "result to summarize")
		elapsed := time.Since(started)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded,
			"an operator deadline must not be replaced with a degraded summary")
		assert.NotErrorIs(t, err, ErrSummarizerBudget)
		assert.Equal(t, time.Minute, elapsed)
		assert.Equal(t, 1, prv.calls)
		assert.Zero(t, db.created)
	})
}

func TestSummarizer_FailureDoesNotBlockReporterPreparation(t *testing.T) {
	t.Run("budget timeout degrades", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			prv := &summarizerBudgetProvider{
				Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
				delay:    maxSummarizerModelCallBudget + time.Minute,
			}
			fp, db := newSummarizerBudgetFlow(prv)
			taskID := int64(7)
			db.msgLogs = []database.Msglog{{
				Type:    database.MsglogTypeAnswer,
				Message: "inspect the failing pod",
				Result:  "raw evidence: pod is in CrashLoopBackOff",
			}}

			started := time.Now()
			summary, err := fp.getTaskMsgLogsSummary(
				context.Background(), taskID, fp.GetSummarizeResultHandler(&taskID, nil),
			)
			elapsed := time.Since(started)

			require.NoError(t, err,
				"the reporter's execution-log summary step must not fail when the summarizer times out")
			assert.Contains(t, summary, "[summarizer degraded:")
			assert.Contains(t, summary, "raw evidence: pod is in CrashLoopBackOff",
				"the reporter must still receive usable execution evidence")
			assert.Equal(t, maxSummarizerModelCallBudget, elapsed)
			assert.Equal(t, 1, prv.calls)
			assert.Zero(t, db.created)
		})
	})

	t.Run("provider error degrades", func(t *testing.T) {
		prv := &summarizerBudgetProvider{
			Provider: mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-5.6-sol"),
			err:      errors.New("API returned unexpected status code: 400"),
		}
		fp, db := newSummarizerBudgetFlow(prv)
		taskID := int64(8)
		db.msgLogs = []database.Msglog{{
			Type:    database.MsglogTypeTerminal,
			Message: "collect cluster events",
			Result:  "raw evidence: image pull failed",
		}}

		summary, err := fp.getTaskMsgLogsSummary(
			context.Background(), taskID, fp.GetSummarizeResultHandler(&taskID, nil),
		)

		require.NoError(t, err,
			"a non-budget summarizer failure must not block reporter preparation")
		assert.Contains(t, summary, "[summarizer degraded:")
		assert.Contains(t, summary, "API returned unexpected status code: 400")
		assert.Contains(t, summary, "raw evidence: image pull failed")
		assert.Equal(t, 1, prv.calls)
		assert.Zero(t, db.created)
	})
}
