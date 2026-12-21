package providers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"opsagi/pkg/config"
	"opsagi/pkg/database"
	"opsagi/pkg/providers/provider"
	"opsagi/pkg/providers/tester/mock"
	"opsagi/pkg/templates"
	"opsagi/pkg/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vxcontrol/langchaingo/llms"
)

type taskChainQuerier struct {
	database.Querier

	calls []database.MsgchainType
}

func (q *taskChainQuerier) GetFlowTaskTypeLastMsgChain(
	_ context.Context, arg database.GetFlowTaskTypeLastMsgChainParams,
) (database.Msgchain, error) {
	q.calls = append(q.calls, arg.Type)
	if arg.Type != database.MsgchainTypeGenerator {
		return database.Msgchain{}, sql.ErrNoRows
	}

	chain, err := json.Marshal([]llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, "initial task plan"),
	})
	if err != nil {
		return database.Msgchain{}, err
	}

	return database.Msgchain{ID: 12, Type: arg.Type, Chain: chain}, nil
}

func TestFlowProvider_getTaskMainChain_FallsBackToTheTaskGeneratorChain(t *testing.T) {
	q := &taskChainQuerier{}
	fp := &flowProvider{db: q, flowID: 9}

	chain, err := fp.getTaskMainChain(context.Background(), 7)

	require.NoError(t, err)
	assert.Equal(t, database.MsgchainTypeGenerator, chain.Type)
	assert.Equal(t, []database.MsgchainType{
		database.MsgchainTypeCommander,
		database.MsgchainTypeGenerator,
	}, q.calls, "refiner must read the task-level generator chain when no commander chain exists")
}

// providerTemplateStub resolves the tool call ID template to template, or fails with err.
type providerTemplateStub struct {
	*mock.Provider

	template string
	err      error
}

func (p *providerTemplateStub) GetToolCallIDTemplate(context.Context, templates.Prompter) (string, error) {
	return p.template, p.err
}

func TestProvider_SetProvider_SwitchesOnlyWhenTheNameOrConfigurationChanges(t *testing.T) {
	withConfig := func(prv *mock.Provider, raw string) *mock.Provider {
		prv.SetRawConfig([]byte(raw))
		return prv
	}

	tests := []struct {
		name         string
		current      provider.Provider
		incoming     provider.Provider
		wantSwitch   bool
		wantTemplate string
		wantErr      string
	}{
		{
			name:         "the same name and configuration keeps the installed provider",
			current:      mock.NewProvider(provider.ProviderQwen, "qwen", "qwen-model"),
			incoming:     mock.NewProvider(provider.ProviderQwen, "qwen", "qwen-model"),
			wantTemplate: "call_{r:24:b}",
		},
		{
			name:         "the same name with another configuration switches",
			current:      withConfig(mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-x"), `{"base_url":"https://gateway.internal"}`),
			incoming:     withConfig(mock.NewProvider(provider.ProviderOpenAI, "openai", "gpt-x"), `{"base_url":"https://api.openai.com"}`),
			wantSwitch:   true,
			wantTemplate: "toolu_{r:24:b}",
		},
		{
			name:         "another name switches",
			current:      mock.NewProvider(provider.ProviderQwen, "my-qwen", "qwen-model"),
			incoming:     mock.NewProvider(provider.ProviderQwen, "qwen", "qwen-model"),
			wantSwitch:   true,
			wantTemplate: "toolu_{r:24:b}",
		},
		{
			name:         "a provider that resolves no template gets the default one",
			current:      mock.NewProvider(provider.ProviderQwen, "my-qwen", "qwen-model"),
			incoming:     &providerTemplateStub{Provider: mock.NewProvider(provider.ProviderQwen, "qwen", "qwen-model")},
			wantSwitch:   true,
			wantTemplate: "call_{r:24:x}",
		},
		{
			name:    "a template that cannot be resolved is refused",
			current: mock.NewProvider(provider.ProviderQwen, "my-qwen", "qwen-model"),
			incoming: &providerTemplateStub{
				Provider: mock.NewProvider(provider.ProviderQwen, "qwen", "qwen-model"),
				err:      errors.New("model unreachable"),
			},
			wantErr: "failed to get tool call ID template: model unreachable",
		},
		{
			name:    "no provider is refused",
			current: mock.NewProvider(provider.ProviderQwen, "qwen", "qwen-model"),
			wantErr: "new provider is nil",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := &flowProvider{mx: &sync.RWMutex{}, tcIDTemplate: "call_{r:24:b}", Provider: tt.current}

			changed, template, err := fp.SetProvider(context.Background(), tt.incoming)

			installed, stored := tt.current, "call_{r:24:b}"
			if tt.wantSwitch {
				installed, stored = tt.incoming, tt.wantTemplate
			}
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantSwitch, changed)
			assert.Equal(t, tt.wantTemplate, template, "the reported template")
			assert.Same(t, installed, fp.Provider, "the installed provider")
			assert.Equal(t, stored, fp.ToolCallIDTemplate(), "the stored template")
		})
	}
}

type modeQuerier struct {
	database.Querier

	flow    database.Flow
	flowErr error
}

func (q modeQuerier) GetTask(context.Context, int64) (database.Task, error) {
	return database.Task{ID: 7, FlowID: 3}, nil
}

func (q modeQuerier) GetFlow(context.Context, int64) (database.Flow, error) {
	return q.flow, q.flowErr
}

func TestProvider_SubtaskMode_LetsAnExplicitFlowTypeOutrankThePlan(t *testing.T) {
	const (
		incidentPlan = "【目标类型：故障诊断】\n\n看日志"
		perfPlan     = "【目标类型：性能优化】\n\n看瓶颈"
	)

	tests := []struct {
		name        string
		flowType    string
		flowErr     error
		planMode    string
		description string
		want        string
	}{
		{
			name:     "the flow asked for performance, the plan assumed an incident",
			flowType: "optimization",
			planMode: "diagnosis",
			want:     "optimization",
		},
		{
			name:     "the flow asked for an incident, the plan assumed performance",
			flowType: "diagnosis",
			planMode: "optimization",
			want:     "diagnosis",
		},
		{
			name:     "an automatic flow is left to the plan",
			flowType: "auto",
			planMode: "optimization",
			want:     "optimization",
		},
		{
			name:        "the column outranks a label a re-plan left in the description",
			flowType:    "auto",
			planMode:    "diagnosis",
			description: perfPlan,
			want:        "diagnosis",
		},
		{
			name:        "a row written before the column existed is read from its label",
			flowErr:     errors.New("gone"),
			description: perfPlan,
			want:        "optimization",
		},
		{
			name:        "a row with neither record is an incident",
			flowErr:     errors.New("gone"),
			description: incidentPlan,
			want:        "diagnosis",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fp := &flowProvider{
				db: modeQuerier{flow: database.Flow{ID: 3, FlowType: tc.flowType}, flowErr: tc.flowErr},
			}

			got := fp.subtaskMode(context.Background(), database.Subtask{
				TaskID:      7,
				Description: tc.description,
				PlanMode:    tc.planMode,
			})

			assert.Equal(t, tc.want, got)
		})
	}
}

// A parked chain waits for an answer nobody will send; unattended instances
// answer the gate themselves so the run can finish.
func TestFlowProvider_AskGate_AnswersItselfWhenNobodyIsWatching(t *testing.T) {
	tests := []struct {
		name string
		fp   *flowProvider
		want string
		park bool
	}{
		{
			name: "an unattended instance answers and keeps the chain going",
			fp:   &flowProvider{cfg: &config.Config{Unattended: true}, askUser: true},
			want: tools.UnattendedAnswer,
			park: false,
		},
		{
			name: "an interactive instance parks the chain for an answer",
			fp:   &flowProvider{cfg: &config.Config{}, askUser: true},
			want: "",
			park: true,
		},
		{
			name: "a provider built without a config parks the chain",
			fp:   &flowProvider{askUser: true},
			want: "",
			park: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer, park := tt.fp.askGateAction()

			assert.Equal(t, tt.park, park, "park")
			assert.Equal(t, tt.want, answer, "answer")
		})
	}
}

type finishSubtaskQuerier struct {
	database.Querier

	params database.UpdateSubtaskFinishedResultParams
	err    error
}

func (q *finishSubtaskQuerier) UpdateSubtaskFinishedResult(
	ctx context.Context, arg database.UpdateSubtaskFinishedResultParams,
) (database.Subtask, error) {
	if err := ctx.Err(); err != nil {
		return database.Subtask{}, err
	}
	q.params = arg
	if q.err != nil {
		return database.Subtask{}, q.err
	}

	return database.Subtask{
		ID:          arg.ID,
		Status:      database.SubtaskStatusFinished,
		Result:      arg.Result,
		Description: "diagnosis report",
	}, nil
}

type failingMsgLog struct{}

func (failingMsgLog) PutMsg(
	context.Context, database.MsglogType, *int64, *int64, int64, string, string,
) (int64, error) {
	return 0, errors.New("message log unavailable")
}

func (failingMsgLog) UpdateMsgResult(
	context.Context, int64, int64, string, database.MsglogResultFormat,
) error {
	return nil
}

func TestFlowProvider_finishSubtask_CommitsTheConclusionAndFinishedStatus(t *testing.T) {
	q := &finishSubtaskQuerier{}
	fp := &flowProvider{db: q, mx: &sync.RWMutex{}}

	err := fp.finishSubtask(context.Background(), 7, 9, "diagnosis report", "diagnosis: accepted")

	require.NoError(t, err)
	assert.Equal(t, int64(9), q.params.ID)
	assert.Equal(t, "diagnosis report", q.params.Result)
}

func TestFlowProvider_finishSubtask_KeepsTheConclusionWhenTheReportMessageFails(t *testing.T) {
	q := &finishSubtaskQuerier{}
	fp := &flowProvider{db: q, mx: &sync.RWMutex{}, msgLog: failingMsgLog{}}

	err := fp.finishSubtask(context.Background(), 7, 9, "diagnosis report", "diagnosis: accepted")

	require.NoError(t, err, "a lost report message must not turn an accepted conclusion into a failed chain")
	assert.Equal(t, "diagnosis report", q.params.Result)
}

func TestFlowProvider_finishSubtask_ReturnsTheDatabaseFailure(t *testing.T) {
	dbErr := errors.New("database is down")
	q := &finishSubtaskQuerier{err: dbErr}
	fp := &flowProvider{db: q, mx: &sync.RWMutex{}}

	err := fp.finishSubtask(context.Background(), 7, 9, "diagnosis report", "diagnosis: accepted")

	require.ErrorIs(t, err, dbErr)
}
