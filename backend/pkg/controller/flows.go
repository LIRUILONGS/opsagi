package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"opsagi/pkg/config"
	"opsagi/pkg/database"
	"opsagi/pkg/docker"
	"opsagi/pkg/graph/subscriptions"
	"opsagi/pkg/mode"
	"opsagi/pkg/providers"
	"opsagi/pkg/providers/provider"
	"opsagi/pkg/tools"

	"github.com/sirupsen/logrus"
)

var (
	ErrFlowNotFound       = fmt.Errorf("flow not found")
	ErrFlowAlreadyStopped = fmt.Errorf("flow already stopped")

	errFlowAbandoned = errors.New("flow was closed while it was preparing")

	ErrFlowCapacityExceeded  = errors.New("flow capacity exceeded")
	ErrFlowCapacityCheck     = errors.New("flow capacity check failed")
	ErrFlowReservationFailed = errors.New("flow reservation failed")
	ErrFlowIdempotency       = errors.New("flow idempotency conflict")
)

const (
	CodeFlowCapacityExceeded    = "FLOW_CAPACITY_EXCEEDED"
	CodeFlowCapacityCheck       = "FLOW_CAPACITY_CHECK_FAILED"
	CodeFlowReservationFailed   = "FLOW_RESERVATION_FAILED"
	CodeFlowIdempotency         = "FLOW_IDEMPOTENCY_CONFLICT"
	CodeFlowInvalidAlertContext = "FLOW_INVALID_ALERT_CONTEXT"

	defaultMaxActiveFlows = 100
	flowIdempotencyTTL    = 24 * time.Hour
)

// FlowCreateError is the typed failure createFlow returns instead of a null
// flow. The code is stable for callers; the wrapped cause keeps database and
// context errors inspectable.
type FlowCreateError struct {
	Code    string
	Message string
	Cause   error
}

func (e *FlowCreateError) Error() string {
	if e.Message == "" {
		return e.Code
	}

	return e.Code + ": " + e.Message
}

func (e *FlowCreateError) Unwrap() error {
	return e.Cause
}

func newFlowCreateError(code, message string, cause error) *FlowCreateError {
	return &FlowCreateError{Code: code, Message: message, Cause: cause}
}

// FlowCapacityStats exposes the active-flow budget and the last refused create
// so an operator can tell capacity pressure from a database fault.
type FlowCapacityStats struct {
	Active         int64
	MaxActiveFlows int
	Reservations   int
	// Resident is what the process actually holds in memory. A large gap against
	// Active is what the watchdog's waiting TTL and terminal unload close.
	Resident           int
	CreateFailures     int64
	CapacityRejections int64
	CreatedReclaims    int64
	LastFailureCode    string
	LastFailureAt      time.Time
}

type flowCreateFailure struct {
	code string
	at   time.Time
}

type flowIdempotencyEntry struct {
	ready       chan struct{}
	fingerprint string
	flowID      int64
	err         error
	createdAt   time.Time
}

type FlowController interface {
	CreateFlow(
		ctx context.Context,
		userID int64,
		input string,
		flowType string,
		capabilityMode string,
		prvname provider.ProviderName,
		prvtype provider.ProviderType,
		resources []database.UserResource,
	) (int64, error)
	CreateFlowWithMode(
		ctx context.Context,
		userID int64,
		input string,
		flowType string,
		capabilityMode string,
		requestedMode string,
		allowModeDowngrade bool,
		prvname provider.ProviderName,
		prvtype provider.ProviderType,
		resources []database.UserResource,
	) (int64, error)
	CreateFlowWithAlertContext(
		ctx context.Context,
		userID int64,
		input string,
		flowType string,
		capabilityMode string,
		requestedMode string,
		allowModeDowngrade bool,
		alertContext json.RawMessage,
		prvname provider.ProviderName,
		prvtype provider.ProviderType,
		resources []database.UserResource,
	) (int64, error)
	CreateAssistant(
		ctx context.Context,
		userID int64,
		flowID int64,
		input string,
		prvname provider.ProviderName,
		prvtype provider.ProviderType,
		resources []database.UserResource,
	) (int64, error)
	LoadFlows(ctx context.Context) error
	ListFlows(ctx context.Context) []FlowWorker
	GetFlow(ctx context.Context, flowID int64) (FlowWorker, error)
	StopFlow(ctx context.Context, flowID int64) error
	FinishFlow(ctx context.Context, flowID int64) error
	RenameFlow(ctx context.Context, flowID int64, title string) error
	ReportFlow(ctx context.Context, flowID int64, budget time.Duration) error
	CapacityStats(ctx context.Context) (FlowCapacityStats, error)
	StartWatchdog(ctx context.Context)
	StopWatched(ctx context.Context)
	RenameFlowsProvider(ctx context.Context, userID int64, oldName, newName provider.ProviderName) error
	ResetFlowsProviderToDefault(
		ctx context.Context,
		userID int64,
		oldName provider.ProviderName,
		prvtype provider.ProviderType,
	) error
}

const (
	// defaultFlowPrepareTimeout bounds the background preparation of a new flow.
	// It is generous because it covers the provider's setup calls, and only
	// exists so a stuck provider cannot pin the goroutine forever. A normal
	// build can spend 10-16 minutes starting its terminal container, so this
	// must not be tightened to the created-flow lease.
	defaultFlowPrepareTimeout = 30 * time.Minute
	// defaultFlowCreatedLease is how long a created row may go without a task or
	// a message log before the watchdog treats it as an orphan. It must stay
	// above the observed 10-16 minute startup window; a live preparation is
	// skipped by the watchdog, and only a row left behind by a dead process has
	// no entry.
	defaultFlowCreatedLease = 20 * time.Minute
)

// flowPrepareTimeout is configurable so an operator can bound preparation
// without rebuilding the image. Invalid values fall back to the default.
func flowPrepareTimeout() time.Duration {
	return durationFromEnv("OPSAGI_FLOW_PREPARE_TIMEOUT", defaultFlowPrepareTimeout)
}

// flowCreatedLease is the created-flow orphan lease, configurable separately so
// a deployment can keep a longer audit window without changing preparation.
func flowCreatedLease() time.Duration {
	return durationFromEnv("OPSAGI_FLOW_CREATED_LEASE", defaultFlowCreatedLease)
}

func durationFromEnv(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}

	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		logrus.WithFields(logrus.Fields{"name": name, "value": raw}).
			Warn("invalid duration; using the default")

		return fallback
	}

	return value
}

// reassignProviderTimeout bounds the provider reference sweep. It is generous
// for two indexed UPDATEs and only exists so a stuck database cannot pin the
// goroutine forever once the sweep is detached from the request context.
const reassignProviderTimeout = 30 * time.Second

// flowFinishTimeout bounds closing a flow once it is detached from the request
// context. It is generous because it covers stopping and removing the sandbox
// containers, and only exists so a stuck docker daemon cannot pin the goroutine
// forever.
const flowFinishTimeout = 5 * time.Minute

// flowLeftoversTimeout bounds closing what the worker did not hold in memory.
// It is separate from flowFinishTimeout because those writes must still land
// after a stuck sandbox has spent the whole finish budget.
const flowLeftoversTimeout = 30 * time.Second

// flowEntry is one flow's slot in the registry. fc.mx guards its fields; op is
// held across a lifecycle call and must never be taken while fc.mx is held.
type flowEntry struct {
	op        chan struct{}
	worker    FlowWorker
	preparing bool
	closing   bool
	committed bool
	abort     context.CancelFunc

	// done is closed once the teardown of an unloaded flow has ended and its
	// slot is gone; it is nil on a slot that holds a worker or a preparation.
	done chan struct{}
}

func newFlowEntry() *flowEntry {
	return &flowEntry{op: make(chan struct{}, 1)}
}

func (e *flowEntry) acquire(ctx context.Context) bool {
	select {
	case e.op <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *flowEntry) lock() {
	e.op <- struct{}{}
}

func (e *flowEntry) release() {
	<-e.op
}

func (e *flowEntry) available() bool {
	return e.worker != nil && !e.preparing && !e.closing
}

type flowController struct {
	db     database.Querier
	mx     *sync.Mutex
	cfg    *config.Config
	flows  map[int64]*flowEntry
	docker docker.DockerClient
	provs  providers.ProviderController
	subs   subscriptions.SubscriptionsController
	alc    AgentLogController
	mlc    MsgLogController
	aslc   AssistantLogController
	slc    SearchLogController
	tlc    TermLogController
	vslc   VectorStoreLogController
	tclc   ToolCallLogController
	sc     ScreenshotController

	build func(ctx context.Context, flow database.Flow, fwc newFlowWorkerCtx, commit func() error) (FlowWorker, error)

	watchdog *flowWatchdog

	capacityMX           sync.Mutex
	capacityReservations int
	createFailures       atomic.Int64
	capacityRejections   atomic.Int64
	createdReclaims      atomic.Int64
	failureMX            sync.Mutex
	lastCreateFailure    flowCreateFailure

	idempotencyMX sync.Mutex
	idempotency   map[string]*flowIdempotencyEntry

	// watched is the set of flows the watchdog has replayed in this process.
	// Boot uses it to stop them before restore replays them a second time.
	watchedMX sync.Mutex
	watched   map[int64]struct{}
}

func NewFlowController(
	db database.Querier,
	cfg *config.Config,
	docker docker.DockerClient,
	provs providers.ProviderController,
	subs subscriptions.SubscriptionsController,
) FlowController {
	fc := &flowController{
		db:          db,
		mx:          &sync.Mutex{},
		cfg:         cfg,
		flows:       make(map[int64]*flowEntry),
		docker:      docker,
		provs:       provs,
		subs:        subs,
		alc:         NewAgentLogController(db),
		mlc:         NewMsgLogController(db),
		aslc:        NewAssistantLogController(db),
		slc:         NewSearchLogController(db),
		tlc:         NewTermLogController(db),
		vslc:        NewVectorStoreLogController(db),
		tclc:        NewToolCallLogController(db),
		sc:          NewScreenshotController(db),
		build:       buildFlowWorker,
		watched:     make(map[int64]struct{}),
		idempotency: make(map[string]*flowIdempotencyEntry),
	}
	fc.watchdog = newFlowWatchdog(fc)

	return fc
}

// StartWatchdog runs the watchdog loop. Housekeeping always runs: created-flow
// orphan reclamation, waiting-flow expiry, stale-running reclamation and
// terminal reconciliation must not depend on the replay opt-in. Automatic
// replay is gated separately in flowWatchdog.consider's resumeRetry branch by
// FlowAutoResumeEnabled.
//
// It returns once the loop has stopped, so a caller may run it in its own
// goroutine and close it by cancelling ctx.
func (fc *flowController) StartWatchdog(ctx context.Context) {
	fc.watchdog.Run(ctx)
}

// watch marks a flow the watchdog has replayed, so StopWatched can bring that
// replay down at the next boot.
func (fc *flowController) watch(flowID int64) {
	fc.watchedMX.Lock()
	defer fc.watchedMX.Unlock()

	fc.watched[flowID] = struct{}{}
}

// watchedFlows returns the flows this process replayed, sorted.
func (fc *flowController) watchedFlows() []int64 {
	fc.watchedMX.Lock()
	defer fc.watchedMX.Unlock()

	ids := make([]int64, 0, len(fc.watched))
	for id := range fc.watched {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	return ids
}

// StopWatched stops the flows the watchdog replayed before this process ended.
//
// Restore replays an unfinished flow on every boot, and a flow the watchdog had
// already given up on then runs again with a budget that forgets it was ever
// tried: flow 12 was replayed twenty-one times across a weekend. Stopping it
// here leaves it finished for the operator to inspect, which is what giving up
// meant. It runs before restore, so there is no worker to stop.
func (fc *flowController) StopWatched(ctx context.Context) {
	for _, flowID := range fc.watchedFlows() {
		if err := fc.finishFlowWithin(ctx, flowID, flowFinishTimeout); err != nil {
			logrus.WithContext(ctx).WithField("flow_id", flowID).WithError(err).
				Warn("a flow the watchdog replayed could not be stopped; restore may run it again")
			continue
		}

		fc.recordStop(ctx, flowID)

		logrus.WithContext(ctx).WithField("flow_id", flowID).Info("stopped a flow the watchdog had replayed")
	}

	fc.watchedMX.Lock()
	defer fc.watchedMX.Unlock()

	clear(fc.watched)
}

// recordStop explains a boot-time stop in the flow's own message log, where the
// operator looks first.
func (fc *flowController) recordStop(ctx context.Context, flowID int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), watchdogMsgLogBudget)
	defer cancel()

	msg := fmt.Sprintf(
		"Watchdog: flow %d is stopped. An earlier run replayed it until it stopped on a refusal that replaying reproduces, so this restart left it finished instead of running it again. Open the last task to see what it stopped on.", flowID)
	pub := fc.subs.NewFlowPublisher(0, flowID)
	mlw, err := fc.mlc.NewFlowMsgLog(ctx, flowID, pub)
	if err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flowID).WithError(err).Warn("a stopped flow has no note on why it did not continue")

		return
	}
	if _, err := mlw.PutFlowMsgResult(ctx, database.MsglogTypeReport, "", msg, "", database.MsglogResultFormatPlain); err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flowID).WithError(err).Warn("a stopped flow has no note on why it did not continue")
	}
}

func (fc *flowController) register(flowID int64, worker FlowWorker) *flowEntry {
	fc.mx.Lock()
	defer fc.mx.Unlock()

	entry := newFlowEntry()
	entry.worker = worker
	fc.flows[flowID] = entry

	return entry
}

func (fc *flowController) unregister(flowID int64, entry *flowEntry) {
	fc.mx.Lock()
	defer fc.mx.Unlock()

	if fc.flows[flowID] == entry {
		delete(fc.flows, flowID)
	}
}

// lockSettled takes fc.mx once no teardown of an unloaded flow holds flowID's
// slot, so a delete or a new assistant acts on the flow the teardown left and
// not on containers still being removed. It returns with fc.mx held, or with
// ctx's error and fc.mx released.
func (fc *flowController) lockSettled(ctx context.Context, flowID int64) (*flowEntry, bool, error) {
	for {
		fc.mx.Lock()
		entry, ok := fc.flows[flowID]
		if !ok || entry.done == nil {
			return entry, ok, nil
		}
		done := entry.done
		fc.mx.Unlock()

		select {
		case <-done:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

func (fc *flowController) entryOf(flowID int64) (*flowEntry, bool) {
	fc.mx.Lock()
	defer fc.mx.Unlock()

	entry, ok := fc.flows[flowID]
	if !ok || !entry.available() {
		return nil, false
	}

	return entry, true
}

// claim hands out a flow with its lifecycle lock already held: the caller must
// release it with defer entry.release().
func (fc *flowController) claim(ctx context.Context, flowID int64) (*flowEntry, FlowWorker, bool) {
	entry, ok := fc.entryOf(flowID)
	if !ok {
		return nil, nil, false
	}

	if !entry.acquire(ctx) {
		return nil, nil, false
	}

	fc.mx.Lock()
	still := fc.flows[flowID] == entry && entry.available()
	worker := entry.worker
	fc.mx.Unlock()

	if !still {
		entry.release()
		return nil, nil, false
	}

	return entry, worker, true
}

func (fc *flowController) LoadFlows(ctx context.Context) error {
	flows, err := fc.db.GetFlows(ctx)
	if err != nil {
		return fmt.Errorf("failed to load flows: %w", err)
	}

	for _, flow := range flows {
		if !fc.shouldLoadFlow(ctx, flow) {
			continue
		}

		fw, err := LoadFlowWorker(ctx, flow, fc.flowWorkerCtx())
		if err != nil {
			if errors.Is(err, ErrNothingToLoad) {
				continue
			}

			logrus.WithContext(ctx).WithError(err).Errorf("failed to load flow %d", flow.ID)
			continue
		}

		fc.register(flow.ID, fw)
	}

	return nil
}

// shouldLoadFlow keeps failed flows out of memory when automatic replay is
// disabled. Loading a failed flow prepares its sandbox eagerly; without the
// opt-in watchdog it would be a resident worker and container that nothing can
// ever feed, and every restart would recreate one per historical failure.
func (fc *flowController) shouldLoadFlow(ctx context.Context, flow database.Flow) bool {
	if flow.Status != database.FlowStatusFailed {
		return true
	}
	if fc.cfg == nil || !fc.cfg.FlowAutoResumeEnabled {
		return false
	}

	return fc.failedFlowIsWorthLoading(ctx, flow)
}

// failedFlowIsWorthLoading applies the watchdog's own verdict before a failed
// flow is given a worker. A flow that stopped on a refusal is not replayed, so
// loading it only holds a sandbox and a worker goroutine for a flow nothing will
// ever push.
func (fc *flowController) failedFlowIsWorthLoading(ctx context.Context, flow database.Flow) bool {
	tasks, err := fc.db.GetFlowTasks(ctx, flow.ID)
	if err != nil {
		logrus.WithContext(ctx).WithError(err).Errorf("failed to read the tasks of failed flow %d", flow.ID)
		return false
	}

	stopped, result := stoppedKind(flow, tasks)
	if stopped == nil {
		return false
	}

	return classifyStop(result) == resumeRetry
}

func (fc *flowController) CreateFlow(
	ctx context.Context,
	userID int64,
	input string,
	flowType string,
	capabilityMode string,
	prvname provider.ProviderName,
	prvtype provider.ProviderType,
	resources []database.UserResource,
) (int64, error) {
	return fc.CreateFlowWithMode(
		ctx, userID, input, flowType, capabilityMode, fc.defaultFlowMode(), true, prvname, prvtype, resources,
	)
}

// CreateFlowWithMode is the creation door for callers that expose the operating
// mode. The requested mode is intent; reserveFlow decides the effective one.
func (fc *flowController) CreateFlowWithMode(
	ctx context.Context,
	userID int64,
	input string,
	flowType string,
	capabilityMode string,
	requestedMode string,
	allowModeDowngrade bool,
	prvname provider.ProviderName,
	prvtype provider.ProviderType,
	resources []database.UserResource,
) (int64, error) {
	return fc.createFlowWithModeAndAlert(
		ctx, userID, input, flowType, capabilityMode, requestedMode, allowModeDowngrade,
		nil, prvname, prvtype, resources,
	)
}

// CreateFlowWithAlertContext is the creation door for incident-driven flows.
// The alert context is persisted with the flow so a replay keeps the same
// target instead of rediscovering a host shared with other incidents.
func (fc *flowController) CreateFlowWithAlertContext(
	ctx context.Context,
	userID int64,
	input string,
	flowType string,
	capabilityMode string,
	requestedMode string,
	allowModeDowngrade bool,
	alertContext json.RawMessage,
	prvname provider.ProviderName,
	prvtype provider.ProviderType,
	resources []database.UserResource,
) (int64, error) {
	return fc.createFlowWithModeAndAlert(
		ctx, userID, input, flowType, capabilityMode, requestedMode, allowModeDowngrade,
		alertContext, prvname, prvtype, resources,
	)
}

func (fc *flowController) createFlowWithModeAndAlert(
	ctx context.Context,
	userID int64,
	input string,
	flowType string,
	capabilityMode string,
	requestedMode string,
	allowModeDowngrade bool,
	alertContext json.RawMessage,
	prvname provider.ProviderName,
	prvtype provider.ProviderType,
	resources []database.UserResource,
) (int64, error) {
	if _, err := tools.ParseAlertContext(alertContext); err != nil {
		return 0, newFlowCreateError(
			CodeFlowInvalidAlertContext,
			fmt.Sprintf("invalid alert context: %v", err),
			err,
		)
	}
	if strings.TrimSpace(requestedMode) == "" {
		requestedMode = fc.defaultFlowMode()
	}

	fwc := newFlowWorkerCtx{
		userID:             userID,
		input:              input,
		flowType:           flowType,
		capabilityMode:     capabilityMode,
		requestedMode:      requestedMode,
		allowModeDowngrade: allowModeDowngrade,
		prvname:            prvname,
		prvtype:            prvtype,
		resources:          resources,
		alertContext:       alertContext,
		flowWorkerCtx:      fc.flowWorkerCtx(),
	}

	if key := flowIdempotencyKeyFromContext(ctx); key != "" {
		return fc.createFlowIdempotent(ctx, key, fwc)
	}

	return fc.createFlow(ctx, fwc)
}

func (fc *flowController) defaultFlowMode() string {
	if fc.cfg == nil {
		return string(mode.Autonomous)
	}
	value := strings.TrimSpace(fc.cfg.FlowDefaultMode)
	if value == "" {
		return string(mode.Autonomous)
	}
	if _, err := mode.Parse(value); err != nil {
		return string(mode.Autonomous)
	}

	return strings.ToLower(value)
}

// WithFlowIdempotencyKey binds a client retry key to the request context.
// Transport layers that receive an Idempotency-Key header should attach it
// here; the controller then returns the first flow instead of creating a
// duplicate one.
func WithFlowIdempotencyKey(ctx context.Context, key string) context.Context {
	key = strings.TrimSpace(key)
	if key == "" {
		return ctx
	}

	return context.WithValue(ctx, flowIdempotencyKeyContextKey{}, key)
}

type flowIdempotencyKeyContextKey struct{}

func flowIdempotencyKeyFromContext(ctx context.Context) string {
	key, _ := ctx.Value(flowIdempotencyKeyContextKey{}).(string)

	return strings.TrimSpace(key)
}

func (fc *flowController) createFlow(ctx context.Context, fwc newFlowWorkerCtx) (int64, error) {
	flow, err := fc.reserveNewFlow(ctx, fwc)
	if err != nil {
		return 0, err
	}

	entry, installed := fc.reserveEntry(flow.ID)
	if !installed || entry == nil {
		cause := fmt.Errorf("flow %d already has a preparation slot", flow.ID)
		fc.recordCreateFailure(CodeFlowReservationFailed, -1, maxActiveFlows())
		fc.failFlow(context.WithoutCancel(ctx), flow, cause)

		return 0, newFlowCreateError(
			CodeFlowReservationFailed, cause.Error(), errors.Join(ErrFlowReservationFailed, cause),
		)
	}

	fc.subs.NewFlowPublisher(fwc.userID, flow.ID).FlowCreated(ctx, flow, nil)

	go fc.prepareFlow(ctx, entry, flow, func(c context.Context, commit func() error) (FlowWorker, error) {
		return fc.build(c, flow, fwc, commit)
	})

	return flow.ID, nil
}

func (fc *flowController) reserveNewFlow(ctx context.Context, fwc newFlowWorkerCtx) (database.Flow, error) {
	release, err := fc.reserveCapacity(ctx)
	if err != nil {
		return database.Flow{}, err
	}
	defer release()

	flow, err := reserveFlow(ctx, fwc)
	if err != nil {
		code := modeErrorCode(err)
		fc.recordCreateFailure(code, -1, maxActiveFlows())

		return database.Flow{}, newFlowCreateError(
			code,
			fmt.Sprintf("failed to reserve a flow for user %d: %v", fwc.userID, err),
			errors.Join(ErrFlowReservationFailed, err),
		)
	}
	if flow.ID <= 0 {
		fc.recordCreateFailure(CodeFlowReservationFailed, -1, maxActiveFlows())

		return database.Flow{}, newFlowCreateError(
			CodeFlowReservationFailed,
			fmt.Sprintf("flow reservation returned id %d", flow.ID),
			ErrFlowReservationFailed,
		)
	}

	return flow, nil
}

func (fc *flowController) createFlowIdempotent(
	ctx context.Context, key string, fwc newFlowWorkerCtx,
) (int64, error) {
	fingerprint := flowCreateFingerprint(fwc)
	lockKey := strconv.FormatInt(fwc.userID, 10) + ":" + key

	fc.idempotencyMX.Lock()
	if fc.idempotency == nil {
		fc.idempotency = make(map[string]*flowIdempotencyEntry)
	}
	for staleKey, stale := range fc.idempotency {
		if time.Since(stale.createdAt) <= flowIdempotencyTTL {
			continue
		}
		select {
		case <-stale.ready:
			delete(fc.idempotency, staleKey)
		default:
		}
	}

	if existing, ok := fc.idempotency[lockKey]; ok {
		if existing.fingerprint != fingerprint {
			fc.idempotencyMX.Unlock()

			return 0, newFlowCreateError(
				CodeFlowIdempotency,
				"the idempotency key was already used with a different request",
				ErrFlowIdempotency,
			)
		}
		fc.idempotencyMX.Unlock()

		select {
		case <-existing.ready:
			return existing.flowID, existing.err
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}

	entry := &flowIdempotencyEntry{
		ready:       make(chan struct{}),
		fingerprint: fingerprint,
		createdAt:   time.Now(),
	}
	fc.idempotency[lockKey] = entry
	fc.idempotencyMX.Unlock()

	flowID, err := fc.createFlow(ctx, fwc)

	fc.idempotencyMX.Lock()
	entry.flowID = flowID
	entry.err = err
	if err != nil && fc.idempotency[lockKey] == entry {
		delete(fc.idempotency, lockKey)
	}
	close(entry.ready)
	fc.idempotencyMX.Unlock()

	return flowID, err
}

func flowCreateFingerprint(fwc newFlowWorkerCtx) string {
	payload, err := json.Marshal(struct {
		UserID             int64                   `json:"user_id"`
		Input              string                  `json:"input"`
		FlowType           string                  `json:"flow_type"`
		CapabilityMode     string                  `json:"capability_mode"`
		RequestedMode      string                  `json:"requested_mode"`
		AllowModeDowngrade bool                    `json:"allow_mode_downgrade"`
		AlertContext       json.RawMessage         `json:"alert_context"`
		ProviderName       string                  `json:"provider_name"`
		ProviderType       string                  `json:"provider_type"`
		Resources          []database.UserResource `json:"resources"`
	}{
		UserID:             fwc.userID,
		Input:              fwc.input,
		FlowType:           fwc.flowType,
		CapabilityMode:     fwc.capabilityMode,
		RequestedMode:      fwc.requestedMode,
		AllowModeDowngrade: fwc.allowModeDowngrade,
		AlertContext:       fwc.alertContext,
		ProviderName:       fwc.prvname.String(),
		ProviderType:       fwc.prvtype.String(),
		Resources:          fwc.resources,
	})
	if err != nil {
		payload = []byte(fmt.Sprintf("%d\x00%s\x00%s", fwc.userID, fwc.input, fwc.flowType))
	}

	return fmt.Sprintf("%x", sha256.Sum256(payload))
}

func modeErrorCode(err error) string {
	switch {
	case errors.Is(err, mode.ErrAutonomousNotReady):
		return "AUTONOMOUS_NOT_READY"
	case errors.Is(err, mode.ErrHITLNotReady):
		return "HITL_NOT_READY"
	case errors.Is(err, mode.ErrInvalidMode):
		return "INVALID_FLOW_MODE"
	default:
		return CodeFlowReservationFailed
	}
}

func (fc *flowController) reserveCapacity(ctx context.Context) (func(), error) {
	fc.capacityMX.Lock()
	defer fc.capacityMX.Unlock()

	limit := maxActiveFlows()
	active, err := fc.db.CountActiveFlows(ctx)
	if err != nil {
		fc.recordCreateFailure(CodeFlowCapacityCheck, -1, limit)

		return nil, newFlowCreateError(
			CodeFlowCapacityCheck,
			fmt.Sprintf("failed to count active flows: %v", err),
			errors.Join(ErrFlowCapacityCheck, err),
		)
	}

	reserved := int64(fc.capacityReservations)
	if active+reserved >= int64(limit) {
		fc.recordCreateFailure(CodeFlowCapacityExceeded, active, limit)

		return nil, newFlowCreateError(
			CodeFlowCapacityExceeded,
			fmt.Sprintf("active flows %d (including %d pending reservations) reached the limit of %d", active, reserved, limit),
			ErrFlowCapacityExceeded,
		)
	}

	fc.capacityReservations++

	released := false
	return func() {
		fc.capacityMX.Lock()
		defer fc.capacityMX.Unlock()

		if released {
			return
		}
		released = true
		fc.capacityReservations--
	}, nil
}

func maxActiveFlows() int {
	raw := strings.TrimSpace(os.Getenv("OPSAGI_MAX_ACTIVE_FLOWS"))
	if raw == "" {
		return defaultMaxActiveFlows
	}

	limit, err := strconv.Atoi(raw)
	if err != nil || limit <= 0 {
		logrus.WithField("value", raw).
			Warn("invalid OPSAGI_MAX_ACTIVE_FLOWS; using the default")

		return defaultMaxActiveFlows
	}

	return limit
}

func (fc *flowController) recordCreateFailure(code string, active int64, limit int) {
	fc.createFailures.Add(1)
	if code == CodeFlowCapacityExceeded {
		fc.capacityRejections.Add(1)
	}

	now := time.Now()
	fc.failureMX.Lock()
	fc.lastCreateFailure = flowCreateFailure{code: code, at: now}
	fc.failureMX.Unlock()

	fields := logrus.Fields{
		"code":             code,
		"max_active_flows": limit,
	}
	if active >= 0 {
		fields["active_flows"] = active
	}
	logrus.WithFields(fields).Warn("flow creation failed")
}

func (fc *flowController) CapacityStats(ctx context.Context) (FlowCapacityStats, error) {
	fc.capacityMX.Lock()
	reservations := fc.capacityReservations
	fc.capacityMX.Unlock()

	active, err := fc.db.CountActiveFlows(ctx)
	if err != nil {
		return FlowCapacityStats{}, newFlowCreateError(
			CodeFlowCapacityCheck,
			fmt.Sprintf("failed to count active flows: %v", err),
			errors.Join(ErrFlowCapacityCheck, err),
		)
	}

	stats := FlowCapacityStats{
		Active:             active,
		MaxActiveFlows:     maxActiveFlows(),
		Reservations:       reservations,
		Resident:           fc.residentCount(),
		CreateFailures:     fc.createFailures.Load(),
		CapacityRejections: fc.capacityRejections.Load(),
		CreatedReclaims:    fc.createdReclaims.Load(),
	}
	fc.failureMX.Lock()
	stats.LastFailureCode = fc.lastCreateFailure.code
	stats.LastFailureAt = fc.lastCreateFailure.at
	fc.failureMX.Unlock()

	return stats, nil
}

func (fc *flowController) residentCount() int {
	fc.mx.Lock()
	defer fc.mx.Unlock()

	count := 0
	for _, entry := range fc.flows {
		if entry.available() {
			count++
		}
	}

	return count
}

func (fc *flowController) prepareFlow(
	ctx context.Context,
	entry *flowEntry,
	flow database.Flow,
	build func(context.Context, func() error) (FlowWorker, error),
) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flowPrepareTimeout())
	defer cancel()

	fc.mx.Lock()
	entry.abort = cancel
	fc.mx.Unlock()

	entry.lock()
	defer entry.release()

	worker, err := build(ctx, func() error { return fc.commitPreparation(entry) })
	logger := logrus.WithContext(ctx).WithField("flow_id", flow.ID)

	fc.mx.Lock()
	entry.preparing = false
	entry.worker = worker
	abandoned := !entry.committed && (entry.closing || fc.flows[flow.ID] != entry)
	if err != nil || abandoned {
		if fc.flows[flow.ID] == entry {
			delete(fc.flows, flow.ID)
		}
	}
	fc.mx.Unlock()

	switch {
	case abandoned && worker != nil:
		finishCtx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), flowFinishTimeout)
		defer cancelFinish()

		if err := worker.Finish(finishCtx); err != nil {
			logger.WithError(err).Error("failed to release a flow that was closed while it was preparing")
		}
	case abandoned:
		logger.WithError(err).Warn("a flow closed while preparing failed to prepare")
	case err != nil:
		logger.WithError(err).Error("failed to prepare a flow")
		fc.failFlow(ctx, flow, err)
	}
}

func (fc *flowController) failFlow(ctx context.Context, flow database.Flow, cause error) error {
	// The caller reaches here with the preparation deadline already spent, so the
	// context it hands over refuses every write: the flow would stay "created" and
	// its owner would read a row that never says why nothing happened.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flowFinishTimeout)
	defer cancel()

	logger := logrus.WithContext(ctx).WithField("flow_id", flow.ID)
	pub := fc.subs.NewFlowPublisher(flow.UserID, flow.ID)

	// Persist the terminal status before writing the audit message. If the status
	// update fails, a retry must still see a created row with no message log:
	// otherwise the watchdog would treat the row as active and never reclaim it.
	failed, err := fc.db.UpdateFlowStatus(ctx, database.UpdateFlowStatusParams{
		ID:     flow.ID,
		Status: database.FlowStatusFailed,
	})
	if err != nil {
		logger.WithError(err).Error("failed to mark a flow failed after its preparation broke")
		return fmt.Errorf("failed to mark flow %d failed: %w", flow.ID, err)
	}

	if mlw, err := fc.mlc.NewFlowMsgLog(ctx, flow.ID, pub); err != nil {
		logger.WithError(err).Warn("failed to open the message log of a flow that could not start")
	} else if _, err := mlw.PutFlowMsg(
		ctx, database.MsglogTypeReport, "", fmt.Sprintf("This flow could not be started: %s", cause),
	); err != nil {
		logger.WithError(err).Warn("failed to record why a flow could not start")
	}

	containers, err := fc.db.GetFlowContainers(ctx, flow.ID)
	if err != nil {
		logger.WithError(err).Warn("failed to read containers of a failed flow, publishing it without them")
	}

	pub.FlowUpdated(ctx, failed, containers)

	return nil
}

func (fc *flowController) flowWorkerCtx() flowWorkerCtx {
	return flowWorkerCtx{
		db:     fc.db,
		cfg:    fc.cfg,
		docker: fc.docker,
		provs:  fc.provs,
		subs:   fc.subs,
		flowProviderControllers: flowProviderControllers{
			mlc:  fc.mlc,
			aslc: fc.aslc,
			alc:  fc.alc,
			slc:  fc.slc,
			tlc:  fc.tlc,
			vslc: fc.vslc,
			tclc: fc.tclc,
			sc:   fc.sc,
		},
	}
}

func (fc *flowController) CreateAssistant(
	ctx context.Context,
	userID int64,
	flowID int64,
	input string,
	prvname provider.ProviderName,
	prvtype provider.ProviderType,
	resources []database.UserResource,
) (int64, error) {
	fwc := newFlowWorkerCtx{
		userID:        userID,
		input:         input,
		dryRun:        true,
		prvname:       prvname,
		prvtype:       prvtype,
		flowWorkerCtx: fc.flowWorkerCtx(),
	}

	entry, flowID, prepare, err := fc.flowForAssistant(ctx, flowID, fwc)
	if err != nil {
		return 0, err
	}

	awc := newAssistantWorkerCtx{
		userID:        userID,
		flowID:        flowID,
		input:         input,
		prvname:       prvname,
		prvtype:       prvtype,
		resources:     resources,
		flowWorkerCtx: fwc.flowWorkerCtx,
	}

	assistant, err := reserveAssistant(ctx, awc)
	if err != nil {
		go prepare(ctx)

		return 0, fmt.Errorf("failed to create assistant: %w", err)
	}

	fc.subs.NewFlowPublisher(userID, flowID).AssistantCreated(ctx, assistant)

	go func() {
		prepare(ctx)
		fc.prepareAssistant(ctx, entry, assistant, awc)
	}()

	return assistant.ID, nil
}

func (fc *flowController) flowForAssistant(
	ctx context.Context, flowID int64, fwc newFlowWorkerCtx,
) (*flowEntry, int64, func(context.Context), error) {
	if flowID == 0 {
		flow, err := fc.reserveNewFlow(ctx, fwc)
		if err != nil {
			return nil, 0, nil, err
		}

		entry, installed := fc.reserveEntry(flow.ID)
		if !installed || entry == nil {
			cause := fmt.Errorf("flow %d already has a preparation slot", flow.ID)
			fc.recordCreateFailure(CodeFlowReservationFailed, -1, maxActiveFlows())
			fc.failFlow(context.WithoutCancel(ctx), flow, cause)

			return nil, 0, nil, newFlowCreateError(
				CodeFlowReservationFailed, cause.Error(), errors.Join(ErrFlowReservationFailed, cause),
			)
		}
		fc.subs.NewFlowPublisher(fwc.userID, flow.ID).FlowCreated(ctx, flow, nil)

		return entry, flow.ID, func(c context.Context) {
			fc.prepareFlow(c, entry, flow, func(c context.Context, commit func() error) (FlowWorker, error) {
				fw, err := fc.build(c, flow, fwc, commit)
				if err != nil {
					return nil, err
				}

				if err := fw.SetStatus(c, database.FlowStatusWaiting); err != nil {
					return nil, fmt.Errorf("failed to set flow %d status: %w", flow.ID, err)
				}

				return fw, nil
			})
		}, nil
	}

	entry, loaded, err := fc.lockSettled(ctx, flowID)
	if err != nil {
		return nil, 0, nil, err
	}
	closing := loaded && entry.closing
	preparing := loaded && entry.preparing
	fc.mx.Unlock()

	switch {
	case closing:
		return nil, 0, nil, ErrFlowNotFound
	case preparing:
		return nil, 0, nil, fmt.Errorf("flow %d is not ready yet", flowID)
	}

	flow, err := fc.db.GetFlow(ctx, flowID)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("failed to get flow %d: %w", flowID, err)
	}

	switch flow.Status {
	case database.FlowStatusCreated:
		return nil, 0, nil, fmt.Errorf("flow %d is not completed", flowID)
	case database.FlowStatusRunning, database.FlowStatusWaiting:
		if loaded {
			return entry, flowID, func(context.Context) {}, nil
		}
	case database.FlowStatusFinished, database.FlowStatusFailed:
	default:
		return nil, 0, nil, fmt.Errorf("flow %d is in unknown status: %s", flowID, flow.Status)
	}

	reloaded, installed := fc.reserveEntry(flowID)
	if !installed {
		serving, ok := fc.entryOf(flowID)
		if !ok {
			return nil, 0, nil, fmt.Errorf("flow %d is not ready yet", flowID)
		}

		return serving, flowID, func(context.Context) {}, nil
	}

	return reloaded, flowID, func(c context.Context) {
		fc.prepareFlow(c, reloaded, flow, func(c context.Context, _ func() error) (FlowWorker, error) {
			renewed, err := fc.db.UpdateFlowStatus(c, database.UpdateFlowStatusParams{
				ID:     flowID,
				Status: database.FlowStatusWaiting,
			})
			if err != nil {
				return nil, fmt.Errorf("failed to renew flow %d status: %w", flowID, err)
			}

			return LoadFlowWorker(c, renewed, fc.flowWorkerCtx())
		})
	}, nil
}

func (fc *flowController) prepareAssistant(
	ctx context.Context,
	entry *flowEntry,
	assistant database.Assistant,
	awc newAssistantWorkerCtx,
) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flowPrepareTimeout())
	defer cancel()

	fc.mx.Lock()
	ready := entry.available()
	fw := entry.worker
	fc.mx.Unlock()

	logger := logrus.WithContext(ctx).WithFields(logrus.Fields{
		"flow_id":      awc.flowID,
		"assistant_id": assistant.ID,
	})

	if !ready {
		logger.Error("an assistant was asked for on a flow that could not be started")
		fc.failAssistant(ctx, awc.userID, assistant, fmt.Errorf("flow %d could not be started", awc.flowID))

		return
	}

	awc.fw = fw

	if _, err := buildAssistantWorker(ctx, assistant, awc); err != nil {
		if errors.Is(err, ErrFlowAlreadyStopped) {
			logger.WithError(err).Warn("the flow finished while its assistant was being prepared")
			return
		}

		logger.WithError(err).Error("failed to prepare an assistant")
	}
}

func (fc *flowController) failAssistant(
	ctx context.Context, userID int64, assistant database.Assistant, cause error,
) {
	failed, err := fc.db.UpdateAssistantStatus(ctx, database.UpdateAssistantStatusParams{
		ID:     assistant.ID,
		Status: database.AssistantStatusFailed,
	})
	if err != nil {
		logrus.WithContext(ctx).WithError(err).
			Errorf("failed to mark assistant %d failed after %s", assistant.ID, cause)

		return
	}

	fc.subs.NewFlowPublisher(userID, assistant.FlowID).AssistantUpdated(ctx, failed)
}

// reserveEntry installs a preparing slot for flowID and reports whether this
// caller is the one that installed it; it never replaces a slot already there.
func (fc *flowController) reserveEntry(flowID int64) (*flowEntry, bool) {
	fc.mx.Lock()
	defer fc.mx.Unlock()

	if existing, taken := fc.flows[flowID]; taken {
		return existing, false
	}

	entry := newFlowEntry()
	entry.preparing = true
	fc.flows[flowID] = entry

	return entry, true
}

func (fc *flowController) commitPreparation(entry *flowEntry) error {
	fc.mx.Lock()
	defer fc.mx.Unlock()

	if entry.closing {
		return errFlowAbandoned
	}
	entry.committed = true

	return nil
}

func (fc *flowController) ListFlows(ctx context.Context) []FlowWorker {
	fc.mx.Lock()
	flows := make([]FlowWorker, 0, len(fc.flows))
	for _, entry := range fc.flows {
		if entry.available() {
			flows = append(flows, entry.worker)
		}
	}
	fc.mx.Unlock()

	sort.Slice(flows, func(i, j int) bool {
		return flows[i].GetFlowID() < flows[j].GetFlowID()
	})

	return flows
}

func (fc *flowController) GetFlow(ctx context.Context, flowID int64) (FlowWorker, error) {
	entry, ok := fc.entryOf(flowID)
	if !ok {
		return nil, ErrFlowNotFound
	}

	return entry.worker, nil
}

func (fc *flowController) StopFlow(ctx context.Context, flowID int64) error {
	entry, flow, ok := fc.claim(ctx, flowID)
	if !ok {
		stored, err := fc.db.GetFlow(ctx, flowID)
		if err == nil && (stored.Status == database.FlowStatusFinished || stored.Status == database.FlowStatusFailed) {
			return nil
		}

		return fc.missingFlowError(ctx, flowID)
	}
	defer entry.release()

	if err := flow.Stop(ctx); err != nil {
		return fmt.Errorf("failed to stop flow %d: %w", flowID, err)
	}

	return nil
}

func (fc *flowController) FinishFlow(ctx context.Context, flowID int64) error {
	return fc.finishFlowWithin(ctx, flowID, flowFinishTimeout)
}

func (fc *flowController) finishFlowWithin(ctx context.Context, flowID int64, budget time.Duration) error {
	entry, ok, err := fc.lockSettled(ctx, flowID)
	if err != nil {
		return err
	}
	if !ok {
		// A closing slot rather than fc.mx guards the teardown: other flows stay
		// served, and no assistant reloads this one while its containers go.
		entry = newFlowEntry()
		entry.closing = true
		entry.done = make(chan struct{})
		fc.flows[flowID] = entry
		fc.mx.Unlock()
		defer func() {
			fc.unregister(flowID, entry)
			close(entry.done)
		}()

		unloadedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()

		return fc.finishUnloadedFlow(unloadedCtx, flowID)
	}

	if entry.closing {
		fc.mx.Unlock()
		return nil
	}

	entry.closing = true
	abandon := entry.preparing && !entry.committed
	if abandon && entry.abort != nil {
		entry.abort()
	}
	fc.mx.Unlock()

	if abandon {
		preparingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()

		return fc.finishUnloadedFlow(preparingCtx, flowID)
	}

	entry.lock()
	defer entry.release()

	fc.mx.Lock()
	flow := entry.worker
	fc.mx.Unlock()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()

	defer fc.unregister(flowID, entry)

	if flow == nil {
		return fc.finishUnloadedFlow(ctx, flowID)
	}

	var finishErr error
	if err := flow.Finish(ctx); err != nil {
		finishErr = fmt.Errorf("failed to finish flow %d: %w", flowID, err)
	}

	leftoversCtx, cancelLeftovers := context.WithTimeout(context.WithoutCancel(ctx), flowLeftoversTimeout)
	defer cancelLeftovers()

	return errors.Join(finishErr, fc.finishFlowLeftovers(leftoversCtx, flowID))
}

// ReportFlow asks the flow's open task for its write-up. It returns once the
// report has been accepted, not once it has been written: see flowWorker.Report.
func (fc *flowController) ReportFlow(ctx context.Context, flowID int64, budget time.Duration) error {
	entry, flow, ok := fc.claim(ctx, flowID)
	if !ok {
		return fc.missingFlowError(ctx, flowID)
	}
	defer entry.release()

	return flow.Report(ctx, budget)
}

func (fc *flowController) RenameFlow(ctx context.Context, flowID int64, title string) error {
	entry, flow, ok := fc.claim(ctx, flowID)
	if !ok {
		return fc.missingFlowError(ctx, flowID)
	}
	defer entry.release()

	return flow.Rename(ctx, title)
}

// RenameFlowsProvider repoints every flow and assistant of userID that still
// refers to oldName at newName, after the user renamed a custom LLM provider.
func (fc *flowController) RenameFlowsProvider(
	ctx context.Context,
	userID int64,
	oldName, newName provider.ProviderName,
) error {
	return fc.reassignFlowsProvider(ctx, userID, oldName, newName)
}

// ResetFlowsProviderToDefault repoints every flow and assistant of userID that
// referred to a just-deleted custom LLM provider at the built-in name for its
// type, which is literally the type string ("qwen", "openai", ...) — see
// provider.DefaultProviderName*. That name always resolves, so the flow stays
// loadable instead of failing with "provider not found by name".
func (fc *flowController) ResetFlowsProviderToDefault(
	ctx context.Context,
	userID int64,
	oldName provider.ProviderName,
	prvtype provider.ProviderType,
) error {
	return fc.reassignFlowsProvider(ctx, userID, oldName, provider.ProviderName(prvtype))
}

// reassignFlowsProvider rewrites the provider reference stored on a user's flow
// and assistant rows. It deliberately does *not* touch loaded workers:
//
//   - Nothing here blocks on an LLM. Building a provider instance probes the
//     upstream API to resolve a tool call ID template, so switching loaded
//     workers inline would tie a "rename provider" click to LLM latency and give
//     the caller time to cancel the request mid-cascade.
//   - Nothing here takes fc.mx or reaches into a worker, so the cascade cannot
//     deadlock against, or stall, any other flow operation.
//
// A running flow picks the change up on the user's next input (which already
// re-resolves the provider by name and calls flowWorker.switchProvider) or on
// the next backend start (which rebuilds the provider from the DB row). Both
// paths compare the provider's raw configuration, so they also catch the case
// where the name did not change but the configuration behind it did.
//
// The two sweeps only match rows still bearing oldName, which makes the whole
// operation idempotent and safe to retry. They are issued independently and
// their errors are joined, so a failure on one table never silently skips the
// other.
func (fc *flowController) reassignFlowsProvider(
	ctx context.Context,
	userID int64,
	oldName, newName provider.ProviderName,
) error {
	logger := logrus.WithContext(ctx).WithFields(logrus.Fields{
		"user_id":  userID,
		"old_name": oldName.String(),
		"new_name": newName.String(),
	})

	if oldName == newName {
		logger.Debug("provider name unchanged, nothing to reassign")
		return nil
	}

	// Only references that would otherwise dangle get rewritten. oldName can
	// still resolve after the provider is gone when it named an override of a
	// built-in — an intentional feature — in which case the built-in answers to
	// that name again and the stored value is already correct. Rewriting it
	// anyway would repoint rows that predate the override, and (when the
	// override's type differed from the built-in it was named after) would send
	// them to the wrong default entirely.
	if _, err := fc.provs.GetProvider(ctx, oldName, userID); err == nil {
		logger.Debug("old provider name still resolves, nothing to reassign")
		return nil
	}

	// Detached from the caller's request context: these are two short statements
	// and the reference must not be left half-rewritten because a browser tab
	// was closed. The timeout keeps a stuck DB from pinning the goroutine.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reassignProviderTimeout)
	defer cancel()

	flows, flowsErr := fc.db.UpdateFlowsProviderNameByOldName(ctx, database.UpdateFlowsProviderNameByOldNameParams{
		NewName: newName.String(),
		UserID:  userID,
		OldName: oldName.String(),
	})
	if flowsErr != nil {
		logger.WithError(flowsErr).Error("failed to bulk-update flows provider name")
		flowsErr = fmt.Errorf("failed to bulk-update flows provider name: %w", flowsErr)
	}

	assistants, asstErr := fc.db.UpdateAssistantsProviderNameByOldName(
		ctx, database.UpdateAssistantsProviderNameByOldNameParams{
			NewName: newName.String(),
			UserID:  userID,
			OldName: oldName.String(),
		})
	if asstErr != nil {
		logger.WithError(asstErr).Error("failed to bulk-update assistants provider name")
		asstErr = fmt.Errorf("failed to bulk-update assistants provider name: %w", asstErr)
	}

	// Publishing happens only after both writes are done. A subscriber that is
	// not draining its channel makes each publish cost up to the subscription
	// send timeout, so doing it in between would let a wedged websocket client
	// eat the deadline and starve the second UPDATE.
	for _, flow := range flows {
		// Skipped rather than published with no containers: FlowUpdated carries
		// the full terminal list and the client replaces its cached value with
		// whatever arrives, so an empty list would wipe the flow's terminals in
		// the UI. Same handling as flowWorker.switchProvider.
		containers, err := fc.db.GetFlowContainers(ctx, flow.ID)
		if err != nil {
			logger.WithError(err).Warnf("failed to get containers for flow %d, skipping its update event", flow.ID)
			continue
		}
		fc.subs.NewFlowPublisher(userID, flow.ID).FlowUpdated(ctx, flow, containers)
	}

	for _, assistant := range assistants {
		fc.subs.NewFlowPublisher(userID, assistant.FlowID).AssistantUpdated(ctx, assistant)
	}

	logger.WithFields(logrus.Fields{
		"flows_updated":      len(flows),
		"assistants_updated": len(assistants),
	}).Info("provider reference reassigned")

	return errors.Join(flowsErr, asstErr)
}
