/*
 * Copyright 2026 InfAI (CC SES)
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *    http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/crashbrake"
	"github.com/SENERGY-Platform/automation-engine/pkg/debug"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/script"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/google/uuid"
)

type Config struct {
	// identifies this replica in job locks
	ReplicaId string
	// time zone for timer dates without offset and cron expressions
	Location *time.Location
	// concurrent tokens per instance (LONG-16)
	MaxTokens int
	// JSON size of a single variable and of all variables of an instance (LONG-08)
	MaxVariableBytes          int
	MaxInstanceVariablesBytes int
	// activity log entries per instance, as ring buffer (LONG-03)
	MaxActivities int
	// runs per instance with their incidents and element statistics, trimmed by the retention
	// (LONG-03)
	MaxRuns int
	// values in the activity log are truncated to this JSON size
	MaxActivityValueBytes int
	ScriptTimeout         time.Duration
	// shortest timer duration a model may use; cycles, schedules and computed values are
	// limited to it at runtime; 0 allows every duration
	MinTimerDuration time.Duration
	// task defaults if the element sets no senergy:retries and senergy:timeout (TASK-07)
	TaskTimeout time.Duration
	TaskRetries int
	// delay before a failed task is retried, multiplied by the attempt
	TaskRetryBackoff time.Duration
	PollInterval     time.Duration
	BatchSize        int
	// how long message ids are remembered for idempotent correlation (EVT-05)
	ReceiptRetention time.Duration
	// retention of history in days when neither deployment nor namespace set one, and the global
	// maximum, 0 for none (HIST-04)
	RetentionDefaultDays int
	RetentionMaxDays     int
	// newest model versions kept besides those a deployment refers to (MOD-07)
	ModelVersionsKept    int
	HousekeepingInterval time.Duration
	// false in roles that advance processes but do not execute jobs, e.g. the event worker:
	// jobs are created without checking that the task type runs here
	ExecutesTasks bool
	// full states for the history are written every MaxActivities/SnapshotsPerLog activity
	// entries, at least every SnapshotMaxAge, and at most SnapshotsKept are kept (DBG-14)
	SnapshotsPerLog int
	SnapshotMaxAge  time.Duration
	SnapshotsKept   int
	// how long the change stream keeps entries (SYNC-03)
	ChangeRetention time.Duration
	// upper bound of the database in bytes, 0 is unlimited; history is trimmed beyond the
	// retention when it is near (LONG-07)
	StorageBudget int64
}

func DefaultConfig() Config {
	return Config{
		ReplicaId:                 uuid.NewString(),
		Location:                  time.Local,
		MaxTokens:                 100,
		MaxVariableBytes:          1 << 20,
		MaxInstanceVariablesBytes: 4 << 20,
		MaxActivities:             10000,
		MaxRuns:                   100,
		MaxActivityValueBytes:     4096,
		ScriptTimeout:             2 * time.Second,
		TaskTimeout:               2 * time.Minute,
		TaskRetries:               0,
		TaskRetryBackoff:          5 * time.Second,
		PollInterval:              time.Second,
		BatchSize:                 100,
		ReceiptRetention:          24 * time.Hour,
		RetentionDefaultDays:      7,
		ModelVersionsKept:         50,
		HousekeepingInterval:      time.Minute,
		ExecutesTasks:             true,
		SnapshotsPerLog:           20,
		SnapshotMaxAge:            24 * time.Hour,
		SnapshotsKept:             30,
		ChangeRetention:           time.Hour,
	}
}

// Namespaces gives the engine the namespace configuration for checks at execution time (NS-03).
type Namespaces interface {
	Get(name string) (model.Namespace, bool)
}

// Notifier sends notifications to users; it is called after commit from the outbox (INC-02).
// An error without answer from the notifier is a NotifierUnreachableError.
type Notifier interface {
	Notify(ctx context.Context, n store.Notification) error
}

// NotifierUnreachableError is a failure of the notifier without answer, e.g. a timeout or a
// refused connection; unlike a refused message it holds for every notification alike.
type NotifierUnreachableError struct {
	Err error
}

func (this *NotifierUnreachableError) Error() string {
	return this.Err.Error()
}

func (this *NotifierUnreachableError) Unwrap() error {
	return this.Err
}

type Engine struct {
	store      *store.Store
	config     Config
	sandbox    *script.Sandbox
	brake      *crashbrake.Brake // nil while off; see SetCrashBrake
	blocklist  *script.Blocklist // scripts that ended the engine (EXPR-03)
	namespaces Namespaces
	logger     *slog.Logger
	metrics    Metrics
	notifier   Notifier

	tasksMux sync.RWMutex
	tasks    map[string]TaskType

	cacheMux sync.Mutex
	cache    map[string]*cachedVersion

	wake chan struct{}

	housekeepingMux  sync.Mutex
	lastHousekeeping time.Time
	// the last warning about the storage budget (LONG-07)
	lastBudgetWarning time.Time
	// cursors of the retention passes, which proceed in small steps
	retentionCursor string
	modelCursor     string
	// drawing the SVGs of versions stored without one, once per start
	svgs svgBackfill

	// replaced in tests, also while the engine runs; see now
	clock atomic.Pointer[func() time.Time]
}

const maxCachedProcesses = 1000

func New(s *store.Store, config Config, namespaces Namespaces, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	if config.Location == nil {
		config.Location = time.Local
	}
	sandbox := script.NewSandbox()
	sandbox.Timeout = config.ScriptTimeout
	sandbox.MaxResultBytes = config.MaxVariableBytes
	sandbox.Blocklist = script.NewBlocklist()
	result := &Engine{
		store:      s,
		config:     config,
		sandbox:    sandbox,
		blocklist:  sandbox.Blocklist,
		namespaces: namespaces,
		logger:     logger,
		metrics:    NoMetrics{},
		tasks:      map[string]TaskType{},
		cache:      map[string]*cachedVersion{},
		wake:       make(chan struct{}, 1),
	}
	result.SetClock(func() time.Time { return time.Now().UTC() })
	sandbox.Now = result.now
	return result
}

func (this *Engine) SetMetrics(metrics Metrics) {
	this.metrics = metrics
}

func (this *Engine) SetNotifier(notifier Notifier) {
	this.notifier = notifier
}

// SetCrashBrake records each script of an instance or a start timer as running in the brake, so
// that one that ends the process is stopped at the next start (EXPR-03, ApplyCrashDecisions).
func (this *Engine) SetCrashBrake(brake *crashbrake.Brake) {
	this.brake = brake
}

// limits of a namespace, falling back to the engine configuration (NS-07)
func (this *Engine) limits(namespace string) model.Limits {
	result := model.Limits{
		MaxTokens:                 this.config.MaxTokens,
		MaxVariableBytes:          this.config.MaxVariableBytes,
		MaxInstanceVariablesBytes: this.config.MaxInstanceVariablesBytes,
		MaxActivities:             this.config.MaxActivities,
		MaxRuns:                   this.config.MaxRuns,
	}
	ns, ok := this.namespaces.Get(namespace)
	if !ok {
		return result
	}
	if ns.Limits.MaxTokens > 0 {
		result.MaxTokens = ns.Limits.MaxTokens
	}
	if ns.Limits.MaxVariableBytes > 0 {
		result.MaxVariableBytes = ns.Limits.MaxVariableBytes
	}
	if ns.Limits.MaxInstanceVariablesBytes > 0 {
		result.MaxInstanceVariablesBytes = ns.Limits.MaxInstanceVariablesBytes
	}
	if ns.Limits.MaxActivities > 0 {
		result.MaxActivities = ns.Limits.MaxActivities
	}
	if ns.Limits.MaxRuns > 0 {
		result.MaxRuns = ns.Limits.MaxRuns
	}
	return result
}

func (this *Engine) Now() time.Time {
	return this.now()
}

// SetClock replaces the time source of the engine and of Date in its scripts; for tests. It may be
// called while the engine runs.
func (this *Engine) SetClock(now func() time.Time) {
	this.clock.Store(&now)
}

func (this *Engine) now() time.Time {
	return (*this.clock.Load())()
}

func (this *Engine) Store() *store.Store {
	return this.store
}

func (this *Engine) RegisterTaskType(name string, taskType TaskType) {
	this.tasksMux.Lock()
	defer this.tasksMux.Unlock()
	this.tasks[name] = taskType
}

func (this *Engine) TaskTypeAvailable(name string) bool {
	_, ok := this.taskType(name)
	return ok
}

func (this *Engine) taskType(name string) (TaskType, bool) {
	this.tasksMux.RLock()
	defer this.tasksMux.RUnlock()
	t, ok := this.tasks[name]
	return t, ok
}

// Rules returns the validation rules of a namespace, including the available task types.
func (this *Engine) Rules(namespace model.Namespace) bpmn.Rules {
	return bpmn.Rules{
		Elements:          namespace.Elements,
		TaskTypes:         namespace.TaskTypes,
		TaskTypeAvailable: this.TaskTypeAvailable,
		ForbidCycles:      namespace.ForbidCycles,
		MinTimerDuration:  this.config.MinTimerDuration,
		Blocklist:         this.blocklist,
	}
}

// signal wakes the scheduler, e.g. after a new job or timer has been created
func (this *Engine) signal() {
	select {
	case this.wake <- struct{}{}:
	default:
	}
}

// cachedVersion is a parsed deployment version
type cachedVersion struct {
	process    *bpmn.Process
	selections map[string]model.Selection
}

// process returns the parsed process of a deployment version, cached.
func (this *Engine) process(tx *store.Tx, deploymentId string, version int) (*bpmn.Process, error) {
	v, err := this.version(tx, deploymentId, version)
	if err != nil {
		return nil, err
	}
	return v.process, nil
}

// version returns a parsed deployment version, cached. The creation time is part of the key,
// because a deleted deployment id can be used again with other content.
func (this *Engine) version(tx *store.Tx, deploymentId string, version int) (*cachedVersion, error) {
	created, err := tx.DeploymentVersionCreated(deploymentId, version)
	if err != nil {
		return nil, err
	}
	if cached, ok := this.cached(deploymentId, version, created); ok {
		return cached, nil
	}
	v, err := tx.GetDeploymentVersion(deploymentId, version)
	if err != nil {
		return nil, err
	}
	return this.parse(v)
}

// ProcessOf returns the parsed process of a version read with its content, cached as by
// Process, without a query.
func (this *Engine) ProcessOf(v model.DeploymentVersion) (*bpmn.Process, error) {
	cached, ok := this.cached(v.DeploymentId, v.Version, v.CreatedAt)
	if !ok {
		var err error
		if cached, err = this.parse(v); err != nil {
			return nil, err
		}
	}
	return cached.process, nil
}

func versionKey(deploymentId string, version int, created time.Time) string {
	return fmt.Sprintf("%v/%v/%v", deploymentId, version, created.UnixMilli())
}

func (this *Engine) cached(deploymentId string, version int, created time.Time) (*cachedVersion, bool) {
	this.cacheMux.Lock()
	defer this.cacheMux.Unlock()
	cached, ok := this.cache[versionKey(deploymentId, version, created)]
	return cached, ok
}

// parse parses a version with its content and caches it
func (this *Engine) parse(v model.DeploymentVersion) (*cachedVersion, error) {
	p, _, err := bpmn.Parse(v.Xml)
	if err != nil {
		return nil, fmt.Errorf("deployment %v version %v: %w", v.DeploymentId, v.Version, err)
	}
	// the deploy validated them; what does not fit anymore is left out
	bpmn.ApplyParameters(p, v.Parameters)
	cached := &cachedVersion{process: p, selections: v.Selections}
	this.cacheMux.Lock()
	if len(this.cache) >= maxCachedProcesses {
		for k := range this.cache {
			delete(this.cache, k)
			break
		}
	}
	this.cache[versionKey(v.DeploymentId, v.Version, v.CreatedAt)] = cached
	this.cacheMux.Unlock()
	return cached, nil
}

// EventMessageName is the message name of a device or import event; it is stable across
// updates of the deployment (DEP-04).
func EventMessageName(deploymentId string, elementId string) string {
	return deploymentId + "_" + elementId
}

func messageName(deploymentId string, e *bpmn.Element) string {
	if e.Message == nil || e.Message.DeviceEvent {
		return EventMessageName(deploymentId, e.Id)
	}
	return e.Message.Name
}

// Run executes due timers and jobs until ctx is done; notifications go out in a loop of their
// own (SNRGY-5064).
func (this *Engine) Run(ctx context.Context) {
	go this.runNotifications(ctx)
	ticker := time.NewTicker(this.config.PollInterval)
	defer ticker.Stop()
	for {
		if this.store.Full() {
			// a full storage pauses the execution; trimming the history may free space (LONG-07)
			this.logger.Error("storage full, execution paused")
			if err := this.housekeeping(ctx, this.now()); err != nil && ctx.Err() == nil {
				this.logger.Warn("housekeeping failed", "error", err)
			}
		} else if err := this.ProcessDue(ctx); err != nil && ctx.Err() == nil {
			this.logger.Warn("processing due timers and jobs failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-this.wake:
		}
	}
}

// runNotifications sends queued notifications until ctx is done, also while a full storage
// pauses the execution
func (this *Engine) runNotifications(ctx context.Context) {
	ticker := time.NewTicker(this.config.PollInterval)
	defer ticker.Stop()
	for {
		if err := this.ProcessNotifications(ctx); err != nil && ctx.Err() == nil {
			this.logger.Warn("sending notifications failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// DebugState builds the live state of an instance for the debugger (DBG-02).
func (this *Engine) DebugState(tx *store.Tx, inst store.Instance) (model.DebugState, error) {
	proc, err := this.process(tx, inst.DeploymentId, inst.DeploymentVersion)
	if err != nil {
		return model.DebugState{}, err
	}
	return debug.Live(tx, inst, proc)
}

// ActivityValueLimit is the size above which values are cut in the activity log and in
// transfers of the debugger (DBG-04).
func (this *Engine) ActivityValueLimit() int {
	return this.config.MaxActivityValueBytes
}

// Process returns the parsed BPMN of a deployment version from the cache.
func (this *Engine) Process(tx *store.Tx, deploymentId string, version int) (*bpmn.Process, error) {
	return this.process(tx, deploymentId, version)
}

// VersionInUse is a version of a deployment that is current or still has instances.
type VersionInUse struct {
	Version   int
	CreatedAt time.Time
	Instances int
	Process   *bpmn.Process
}

// VersionsInUse lists the versions of a deployment that are current or still have instances,
// as smart-service-repository counted its releases (SMS-15); a version that no longer parses
// is left out.
func (this *Engine) VersionsInUse(tx *store.Tx, d model.Deployment) ([]VersionInUse, error) {
	counts, err := tx.InstancesPerVersion(d.Id)
	if err != nil {
		return nil, err
	}
	var result []VersionInUse
	for version := 1; version <= d.Version; version++ {
		if version != d.Version && counts[version] == 0 {
			continue
		}
		created, err := tx.DeploymentVersionCreated(d.Id, version)
		if errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		process, err := this.process(tx, d.Id, version)
		if err != nil {
			continue
		}
		result = append(result, VersionInUse{Version: version, CreatedAt: created, Instances: counts[version], Process: process})
	}
	return result, nil
}
