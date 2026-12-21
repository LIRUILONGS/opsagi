package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"opsagi/pkg/capability"
	"opsagi/pkg/config"
	"opsagi/pkg/database"
	"opsagi/pkg/database/knowledge/limits"
	"opsagi/pkg/database/knowledge/vectorstore"
	"opsagi/pkg/docker"
	"opsagi/pkg/flowfiles"
	"opsagi/pkg/graph/model"
	"opsagi/pkg/graphiti"
	"opsagi/pkg/providers/embeddings"
	"opsagi/pkg/schema"

	"github.com/moby/moby/client"
	"github.com/sirupsen/logrus"
	"github.com/vxcontrol/cloud/anonymizer"
	"github.com/vxcontrol/cloud/anonymizer/patterns"
	"github.com/vxcontrol/langchaingo/llms"
	"github.com/vxcontrol/langchaingo/vectorstores/pgvector"
)

type ExecutorHandler func(ctx context.Context, name string, args json.RawMessage) (string, error)

type SummarizeHandler func(ctx context.Context, result string) (string, error)

type FunctionInfo struct {
	Name   string
	Schema string
}

type Tool interface {
	Handle(ctx context.Context, name string, args json.RawMessage) (string, error)
	IsAvailable() bool
}

type ScreenshotProvider interface {
	PutScreenshot(ctx context.Context, name, url string, taskID, subtaskID *int64) (int64, error)
}

type AgentLogProvider interface {
	PutLog(
		ctx context.Context,
		initiator, executor database.MsgchainType,
		task, result string,
		taskID, subtaskID *int64,
	) (int64, error)
}

type MsgLogProvider interface {
	PutMsg(
		ctx context.Context,
		msgType database.MsglogType,
		taskID, subtaskID *int64,
		streamID int64,
		thinking, msg string,
	) (int64, error)
	UpdateMsgResult(
		ctx context.Context,
		msgID, streamID int64,
		result string,
		resultFormat database.MsglogResultFormat,
	) error
}

type SearchLogProvider interface {
	PutLog(
		ctx context.Context,
		initiator database.MsgchainType,
		executor database.MsgchainType,
		engine database.SearchengineType,
		query string,
		result string,
		taskID *int64,
		subtaskID *int64,
	) (int64, error)
}

type TermLogProvider interface {
	PutMsg(
		ctx context.Context,
		msgType database.TermlogType,
		msg string,
		containerID int64,
		taskID, subtaskID *int64,
	) (int64, error)
	ContainerNotRunning(ctx context.Context, containerID int64, taskID, subtaskID *int64) error
	ContainerRunning(ctx context.Context, containerID int64, taskID, subtaskID *int64) error
}

type VectorStoreLogProvider interface {
	PutLog(
		ctx context.Context,
		initiator database.MsgchainType,
		executor database.MsgchainType,
		filter json.RawMessage,
		query string,
		action database.VecstoreActionType,
		result string,
		taskID *int64,
		subtaskID *int64,
	) (int64, error)
}

type ToolCallLogProvider interface {
	PutLog(
		ctx context.Context,
		callID string,
		name string,
		args json.RawMessage,
		taskID *int64,
		subtaskID *int64,
	) (int64, error)
	UpdateLogSuccess(ctx context.Context, id int64, result string, durationSeconds float64) error
	UpdateLogFailed(ctx context.Context, id int64, result string, durationSeconds float64) error
}

type KnowledgeProvider interface {
	KnowledgeDocumentCreated(ctx context.Context, doc *model.KnowledgeDocument)
}

type flowToolsExecutor struct {
	userID int64
	flowID int64
	scp    ScreenshotProvider
	alp    AgentLogProvider
	mlp    MsgLogProvider
	slp    SearchLogProvider
	tlp    TermLogProvider
	vslp   VectorStoreLogProvider
	tclp   ToolCallLogProvider
	knp    KnowledgeProvider
	// findingLog is where an assistant's findings land. It is the flow's own
	// log, not the assistant's, so a finding outlives the chat it was written in.
	findingLog MsgLogProvider

	db             database.Querier
	cfg            *config.Config
	embedder       embeddings.Embedder
	store          *pgvector.Store
	graphitiClient *graphiti.Client
	image          string
	docker         docker.DockerClient
	primaryID      int64
	primaryLID     string
	replacer       anonymizer.Replacer

	definitions map[string]llms.FunctionDefinition
	handlers    map[string]ExecutorHandler

	// opsSamples is the flow's baseline store, shared by every opsTools this
	// executor builds so a sample taken in one commander chain can be diffed in
	// the next.
	opsSamples *baselineSamples
	// opsExecCache is the flow's short-lived cache for expensive database
	// probes, shared across commander chains and subtasks.
	opsExecCache *execResultCache
	// targetScope is the incident ticket's binding, copied to every probe
	// toolset this executor builds.
	targetScope TargetScope
}

// newOpsTools builds a probe toolset sharing this flow's baseline store.
func (fte *flowToolsExecutor) newOpsTools() *opsTools {
	tools := NewOpsTools(fte.cfg).WithCredentialStore(credentialStore(fte.db))
	if fte.opsSamples == nil {
		fte.opsSamples = tools.Samples()
	}
	if fte.opsExecCache == nil {
		fte.opsExecCache = tools.ExecCache()
	}

	return tools.WithSamples(fte.opsSamples).WithExecCache(fte.opsExecCache).
		WithFlowID(fte.flowID).WithTargetScope(fte.targetScope)
}

type ContextToolsExecutor interface {
	Tools() []llms.Tool
	// Execute returns an error only when the tool produced no result: callers run the tool again on error.
	Execute(ctx context.Context, streamID int64, id, name, obsName, thinking string, args json.RawMessage) (string, error)
	IsBarrierFunction(name string) bool
	IsFunctionExists(name string) bool
	GetBarrierToolNames() []string
	GetBarrierTools() []FunctionInfo
	GetToolSchema(name string) (*schema.Schema, error)
}

type AssistantExecutorConfig struct {
	Summarizer  SummarizeHandler
	FlowManager FlowManagerHandlers
}

// ProbeAvailability says which optional read-only probes a flow's executor has
// the configuration to register.
type ProbeAvailability struct {
	Prometheus bool
	Kubernetes bool
	Ops        bool
	Trace      bool
}

// FlowManagerHandlers holds optional callbacks for automation flow control.
// Each non-nil handler enables its corresponding flow-management tool in the assistant executor.
type FlowManagerHandlers struct {
	StopFlow      func(ctx context.Context, reason string) error
	SendFlowInput func(ctx context.Context, input string) error
	PatchSubtasks func(ctx context.Context, taskID int64, patch SubtaskPatch) error
	WaitFlow      func(ctx context.Context) error
}

// GeneratorExecutorConfig is the planner. It has no other tool on purpose: a
// planner that can run commands investigates instead of planning, and the plan
// is the one artefact this step produces.
type GeneratorExecutorConfig struct {
	TaskID      int64
	SubtaskList ExecutorHandler
}

// RefinerExecutorConfig is the planner again, after a subtask landed: it may
// only edit the remaining plan.
type RefinerExecutorConfig struct {
	TaskID       int64
	SubtaskPatch ExecutorHandler
}

type ReporterExecutorConfig struct {
	TaskID       *int64
	SubtaskID    *int64
	ReportResult ExecutorHandler
}

// CommanderExecutorConfig is the AIOps primary agent: read-only evidence tools
// and a single structured exit. AskUser is optional because a flow can run with
// ask-user disabled, and a commander that offers a tool its prompt has no rule
// for would only invite an invalid call.
type CommanderExecutorConfig struct {
	TaskID       int64
	SubtaskID    int64
	Diagnosis    ExecutorHandler
	Optimization ExecutorHandler
	AskUser      ExecutorHandler

	// AskUserUnattended makes ask an ordinary tool: nobody can answer, so the
	// handler replies and the chain continues. A barrier would stop the chain
	// right after that reply, before any exit is filed.
	AskUserUnattended bool

	Triage         ExecutorHandler
	LogAnalyst     ExecutorHandler
	MetricsAnalyst ExecutorHandler
	ChangeAnalyst  ExecutorHandler
	Summarizer     SummarizeHandler

	// Capability is the flow's lease check, or nil when the flow did not opt in.
	// It wraps the evidence handlers at the end of this constructor; a nil guard
	// leaves them exactly as they were built.
	Capability *CapabilityGuard
}

// AnalystExecutorConfig is one specialist: the evidence face its role owns and
// the single exit that turns the probe into a finding. Role names the tool the
// commander used to reach it, which is what selects the tool set below.
type AnalystExecutorConfig struct {
	TaskID     *int64
	SubtaskID  *int64
	Role       string
	Finding    ExecutorHandler
	AskUser    ExecutorHandler
	Summarizer SummarizeHandler

	// Capability is the flow's lease check, or nil when the flow did not opt in.
	// An analyst chain builds its own executor, so the guard has to be passed in
	// here as well: a check only on the commander's executor would leave every
	// delegated probe unguarded.
	Capability *CapabilityGuard
}

type FlowToolsExecutor interface {
	SetUserID(userID int64)
	SetFlowID(flowID int64)
	SetTargetScope(scope TargetScope)
	SetImage(image string)
	SetEmbedder(embedder embeddings.Embedder)
	SetScreenshotProvider(sp ScreenshotProvider)
	SetAgentLogProvider(alp AgentLogProvider)
	SetMsgLogProvider(mlp MsgLogProvider)
	// SetFindingLogProvider routes an assistant's recorded findings to the flow's
	// log rather than the assistant's, which the controller swaps into the message
	// log while a chat runs.
	SetFindingLogProvider(mlp MsgLogProvider)
	SetSearchLogProvider(slp SearchLogProvider)
	SetTermLogProvider(tlp TermLogProvider)
	SetVectorStoreLogProvider(vslp VectorStoreLogProvider)
	SetToolCallLogProvider(tclp ToolCallLogProvider)
	SetKnowledgeProvider(knp KnowledgeProvider)
	SetGraphitiClient(client *graphiti.Client)

	Prepare(ctx context.Context) error
	Release(ctx context.Context) error
	// OpsTargets names the hosts the read-only probes reach. A prompt that
	// describes those probes needs the ids, and a deployment without any
	// configured target registers no probe tool at all.
	OpsTargets() []string
	// ProbeAvailability reports the optional read-only probes this executor can
	// register, so a prompt names exactly the tools the model is handed.
	ProbeAvailability() ProbeAvailability
	GetAssistantExecutor(cfg AssistantExecutorConfig) (ContextToolsExecutor, error)
	GetCommanderExecutor(cfg CommanderExecutorConfig) (ContextToolsExecutor, error)
	GetAnalystExecutor(cfg AnalystExecutorConfig) (ContextToolsExecutor, error)
	GetGeneratorExecutor(cfg GeneratorExecutorConfig) (ContextToolsExecutor, error)
	GetRefinerExecutor(cfg RefinerExecutorConfig) (ContextToolsExecutor, error)
	GetReporterExecutor(cfg ReporterExecutorConfig) (ContextToolsExecutor, error)
}

// sharedReplacer is a process-level singleton for the anonymizer replacer.
// The replacer is built from immutable sources (embedded patterns + startup
// config), so it is safe to share across all flow executor instances.
// ReplaceString is a pure read operation and is goroutine-safe.
var (
	sharedReplacer     anonymizer.Replacer
	sharedReplacerOnce sync.Once
	sharedReplacerErr  error
)

func NewFlowToolsExecutor(
	db database.Querier,
	cfg *config.Config,
	docker docker.DockerClient,
	userID, flowID int64,
) (FlowToolsExecutor, error) {
	// Build the replacer exactly once for the lifetime of the process.
	// cfg.GetSecretPatterns() reads environment variables that are fixed at
	// startup, so the first caller's config is representative for all callers.
	sharedReplacerOnce.Do(func() {
		allPatterns, err := patterns.LoadPatterns(patterns.PatternListTypeAll)
		if err != nil {
			sharedReplacerErr = fmt.Errorf("failed to load all patterns: %v", err)
			return
		}
		allPatterns.Patterns = append(allPatterns.Patterns, cfg.GetSecretPatterns()...)
		sharedReplacer, sharedReplacerErr = anonymizer.NewReplacer(allPatterns.Regexes(), allPatterns.Names())
	})

	if sharedReplacerErr != nil {
		return nil, fmt.Errorf("failed to create replacer: %v", sharedReplacerErr)
	}

	return &flowToolsExecutor{
		db:          db,
		docker:      docker,
		replacer:    sharedReplacer,
		cfg:         cfg,
		flowID:      flowID,
		userID:      userID,
		definitions: make(map[string]llms.FunctionDefinition),
		handlers:    make(map[string]ExecutorHandler),
	}, nil
}

func (fte *flowToolsExecutor) OpsTargets() []string {
	return NewOpsTools(fte.cfg).WithCredentialStore(credentialStore(fte.db)).TargetIDs()
}

func (fte *flowToolsExecutor) ProbeAvailability() ProbeAvailability {
	ops := NewOpsTools(fte.cfg)

	return ProbeAvailability{
		Prometheus: NewPromTools(fte.cfg).IsAvailable(),
		Kubernetes: NewK8sTools(fte.cfg).IsAvailable(),
		Ops:        ops.IsAvailable(),
		Trace:      ops.TraceAvailable(),
	}
}

func (fte *flowToolsExecutor) SetUserID(userID int64) {
	fte.userID = userID
}

func (fte *flowToolsExecutor) SetFlowID(flowID int64) {
	fte.flowID = flowID
}

func (fte *flowToolsExecutor) SetTargetScope(scope TargetScope) {
	fte.targetScope = scope
}

func (fte *flowToolsExecutor) SetImage(image string) {
	fte.image = image
}

func (fte *flowToolsExecutor) SetEmbedder(embedder embeddings.Embedder) {
	fte.embedder = embedder
	if !embedder.IsAvailable() {
		return
	}

	if fte.store != nil {
		// Do NOT close the store when it is backed by the shared pgxpool — calling
		// Close() on that store would terminate the pool for every other executor.
		// With a per-connection URL the store owns its connection and must close it.
		if fte.cfg.PgxPool == nil {
			fte.store.Close()
		}
		fte.store = nil
	}

	store, err := pgvector.New(context.Background(),
		vectorstore.Options(embedder, fte.cfg.PgxPool, fte.cfg.DatabaseURL)...)
	if err != nil {
		logrus.WithError(err).WithField("flow_id", fte.flowID).Warn(
			"failed to open the vector store; memory and knowledge tools are unavailable to this flow")
		return
	}
	fte.store = &store
}

func (fte *flowToolsExecutor) SetScreenshotProvider(scp ScreenshotProvider) {
	fte.scp = scp
}

func (fte *flowToolsExecutor) SetAgentLogProvider(alp AgentLogProvider) {
	fte.alp = alp
}

func (fte *flowToolsExecutor) SetMsgLogProvider(mlp MsgLogProvider) {
	fte.mlp = mlp
}

func (fte *flowToolsExecutor) SetFindingLogProvider(mlp MsgLogProvider) {
	fte.findingLog = mlp
}

func (fte *flowToolsExecutor) SetSearchLogProvider(slp SearchLogProvider) {
	fte.slp = slp
}

func (fte *flowToolsExecutor) SetTermLogProvider(tlp TermLogProvider) {
	fte.tlp = tlp
}

func (fte *flowToolsExecutor) SetVectorStoreLogProvider(vslp VectorStoreLogProvider) {
	fte.vslp = vslp
}

func (fte *flowToolsExecutor) SetToolCallLogProvider(tclp ToolCallLogProvider) {
	fte.tclp = tclp
}

func (fte *flowToolsExecutor) SetKnowledgeProvider(knp KnowledgeProvider) {
	fte.knp = knp
}

func (fte *flowToolsExecutor) SetGraphitiClient(client *graphiti.Client) {
	fte.graphitiClient = client
}

func (fte *flowToolsExecutor) Prepare(ctx context.Context) error {
	if cnt, err := fte.db.GetFlowPrimaryContainer(ctx, fte.flowID); err == nil {
		containerName := PrimaryTerminalName(fte.cfg.TenantPrefix(), fte.flowID)
		// the stored status goes stale when the container is removed outside opsagi
		isProbed := cnt.Status == database.ContainerStatusRunning ||
			cnt.Status == database.ContainerStatusFailed && cnt.LocalID.String != ""
		if isProbed {
			running, err := fte.docker.IsContainerRunning(ctx, cnt.LocalID.String)
			if err != nil {
				return fmt.Errorf("failed to inspect container '%s': %w", containerName, err)
			}
			if running {
				if cnt.Status != database.ContainerStatusRunning {
					_, err := fte.db.UpdateContainerStatus(ctx, database.UpdateContainerStatusParams{
						Status: database.ContainerStatusRunning,
						ID:     cnt.ID,
					})
					if err != nil {
						return fmt.Errorf("failed to mark container '%s' running: %w", containerName, err)
					}
				}
				// Kept rather than replaced: what was installed in it outside /work survives only in this container.
				fte.primaryID = cnt.ID
				fte.primaryLID = cnt.LocalID.String
				if err := fte.syncMissingFiles(ctx); err != nil {
					return fmt.Errorf("failed to sync missing files to container '%s': %w", containerName, err)
				}
				return nil
			}
		}

		if err := fte.docker.RemoveContainer(ctx, cnt.LocalID.String, cnt.ID); err != nil {
			logrus.WithContext(ctx).WithError(err).WithFields(enrichLogrusFields(fte.flowID, nil, nil, logrus.Fields{
				"container_name": containerName,
			})).Warn("failed to remove stale primary container before rebuild")
		}
	}

	// Shared with the startup sandbox check, so the container it measures is the
	// container agents get.
	workerConfig, workerHostConfig := docker.WorkerSpec(fte.cfg, fte.image)

	containerName := PrimaryTerminalName(fte.cfg.TenantPrefix(), fte.flowID)
	cnt, err := fte.docker.RunContainer(
		ctx,
		containerName,
		database.ContainerTypePrimary,
		fte.flowID,
		workerConfig,
		workerHostConfig,
	)
	if err != nil {
		return fmt.Errorf("failed to launch container '%s': %w", containerName, err)
	}

	fte.primaryID = cnt.ID
	fte.primaryLID = cnt.LocalID.String

	if err := fte.syncMissingFiles(ctx); err != nil {
		return fmt.Errorf("failed to sync files to container '%s': %w", containerName, err)
	}

	return nil
}

// fileSyncEntry maps a local host file to its expected path inside the container.
type fileSyncEntry struct {
	localPath     string // absolute path on host
	containerPath string // absolute path in container, e.g. /work/uploads/file.txt
	tarPath       string // relative tar path (relative to /work/), e.g. uploads/file.txt
}

// syncMissingFiles is the single method responsible for keeping uploads/ and resources/
// in sync with the container. It collects all local files, checks which are absent in the
// container with ONE exec call, then copies only the missing ones in a single tar stream.
func (fte *flowToolsExecutor) syncMissingFiles(ctx context.Context) error {
	entries, err := fte.collectSyncEntries()
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	missing, err := fte.findMissingInContainer(ctx, entries)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}

	return fte.copyEntriesToContainer(ctx, missing)
}

// collectSyncEntries walks uploads/ and resources/ on disk and returns sync entries.
func (fte *flowToolsExecutor) collectSyncEntries() ([]fileSyncEntry, error) {
	var entries []fileSyncEntry

	uploadsDir, err := fte.cachedUploadsDir()
	if err != nil {
		return nil, err
	}
	if uploadsEntries, err := collectFileSyncEntries(uploadsDir, flowfiles.UploadsDirName); err != nil {
		return nil, fmt.Errorf("failed to collect uploads: %w", err)
	} else {
		entries = append(entries, uploadsEntries...)
	}

	resourcesDir, err := fte.cachedResourcesDir()
	if err != nil {
		return nil, err
	}
	if resourcesEntries, err := collectFileSyncEntries(resourcesDir, flowfiles.ResourcesDirName); err != nil {
		return nil, fmt.Errorf("failed to collect resources: %w", err)
	} else {
		entries = append(entries, resourcesEntries...)
	}

	return entries, nil
}

// collectFileSyncEntries walks localDir and builds sync entries using dirName as the
// top-level name inside /work/ (e.g. "uploads" or "resources").
func collectFileSyncEntries(localDir, dirName string) ([]fileSyncEntry, error) {
	var entries []fileSyncEntry
	err := filepath.WalkDir(localDir, func(entryPath string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if entryPath == localDir || d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}

		rel, err := filepath.Rel(localDir, entryPath)
		if err != nil {
			return err
		}
		tarPath := path.Join(dirName, filepath.ToSlash(rel))
		entries = append(entries, fileSyncEntry{
			localPath:     entryPath,
			containerPath: docker.WorkFolderPathInContainer + "/" + tarPath,
			tarPath:       tarPath,
		})
		return nil
	})

	return entries, err
}

// findMissingInContainer executes a single shell command inside the container that tests
// the existence of every expected file and outputs the container path of each missing one.
// This is the only exec call needed in the happy-path (all files already present → returns empty).
func (fte *flowToolsExecutor) findMissingInContainer(ctx context.Context, entries []fileSyncEntry) ([]fileSyncEntry, error) {
	// sh -c 'for f in "$@"; do [ -f "$f" ] || printf "%s\n" "$f"; done' -- /path1 /path2 …
	cmd := make([]string, 0, len(entries)+4)
	cmd = append(cmd, "sh", "-c",
		`for f in "$@"; do [ -f "$f" ] || printf '%s\n' "$f"; done`, "--")
	for _, e := range entries {
		cmd = append(cmd, e.containerPath)
	}

	containerName := PrimaryTerminalName(fte.cfg.TenantPrefix(), fte.flowID)
	createResp, err := fte.docker.ContainerExecCreate(ctx, containerName, client.ExecCreateOptions{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create file-check exec: %w", err)
	}

	resp, err := fte.docker.ContainerExecAttach(ctx, createResp.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to attach file-check exec: %w", err)
	}
	output, readErr := io.ReadAll(resp.Reader)
	resp.Close()
	if readErr != nil {
		return nil, fmt.Errorf("failed to read file-check output: %w", readErr)
	}
	inspect, err := fte.docker.ContainerExecInspect(ctx, createResp.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect file-check exec: %w", err)
	}
	if inspect.ExitCode != 0 {
		return nil, fmt.Errorf("file-check exec failed with exit code %d: %s", inspect.ExitCode, strings.TrimSpace(string(output)))
	}

	byContainerPath := make(map[string]fileSyncEntry, len(entries))
	for _, e := range entries {
		byContainerPath[e.containerPath] = e
	}

	var missing []fileSyncEntry
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if e, ok := byContainerPath[line]; ok {
			missing = append(missing, e)
		}
	}

	return missing, nil
}

// copyEntriesToContainer writes all missing files as a single tar stream into the container.
func (fte *flowToolsExecutor) copyEntriesToContainer(ctx context.Context, entries []fileSyncEntry) error {
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- flowfiles.WriteFilesTar(pw, convertSyncEntriesToTarEntries(entries))
	}()

	containerName := PrimaryTerminalName(fte.cfg.TenantPrefix(), fte.flowID)
	copyErr := fte.docker.CopyToContainer(ctx, containerName, docker.WorkFolderPathInContainer, pr,
		client.CopyToContainerOptions{AllowOverwriteDirWithFile: true})
	pr.Close()
	writeErr := <-errCh

	if copyErr != nil {
		return copyErr
	}

	return writeErr
}

func convertSyncEntriesToTarEntries(entries []fileSyncEntry) []flowfiles.TarEntry {
	tarEntries := make([]flowfiles.TarEntry, 0, len(entries))
	for _, entry := range entries {
		tarEntries = append(tarEntries, flowfiles.TarEntry{
			LocalPath: entry.localPath,
			TarPath:   entry.tarPath,
		})
	}
	return tarEntries
}

func (fte *flowToolsExecutor) cachedUploadsDir() (string, error) {
	dataDir, err := filepath.Abs(fte.cfg.DataDir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve data directory: %w", err)
	}

	return flowfiles.FlowUploadsDir(dataDir, uint64(fte.flowID)), nil
}

func (fte *flowToolsExecutor) cachedResourcesDir() (string, error) {
	dataDir, err := filepath.Abs(fte.cfg.DataDir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve data directory: %w", err)
	}

	return flowfiles.FlowResourcesDir(dataDir, uint64(fte.flowID)), nil
}

func (fte *flowToolsExecutor) Release(ctx context.Context) error {
	if fte.store != nil {
		// Do NOT close the store when it is backed by the shared pgxpool — the pool
		// outlives individual flows and is shared by all executors. Only close when
		// the store owns its own connection (no shared pool configured).
		if fte.cfg.PgxPool == nil {
			fte.store.Close()
		}
		fte.store = nil
	}

	// TODO: here better to get flow containers list and purge all of them
	if err := fte.docker.RemoveContainer(ctx, fte.primaryLID, fte.primaryID); err != nil {
		containerName := PrimaryTerminalName(fte.cfg.TenantPrefix(), fte.flowID)
		return fmt.Errorf("failed to purge container '%s': %w", containerName, err)
	}

	return nil
}

func (fte *flowToolsExecutor) GetAssistantExecutor(cfg AssistantExecutorConfig) (ContextToolsExecutor, error) {
	container, err := fte.db.GetFlowPrimaryContainer(context.Background(), fte.flowID)
	if err != nil {
		return nil, fmt.Errorf("failed to get container %d: %w", fte.flowID, err)
	}

	term := NewTerminalTool(
		fte.flowID, nil, nil,
		container.ID,
		container.LocalID.String,
		fte.cfg.TenantPrefix(),
		fte.docker,
		fte.tlp,
		time.Duration(fte.cfg.TerminalToolTimeout)*time.Second,
	)

	definitions := []llms.FunctionDefinition{
		registryDefinitions[TerminalToolName],
		registryDefinitions[FileToolName],
	}
	handlers := map[string]ExecutorHandler{
		TerminalToolName: term.Handle,
		FileToolName:     term.Handle,
	}

	browser := NewBrowserTool(
		fte.flowID, nil, nil,
		fte.cfg.DataDir,
		fte.cfg.ScraperPrivateURL,
		fte.cfg.ScraperPublicURL,
		fte.scp,
	)
	if browser.IsAvailable() {
		definitions = append(definitions, registryDefinitions[BrowserToolName])
		handlers[BrowserToolName] = browser.Handle
	}

	memory := NewMemoryTool(
		fte.flowID,
		fte.replacer,
		fte.store,
		fte.vslp,
	)
	if memory.IsAvailable() {
		definitions = append(definitions, registryDefinitions[SearchInMemoryToolName])
		handlers[SearchInMemoryToolName] = memory.Handle
	}

	guide := NewGuideTool(
		fte.userID, fte.flowID, nil, nil,
		fte.replacer,
		fte.store,
		fte.embedder,
		fte.db,
		fte.cfg.EmbeddingMaxTextBytes,
		fte.vslp,
		fte.knp,
	)
	if guide.IsAvailable() {
		definitions = append(definitions, registryDefinitions[SearchGuideToolName])
		handlers[SearchGuideToolName] = guide.Handle
	}

	search := NewSearchTool(
		fte.userID, fte.flowID, nil, nil,
		fte.replacer,
		fte.store,
		fte.embedder,
		fte.db,
		fte.cfg.EmbeddingMaxTextBytes,
		fte.vslp,
		fte.knp,
	)
	if search.IsAvailable() {
		definitions = append(definitions, registryDefinitions[SearchAnswerToolName])
		handlers[SearchAnswerToolName] = search.Handle
	}

	code := NewCodeTool(
		fte.userID, fte.flowID, nil, nil,
		fte.replacer,
		fte.store,
		fte.embedder,
		fte.db,
		fte.cfg.EmbeddingMaxTextBytes,
		fte.vslp,
		fte.knp,
	)
	if code.IsAvailable() {
		definitions = append(definitions, registryDefinitions[SearchCodeToolName])
		handlers[SearchCodeToolName] = code.Handle
	}
	webSearch := buildWebSearch(fte, nil, nil, cfg.Summarizer)
	if webSearch.IsAvailable() {
		definitions = append(definitions, registryDefinitions[WebSearchToolName])
		handlers[WebSearchToolName] = webSearch.Handle
	}

	flowStatus := NewFlowStatusTool(fte.flowID, fte.db, cfg.Summarizer)
	definitions = append(definitions, registryDefinitions[GetFlowStatusToolName])
	handlers[GetFlowStatusToolName] = flowStatus.Handle

	if cfg.FlowManager.StopFlow != nil {
		stopFlow := NewStopFlowTool(fte.flowID, fte.db, cfg.FlowManager.StopFlow)
		definitions = append(definitions, registryDefinitions[StopFlowToolName])
		handlers[StopFlowToolName] = stopFlow.Handle
	}

	if cfg.FlowManager.SendFlowInput != nil {
		submitInput := NewSubmitFlowInputTool(fte.flowID, fte.db, cfg.FlowManager.SendFlowInput)
		definitions = append(definitions, registryDefinitions[SubmitFlowInputToolName])
		handlers[SubmitFlowInputToolName] = submitInput.Handle
	}

	if cfg.FlowManager.PatchSubtasks != nil {
		patchSubtasks := NewPatchFlowSubtasksTool(fte.flowID, fte.db, cfg.FlowManager.PatchSubtasks)
		availability := fte.ProbeAvailability()
		writesEnabled := availability.Ops && fte.capabilityEnforcing()
		definitions = append(definitions, roleDefinitionForAvailability(
			registryDefinitions[PatchFlowSubtasksToolName], availability, writesEnabled,
		))
		handlers[PatchFlowSubtasksToolName] = patchSubtasks.Handle
	}

	if cfg.FlowManager.WaitFlow != nil {
		waitFlowCompletion := NewWaitFlowCompletionTool(fte.flowID, fte.db, cfg.FlowManager.WaitFlow)
		definitions = append(definitions, registryDefinitions[WaitFlowCompletionToolName])
		handlers[WaitFlowCompletionToolName] = waitFlowCompletion.Handle
	}

	ops := fte.newOpsTools()
	if ops.IsAvailable() {
		definitions = append(definitions,
			targetScopedDefinition(registryDefinitions[OpsSystemToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsContainersToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsLogsToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsBaselineToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsDiffToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsExecToolName], ops.TargetIDs()),
		)
		handlers[OpsSystemToolName] = ops.HandleSystem
		handlers[OpsContainersToolName] = ops.HandleContainers
		handlers[OpsLogsToolName] = ops.HandleLogs
		handlers[OpsBaselineToolName] = ops.HandleBaseline
		handlers[OpsDiffToolName] = ops.HandleDiff
		handlers[OpsExecToolName] = ops.HandleExec
	}

	if prom := NewPromTools(fte.cfg); prom.IsAvailable() {
		definitions = append(definitions, registryDefinitions[PromQueryToolName])
		handlers[PromQueryToolName] = prom.HandleQuery
	}

	if k8s := NewK8sTools(fte.cfg); k8s.IsAvailable() {
		definitions = append(definitions, registryDefinitions[K8sGetToolName])
		handlers[K8sGetToolName] = k8s.HandleGet
	}

	findingLog := fte.findingLog
	if findingLog == nil {
		findingLog = fte.mlp
	}
	finding := NewFindingTool(findingLog)
	definitions = append(definitions, registryDefinitions[RecordFindingToolName])
	handlers[RecordFindingToolName] = finding.Handle

	ce := &customExecutor{
		userID:      fte.userID,
		flowID:      fte.flowID,
		mlp:         fte.mlp,
		tclp:        fte.tclp,
		tlp:         fte.tlp,
		replacer:    fte.replacer,
		vslp:        fte.vslp,
		db:          fte.db,
		store:       fte.store,
		definitions: definitions,
		handlers:    handlers,
		barriers:    map[string]struct{}{},
		summarizer:  cfg.Summarizer,
	}

	return ce, nil
}

// GetCommanderExecutor builds the incident commander's toolset: the read-only
// ops probes and the diagnosis barrier, and nothing else. There is no terminal,
// no file access and no delegation tool on purpose -- what an agent may do is
// its tool list, and M0 allows reading only. The barrier set is what lets the
// chain end normally instead of running out of iterations.
func (fte *flowToolsExecutor) GetCommanderExecutor(cfg CommanderExecutorConfig) (ContextToolsExecutor, error) {
	if cfg.Diagnosis == nil && cfg.Optimization == nil {
		return nil, fmt.Errorf("a conclusion handler is required: diagnosis for an incident, optimization for a performance task")
	}

	definitions := []llms.FunctionDefinition{
		registryDefinitions[DiagnosisToolName],
		registryDefinitions[OptimizationResultToolName],
	}
	handlers := map[string]ExecutorHandler{
		DiagnosisToolName:          cfg.Diagnosis,
		OptimizationResultToolName: cfg.Optimization,
	}

	// A host is optional. Without one the commander still has a conclusion to
	// reach -- the evidence it was given is in the conversation -- so it builds
	// with the tools that do not need a shell instead of refusing to start.
	if ops := fte.newOpsTools(); ops.IsAvailable() {
		definitions = append(definitions,
			targetScopedDefinition(registryDefinitions[OpsContainersToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsLogsToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsSystemToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsBaselineToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsDiffToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsExecToolName], ops.TargetIDs()),
			targetScopedDefinition(registryDefinitions[OpsWatchToolName], ops.TargetIDs()),
			targetScopedDefinition(sandboxCapabilityDefinition(registryDefinitions[OpsSandboxToolName], ops.sandboxNetwork, ops.sandboxPull), ops.TargetIDs()),
		)
		handlers[OpsContainersToolName] = ops.HandleContainers
		handlers[OpsLogsToolName] = ops.HandleLogs
		handlers[OpsSystemToolName] = ops.HandleSystem
		handlers[OpsBaselineToolName] = ops.HandleBaseline
		handlers[OpsDiffToolName] = ops.HandleDiff
		handlers[OpsExecToolName] = ops.HandleExec
		handlers[OpsWatchToolName] = ops.HandleWatch
		handlers[OpsSandboxToolName] = ops.HandleSandbox
		if fte.capabilityEnforcing() {
			definitions = append(definitions, targetScopedDefinition(registryDefinitions[OpsApplyToolName], ops.TargetIDs()))
			handlers[OpsApplyToolName] = ops.WithWrites(true).HandleApply
		}
		if ops.TraceAvailable() {
			definitions = append(definitions, targetScopedDefinition(registryDefinitions[OpsTraceToolName], ops.TargetIDs()))
			handlers[OpsTraceToolName] = ops.HandleTrace
		}
	}
	if prom := NewPromTools(fte.cfg); prom.IsAvailable() {
		definitions = append(definitions, registryDefinitions[PromQueryToolName])
		handlers[PromQueryToolName] = prom.HandleQuery
	}
	if k8s := NewK8sTools(fte.cfg); k8s.IsAvailable() {
		definitions = append(definitions, registryDefinitions[K8sGetToolName])
		handlers[K8sGetToolName] = k8s.HandleGet
	}
	barriers := map[string]struct{}{
		DiagnosisToolName:          {},
		OptimizationResultToolName: {},
	}

	// The chain has exactly one exit. An executor that advertised both would let
	// a performance task file an incident diagnosis and the reverse.
	for name, handler := range map[string]ExecutorHandler{
		DiagnosisToolName:          cfg.Diagnosis,
		OptimizationResultToolName: cfg.Optimization,
	} {
		if handler != nil {
			continue
		}
		definitions = removeDefinition(definitions, name)
		delete(handlers, name)
		delete(barriers, name)
	}

	for _, d := range []struct {
		name    string
		handler ExecutorHandler
	}{
		{TriageToolName, cfg.Triage},
		{LogAnalystToolName, cfg.LogAnalyst},
		{MetricsAnalystToolName, cfg.MetricsAnalyst},
		{ChangeAnalystToolName, cfg.ChangeAnalyst},
	} {
		if d.handler == nil {
			continue
		}
		definitions = append(definitions, registryDefinitions[d.name])
		handlers[d.name] = d.handler
	}

	if cfg.AskUser != nil {
		definitions = append(definitions, registryDefinitions[AskUserToolName])
		handlers[AskUserToolName] = cfg.AskUser
		if !cfg.AskUserUnattended {
			barriers[AskUserToolName] = struct{}{}
		}
	}

	handlers = cfg.Capability.Apply(handlers, barriers)

	return &customExecutor{
		userID:      fte.userID,
		flowID:      fte.flowID,
		taskID:      &cfg.TaskID,
		subtaskID:   &cfg.SubtaskID,
		mlp:         fte.mlp,
		tclp:        fte.tclp,
		tlp:         fte.tlp,
		replacer:    fte.replacer,
		vslp:        fte.vslp,
		db:          fte.db,
		store:       fte.store,
		definitions: definitions,
		handlers:    handlers,
		barriers:    barriers,
		summarizer:  cfg.Summarizer,
	}, nil
}

func (fte *flowToolsExecutor) GetAnalystExecutor(cfg AnalystExecutorConfig) (ContextToolsExecutor, error) {
	if cfg.Finding == nil {
		return nil, fmt.Errorf("finding handler is required")
	}

	roleTools, ok := analystToolset[cfg.Role]
	if !ok {
		return nil, fmt.Errorf("unknown analyst role %q", cfg.Role)
	}
	roleGuard, err := NewRoleGuard(cfg.Role)
	if err != nil {
		return nil, err
	}

	opsHandlers := map[string]ExecutorHandler{}
	ops := fte.newOpsTools()
	if ops.IsAvailable() {
		opsHandlers[OpsContainersToolName] = ops.HandleContainers
		opsHandlers[OpsLogsToolName] = ops.HandleLogs
		opsHandlers[OpsSystemToolName] = ops.HandleSystem
		opsHandlers[OpsExecToolName] = ops.HandleExec
		opsHandlers[OpsWatchToolName] = ops.HandleWatch
		opsHandlers[OpsSandboxToolName] = ops.HandleSandbox
	}
	if prom := NewPromTools(fte.cfg); prom.IsAvailable() {
		opsHandlers[PromQueryToolName] = prom.HandleQuery
	}
	if k8s := NewK8sTools(fte.cfg); k8s.IsAvailable() {
		opsHandlers[K8sGetToolName] = k8s.HandleGet
	}

	definitions := make([]llms.FunctionDefinition, 0, len(roleTools)+2)
	handlers := make(map[string]ExecutorHandler, len(roleTools)+2)
	for _, name := range roleTools {
		handler, ok := opsHandlers[name]
		if !ok {
			// A missing backend narrows the analyst rather than failing the chain:
			// what it loses is one face of the evidence, not its role.
			if optionalEvidenceTool(name) {
				continue
			}
			return nil, fmt.Errorf("analyst role %q wants an unknown evidence tool %q", cfg.Role, name)
		}
		definition := registryDefinitions[name]
		if name == OpsSandboxToolName {
			definition = sandboxCapabilityDefinition(definition, ops.sandboxNetwork, ops.sandboxPull)
		}
		definitions = append(definitions, targetScopedDefinition(definition, ops.TargetIDs()))
		handlers[name] = handler
	}

	findingTool := findingToolForRole(cfg.Role)
	definitions = append(definitions, registryDefinitions[findingTool])
	handlers[findingTool] = cfg.Finding
	barriers := map[string]struct{}{findingTool: {}}

	if cfg.AskUser != nil {
		definitions = append(definitions, registryDefinitions[AskUserToolName])
		handlers[AskUserToolName] = cfg.AskUser
		barriers[AskUserToolName] = struct{}{}
	}

	handlers = cfg.Capability.Apply(handlers, barriers)
	handlers = roleGuard.Apply(handlers, barriers)

	return &customExecutor{
		userID:      fte.userID,
		flowID:      fte.flowID,
		taskID:      cfg.TaskID,
		subtaskID:   cfg.SubtaskID,
		mlp:         fte.mlp,
		tclp:        fte.tclp,
		tlp:         fte.tlp,
		replacer:    fte.replacer,
		vslp:        fte.vslp,
		db:          fte.db,
		store:       fte.store,
		definitions: definitions,
		handlers:    handlers,
		barriers:    barriers,
		summarizer:  cfg.Summarizer,
	}, nil
}

// optionalEvidenceTool reports whether a tool the analyst wants is one a
// deployment can simply not have.
func optionalEvidenceTool(name string) bool {
	switch name {
	case PromQueryToolName, K8sGetToolName,
		OpsContainersToolName, OpsLogsToolName, OpsSystemToolName,
		OpsExecToolName, OpsWatchToolName, OpsSandboxToolName, OpsTraceToolName:
		return true
	}
	return false
}

// removeDefinition drops a tool the caller did not provide, so an executor never
// advertises an exit nobody handles.
func removeDefinition(definitions []llms.FunctionDefinition, name string) []llms.FunctionDefinition {
	kept := definitions[:0]
	for _, def := range definitions {
		if def.Name != name {
			kept = append(kept, def)
		}
	}
	return kept
}

// findingToolForRole is the exit each analyst must end with. It is the only way
// its chain can return a result, so the two have to stay in step.
func findingToolForRole(role string) string {
	switch role {
	case TriageToolName:
		return TriageResultToolName
	case LogAnalystToolName:
		return LogFindingToolName
	case MetricsAnalystToolName:
		return MetricFindingToolName
	case ChangeAnalystToolName:
		return ChangeFindingToolName
	default:
		return DiagnosisToolName
	}
}

func (fte *flowToolsExecutor) GetGeneratorExecutor(cfg GeneratorExecutorConfig) (ContextToolsExecutor, error) {
	if cfg.SubtaskList == nil {
		return nil, fmt.Errorf("subtask list handler is required")
	}
	availability := fte.ProbeAvailability()
	writesEnabled := availability.Ops && fte.capabilityEnforcing()

	return &customExecutor{
		userID:   fte.userID,
		flowID:   fte.flowID,
		taskID:   &cfg.TaskID,
		mlp:      fte.mlp,
		tclp:     fte.tclp,
		replacer: fte.replacer,
		vslp:     fte.vslp,
		db:       fte.db,
		store:    fte.store,
		definitions: []llms.FunctionDefinition{
			roleDefinitionForAvailability(registryDefinitions[SubtaskListToolName], availability, writesEnabled),
		},
		handlers: map[string]ExecutorHandler{
			SubtaskListToolName: cfg.SubtaskList,
		},
		barriers: map[string]struct{}{SubtaskListToolName: {}},
	}, nil
}

func (fte *flowToolsExecutor) GetRefinerExecutor(cfg RefinerExecutorConfig) (ContextToolsExecutor, error) {
	if cfg.SubtaskPatch == nil {
		return nil, fmt.Errorf("subtask patch handler is required")
	}
	availability := fte.ProbeAvailability()
	writesEnabled := availability.Ops && fte.capabilityEnforcing()

	return &customExecutor{
		userID:   fte.userID,
		flowID:   fte.flowID,
		taskID:   &cfg.TaskID,
		mlp:      fte.mlp,
		tclp:     fte.tclp,
		replacer: fte.replacer,
		vslp:     fte.vslp,
		db:       fte.db,
		store:    fte.store,
		definitions: []llms.FunctionDefinition{
			roleDefinitionForAvailability(registryDefinitions[SubtaskPatchToolName], availability, writesEnabled),
		},
		handlers: map[string]ExecutorHandler{
			SubtaskPatchToolName: cfg.SubtaskPatch,
		},
		barriers: map[string]struct{}{SubtaskPatchToolName: {}},
	}, nil
}

func (fte *flowToolsExecutor) GetReporterExecutor(cfg ReporterExecutorConfig) (ContextToolsExecutor, error) {
	if cfg.ReportResult == nil {
		return nil, fmt.Errorf("report result handler is required")
	}

	return &customExecutor{
		userID:      fte.userID,
		flowID:      fte.flowID,
		taskID:      cfg.TaskID,
		subtaskID:   cfg.SubtaskID,
		mlp:         fte.mlp,
		tclp:        fte.tclp,
		tlp:         fte.tlp,
		replacer:    fte.replacer,
		vslp:        fte.vslp,
		db:          fte.db,
		store:       fte.store,
		definitions: []llms.FunctionDefinition{registryDefinitions[ReportResultToolName]},
		handlers:    map[string]ExecutorHandler{ReportResultToolName: cfg.ReportResult},
		barriers:    map[string]struct{}{ReportResultToolName: {}},
	}, nil
}

func enrichLogrusFields(flowID int64, taskID, subtaskID *int64, fields logrus.Fields) logrus.Fields {
	if fields == nil {
		fields = logrus.Fields{}
	}

	fields["flow_id"] = flowID
	if taskID != nil {
		fields["task_id"] = *taskID
	}
	if subtaskID != nil {
		fields["subtask_id"] = *subtaskID
	}

	return fields
}

func boundedContent(replacer anonymizer.Replacer, raw string) string {
	return limits.TruncateToLimit(replacer.ReplaceString(raw), limits.MaxContentLen)
}

// capabilityEnforcing reports whether this flow opted into a lease that refuses.
// It is read when the toolset is built because that is the moment a write would
// become visible to the model, and a write nobody audits must not be offered.
func (fte *flowToolsExecutor) capabilityEnforcing() bool {
	if fte == nil || fte.db == nil {
		return false
	}

	flow, err := fte.db.GetFlow(context.Background(), fte.flowID)
	if err != nil {
		return false
	}

	return capability.ParseMode(flow.CapabilityMode).Enforcing()
}
