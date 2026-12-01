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
	"maps"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/timer"
	"github.com/SENERGY-Platform/automation-engine/pkg/tracing"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
)

// ProcessDue fires due timers and start timers and executes due jobs. Every timer and job is
// handled in its own transaction that locks the instance (or the deployment for start timers)
// and checks that the timer or job still exists; a second replica finds nothing to do, so
// each fires exactly once (RUN-06, OPS-01). Notifications are not sent here but by
// ProcessNotifications, so that a notifier without answer does not hold up timers and jobs
// (SNRGY-5064).
func (this *Engine) ProcessDue(ctx context.Context) error {
	now := this.now()
	return errors.Join(
		this.fireStartTimers(ctx, now),
		this.fireSchedules(ctx, now),
		this.fireTimers(ctx, now),
		this.runJobs(ctx, now),
		this.processRestarts(ctx, now),
		this.housekeeping(ctx, now),
	)
}

func (this *Engine) fireTimers(ctx context.Context, now time.Time) error {
	var due []store.Subscription
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		due, err = tx.DueTimers(now, this.config.BatchSize)
		return err
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, candidate := range due {
		err = this.store.Tx(ctx, func(tx *store.Tx) error {
			inst, err := tx.GetInstance(candidate.InstanceId, true)
			if err != nil {
				return ignoreNotFound(err)
			}
			s, err := tx.GetSubscription(candidate.Id)
			if err != nil || s == nil || inst.State != model.StateRunning {
				return err
			}
			r, err := this.newRunner(tx, &inst)
			if err != nil {
				return err
			}
			if s.DueAt != nil {
				this.metrics.TimerDelay(now.Sub(*s.DueAt))
			}
			data := map[string]any{"due": s.DueAt, "definition": s.Definition}
			if err = r.trigger(*s, nil, nil, model.ActivityTimerFired, data); err != nil {
				if err = r.handle(err); err != nil {
					return err
				}
			}
			return r.finish()
		})
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (this *Engine) fireStartTimers(ctx context.Context, now time.Time) error {
	var due []store.StartEvent
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		due, err = tx.DueStartTimers(now, this.config.BatchSize)
		return err
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, candidate := range due {
		err = this.store.Tx(ctx, func(tx *store.Tx) error {
			deployment, err := tx.GetDeployment(candidate.DeploymentId, true)
			if err != nil {
				return ignoreNotFound(err)
			}
			current, err := tx.GetStartEvent(candidate.DeploymentId, candidate.ElementId)
			if err != nil {
				return ignoreNotFound(err)
			}
			if current.DueAt == nil || current.DueAt.After(now) {
				return nil
			}
			proc, err := this.process(tx, deployment.Id, current.Version)
			if err != nil {
				return err
			}
			start := proc.Element(current.ElementId)
			if start == nil || start.Timer == nil {
				return tx.SetStartEventDue(deployment.Id, current.ElementId, nil)
			}
			// missed cycles fire once, not once per missed cycle (LONG-12)
			next, err := this.startTimerDue(deployment, current.Version, start, now, current.DueAt)
			if err != nil || start.Timer.Kind != timer.KindCycle {
				next = nil
			}
			if err = tx.SetStartEventDue(deployment.Id, current.ElementId, next); err != nil {
				return err
			}
			_, _, err = this.startInstance(tx, StartRequest{DeploymentId: deployment.Id, DeploymentVersion: current.Version, Owner: deployment.Owner, StartElementId: current.ElementId}, model.CauseStart)
			var modelErr *model.Error
			if errors.As(err, &modelErr) && modelErr.Kind != model.KindInternal && modelErr.Kind != model.KindUnavailable {
				this.logger.Warn("timer start failed", "deployment_id", deployment.Id, "element_id", current.ElementId, "error", err)
				return tx.SetStartEventDue(deployment.Id, current.ElementId, next)
			}
			return err
		})
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func ignoreNotFound(err error) error {
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	return err
}

// claimed is a job claimed by this replica for one execution
type claimed struct {
	job  store.Job
	task Task
}

func (this *Engine) runJobs(ctx context.Context, now time.Time) error {
	var candidates []store.Job
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		candidates, err = tx.JobCandidates(now, this.config.BatchSize)
		return err
	})
	if err != nil {
		return err
	}
	// every replica reads the same candidates; in its own order each starts with other instances
	rand.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
	var errs []error
	var claims []claimed
	for _, candidate := range candidates {
		c, err := this.claim(ctx, candidate.Id, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if c != nil {
			claims = append(claims, *c)
		}
	}
	var wg sync.WaitGroup
	var mux sync.Mutex
	for _, c := range claims {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := this.execute(ctx, c); err != nil {
				mux.Lock()
				errs = append(errs, err)
				mux.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// claim locks a due job for one execution; an expired lock counts as failed attempt (TASK-07)
func (this *Engine) claim(ctx context.Context, jobId string, now time.Time) (result *claimed, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		job, err := tx.GetJob(jobId)
		if err != nil || job == nil {
			return err
		}
		// an instance another replica holds is skipped rather than waited for: that replica
		// may well be claiming this very job (SNRGY-5139)
		inst, err := tx.GetInstanceUnlessLocked(job.InstanceId)
		if err != nil {
			return ignoreNotFound(err)
		}
		// re-read under the instance lock
		job, err = tx.GetJob(jobId)
		if err != nil || job == nil || inst.State != model.StateRunning {
			return err
		}
		again := false
		switch {
		case job.State == store.JobPending && !job.DueAt.After(now):
		case job.State != store.JobPending && !job.LockUntil.After(now):
			result, err := this.timeoutResult(ctx, tx, inst, *job)
			var failed *Failed
			if errors.As(err, &failed) {
				return this.failAfterTimeout(tx, &inst, job, failed.Err.Error(), IsPermanent(failed.Err), variablesOf(failed.Err))
			}
			if err != nil {
				return err
			}
			if result != nil && result.Async {
				// still in progress, without a failed attempt and without backoff: the task waits
				// until WaitUntil or is executed again at once in the same attempt
				if result.WaitUntil.After(now) {
					job.LockUntil = result.WaitUntil
					return tx.SaveJob(*job)
				}
				again = true
				break
			}
			if result != nil {
				r, err := this.newRunner(tx, &inst)
				if err != nil {
					return err
				}
				if result.Effects != nil {
					if err = r.applyEffects(*job, *result.Effects); err != nil {
						return err
					}
				}
				if err = r.completeTask(*job, announced(*job, result.Output)); err != nil {
					if err = r.handle(err); err != nil {
						return err
					}
				}
				return r.finish()
			}
			return this.failAfterTimeout(tx, &inst, job, fmt.Sprintf("task timed out after %v", job.Timeout), false, nil)
		default:
			return nil
		}
		version, err := this.version(tx, inst.DeploymentId, inst.DeploymentVersion)
		if err != nil {
			return err
		}
		job.State = store.JobRunning
		if !again {
			job.Attempt++
		}
		// an execution announces its output anew
		job.Output, job.WaitingSince = nil, time.Time{}
		job.LockOwner = this.config.ReplicaId + "/" + uuid.NewString()
		job.LockUntil = now.Add(job.Timeout)
		if err = tx.SaveJob(*job); err != nil {
			return err
		}
		result = &claimed{job: *job, task: taskOf(*job, inst, version)}
		return nil
	})
	return result, err
}

// failAfterTimeout fails the attempt of a job whose lock expired; it is retried after the backoff
// or becomes an incident, possibly at an error boundary event
func (this *Engine) failAfterTimeout(tx *store.Tx, inst *store.Instance, job *store.Job, message string, permanent bool, variables map[string]any) error {
	r, err := this.newRunner(tx, inst)
	if err != nil {
		return err
	}
	if _, err = r.failJob(job, message, permanent, variables); err != nil {
		// an incident at the error boundary event the failure led to
		if err = r.handle(err); err != nil {
			return err
		}
	}
	return r.finish()
}

// announced is the output that completes a job: the output its asynchronous execution announced,
// overlaid by that of the answer
func announced(job store.Job, output map[string]any) map[string]any {
	if len(job.Output) == 0 {
		return output
	}
	result := maps.Clone(job.Output)
	maps.Copy(result, output)
	return result
}

func rootOf(inst store.Instance) string {
	if inst.ParentId != "" {
		return inst.ParentId
	}
	return inst.Id
}

func taskOf(job store.Job, inst store.Instance, version *cachedVersion) Task {
	attributes := map[string]string{}
	if element := version.process.Element(job.ElementId); element != nil {
		attributes = element.Attributes
	}
	var selection *model.Selection
	if s, ok := version.selections[job.ElementId]; ok {
		selection = &s
	}
	return Task{
		JobId: job.Id, InstanceId: inst.Id, Run: inst.Run, Namespace: inst.Namespace, DeploymentId: inst.DeploymentId,
		ElementId: job.ElementId, TaskType: job.TaskType, Owner: inst.Owner, Input: job.Input, Attributes: attributes,
		Attempt: job.Attempt, Retries: job.Retries, Timeout: job.Timeout, Selection: selection, RootInstanceId: rootOf(inst),
		Output: job.Output, WaitingSince: job.WaitingSince,
	}
}

// timeoutResult asks the task type what a timeout of an asynchronous task means; nil counts
// it as failed attempt. Async is only kept for a task that waits for its answer: an execution
// that ran past its timeout counts as failed attempt.
// failureVariables asks the task type of a failed job what failed, for the error boundary event
func (this *Engine) failureVariables(tx *store.Tx, job store.Job) (map[string]any, error) {
	taskType, ok := this.taskType(job.TaskType)
	if !ok {
		return nil, nil
	}
	named, ok := taskType.(FailureVariables)
	if !ok {
		return nil, nil
	}
	return named.FailureVariables(tx, job)
}

func (this *Engine) timeoutResult(ctx context.Context, tx *store.Tx, inst store.Instance, job store.Job) (*TaskResult, error) {
	taskType, ok := this.taskType(job.TaskType)
	if !ok {
		return nil, nil
	}
	handler, ok := taskType.(TimeoutHandler)
	if !ok {
		return nil, nil
	}
	version, err := this.version(tx, inst.DeploymentId, inst.DeploymentVersion)
	if err != nil {
		return nil, err
	}
	result, err := handler.OnTimeout(ctx, tx, taskOf(job, inst, version))
	if err != nil || result == nil || (result.Async && job.State != store.JobWaiting) {
		return nil, err
	}
	return result, nil
}

func (this *Engine) execute(ctx context.Context, c claimed) (err error) {
	// the span covers the task and the commit of its result; finishJob and the store run on
	// spanCtx, so that they carry the trace but not the timeout of the task
	spanCtx, span := tracing.Start(ctx, "task "+c.job.TaskType, tracing.Instance{
		Namespace: c.task.Namespace, DeploymentId: c.task.DeploymentId, InstanceId: c.task.InstanceId, Owner: c.task.Owner,
	}, attribute.String("element_id", c.job.ElementId), attribute.Int("attempt", c.job.Attempt))
	var taskErr error
	defer func() { tracing.End(span, errors.Join(taskErr, err)) }()
	taskType, ok := this.taskType(c.job.TaskType)
	if !ok {
		taskErr = fmt.Errorf("task type %q is not available", c.job.TaskType)
		_, err = this.finishJob(spanCtx, c.job.Id, c.job.LockOwner, TaskResult{}, taskErr, false)
		return err
	}
	taskCtx, cancel := context.WithTimeout(spanCtx, c.job.Timeout)
	defer cancel()
	started := time.Now()
	result, taskErr := safeExecute(taskCtx, taskType, c.task)
	outcome := "completed"
	switch {
	case taskErr != nil:
		outcome = "failed"
	case result.Async:
		outcome = "async"
	}
	this.metrics.Task(c.job.TaskType, outcome, c.task.Namespace, c.task.Owner, time.Since(started))
	if ctx.Err() != nil {
		// the engine shuts down; the lock expires and the job is retried
		return nil
	}
	if taskErr == nil && result.Async {
		return this.wait(spanCtx, taskType, c, result)
	}
	applied, err := this.finishJob(spanCtx, c.job.Id, c.job.LockOwner, result, taskErr, false)
	if !applied && taskErr == nil && result.Effects != nil {
		if undoer, ok := taskType.(Undoer); ok {
			reason := err
			if reason == nil {
				reason = errors.New("the task result was not applied, the instance no longer waits for it")
			}
			undoer.Undo(context.WithoutCancel(spanCtx), c.task, result.Effects, reason)
		}
	}
	return err
}

// wait lets a job whose execution announced an asynchronous answer wait for it. The effects of
// the execution are applied now and its output is kept for the answer, see TaskResult; effects
// the engine could not apply are undone as for a completion.
func (this *Engine) wait(ctx context.Context, taskType TaskType, c claimed, result TaskResult) error {
	applied := false
	err := this.store.Tx(ctx, func(tx *store.Tx) error {
		applied = false
		job, err := tx.GetJob(c.job.Id)
		if err != nil || job == nil || job.LockOwner != c.job.LockOwner || job.State != store.JobRunning {
			return err
		}
		var r *runner
		if result.Effects != nil {
			// locked like a completion, so that the effects apply to a running instance only
			inst, err := tx.GetInstance(job.InstanceId, true)
			if err != nil {
				return ignoreNotFound(err)
			}
			job, err = tx.GetJob(c.job.Id)
			if err != nil || job == nil || job.LockOwner != c.job.LockOwner || job.State != store.JobRunning || inst.State != model.StateRunning {
				return err
			}
			if r, err = this.newRunner(tx, &inst); err != nil {
				return err
			}
			if err = r.applyEffects(*job, *result.Effects); err != nil {
				return err
			}
		}
		job.State, job.Output, job.WaitingSince = store.JobWaiting, result.Output, this.now()
		if !result.WaitUntil.IsZero() && result.WaitUntil.Before(job.LockUntil) {
			job.LockUntil = result.WaitUntil
		}
		if err = tx.SaveJob(*job); err != nil {
			return err
		}
		applied = true
		if r != nil {
			return r.finish()
		}
		return nil
	})
	if (!applied || err != nil) && result.Effects != nil {
		if undoer, ok := taskType.(Undoer); ok {
			reason := err
			if reason == nil {
				reason = errors.New("the task result was not applied, the instance no longer waits for it")
			}
			undoer.Undo(context.WithoutCancel(ctx), c.task, result.Effects, reason)
		}
	}
	return err
}

func safeExecute(ctx context.Context, taskType TaskType, task Task) (result TaskResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("task type panicked: %v", p)
		}
	}()
	return taskType.Execute(ctx, task)
}

// finishJob completes or fails a job. lockOwner identifies the execution; an answer for
// another execution or for a job that no longer exists is ignored, so every task is completed
// at most once (TASK-11). external answers (CompleteTask, FailTask) skip the owner check.
func (this *Engine) finishJob(ctx context.Context, jobId string, lockOwner string, result TaskResult, taskErr error, external bool) (applied bool, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		applied = false
		job, err := tx.GetJob(jobId)
		if err != nil || job == nil {
			return err
		}
		inst, err := tx.GetInstance(job.InstanceId, true)
		if err != nil {
			return ignoreNotFound(err)
		}
		job, err = tx.GetJob(jobId)
		if err != nil || job == nil || inst.State != model.StateRunning || job.State == store.JobPending {
			return err
		}
		if !external && job.LockOwner != lockOwner {
			return nil
		}
		r, err := this.newRunner(tx, &inst)
		if err != nil {
			return err
		}
		if taskErr != nil {
			_, err = r.failJob(job, taskErr.Error(), IsPermanent(taskErr), variablesOf(taskErr))
		} else {
			if result.Effects != nil {
				if err = r.applyEffects(*job, *result.Effects); err != nil {
					return err
				}
			}
			err = r.completeTask(*job, announced(*job, result.Output))
		}
		if err != nil {
			if err = r.handle(err); err != nil {
				return err
			}
		}
		applied = true
		return r.finish()
	})
	return applied && err == nil, err
}

// CompleteTask delivers the answer of an asynchronous task; false if the task is no longer
// waiting, e.g. because the answer is a duplicate or late.
func (this *Engine) CompleteTask(ctx context.Context, jobId string, output map[string]any) (bool, error) {
	return this.answer(ctx, jobId, output, nil)
}

// FailTask reports the failure of an asynchronous task; it is retried or becomes an incident.
func (this *Engine) FailTask(ctx context.Context, jobId string, message string) (bool, error) {
	return this.answer(ctx, jobId, nil, errors.New(message))
}

// FailTaskError reports the failure of an asynchronous task like FailTask; a PermanentError
// skips the remaining retries, and variables attached with WithVariables reach the error
// boundary event that catches the failure (BPMN-19).
func (this *Engine) FailTaskError(ctx context.Context, jobId string, taskErr error) (bool, error) {
	return this.answer(ctx, jobId, nil, taskErr)
}

func (this *Engine) answer(ctx context.Context, jobId string, output map[string]any, taskErr error) (bool, error) {
	var exists bool
	err := this.store.Tx(ctx, func(tx *store.Tx) error {
		job, err := tx.GetJob(jobId)
		exists = job != nil && job.State != store.JobPending
		return err
	})
	if err != nil || !exists {
		return false, err
	}
	_, err = this.finishJob(ctx, jobId, "", TaskResult{Output: output}, taskErr, true)
	return true, err
}

// The job is retried after a backoff while retries are left. Then the token continues at the
// error boundary event of the task, or the failure becomes an incident (BPMN-19, INC-01).
// failJob counts a failed attempt; a permanent error skips the remaining retries. variables are
// those the failure names, for the boundary event.
func (this *runner) failJob(job *store.Job, message string, permanent bool, variables map[string]any) (retry bool, err error) {
	element := this.proc.Element(job.ElementId)
	if element == nil {
		element = &bpmn.Element{Id: job.ElementId}
	}
	last := job.Attempt > job.Retries || permanent
	boundary := element.ErrorBoundary()
	t := this.tokens[job.TokenId]
	if err = this.tx.RecordElementError(this.inst.Id, this.inst.Run, job.ElementId, message, this.now); err != nil {
		return false, err
	}
	data := map[string]any{"job_id": job.Id, "attempt": job.Attempt, "error": message}
	caught := last && boundary != nil && t != nil
	if caught {
		data["caught_by"] = boundary.Id
	}
	if err = this.log(model.ActivityTaskFailed, element, data); err != nil {
		return false, err
	}
	if caught {
		if variables == nil {
			if variables, err = this.e.failureVariables(this.tx, *job); err != nil {
				return false, err
			}
		}
		if err = this.tx.DeleteJob(job.Id); err != nil {
			return false, err
		}
		return false, this.continueAtBoundary(element, boundary, t, message, variables)
	}
	if last {
		return false, this.incident(job.ElementId, message)
	}
	job.State = store.JobPending
	job.DueAt = this.now.Add(this.e.config.TaskRetryBackoff * time.Duration(max(job.Attempt, 1)))
	job.LockOwner = ""
	job.LockUntil = time.Time{}
	job.LastError = message
	this.scheduled = true
	return true, this.tx.SaveJob(*job)
}

// housekeeping removes old message receipts and returns free pages to the file system in
// small steps, without a batch window (LONG-05, LONG-06)
func (this *Engine) housekeeping(ctx context.Context, now time.Time) error {
	this.housekeepingMux.Lock()
	if now.Sub(this.lastHousekeeping) < this.config.HousekeepingInterval {
		this.housekeepingMux.Unlock()
		return nil
	}
	this.lastHousekeeping = now
	this.housekeepingMux.Unlock()
	err := this.store.Tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.TrimChanges(now.Add(-this.config.ChangeRetention), 10000); err != nil {
			return err
		}
		if _, err := tx.PurgeReceipts(now.Add(-this.config.ReceiptRetention)); err != nil {
			return err
		}
		// what older deployment versions no longer need, once their instances ended or the
		// retention removed them (DEP-04)
		return this.RemoveUnusedVersions(tx, "")
	})
	return errors.Join(err, this.enforceRetention(ctx, now), this.enforceBudget(ctx, now), this.trimModelVersions(ctx), this.fillMissingSvgs(ctx), this.store.Vacuum(ctx, 256))
}

// BudgetWarning is the title of the warning about a nearly full storage budget.
const BudgetWarning = "Storage nearly full"

// enforceBudget trims the history beyond the retention, oldest first, when the database uses
// 80 % of the storage budget, until it uses 70 %; it warns at most once a day. On a gateway the
// budget takes precedence over the retention, and runtime state over history (LONG-07).
func (this *Engine) enforceBudget(ctx context.Context, now time.Time) error {
	budget := this.config.StorageBudget
	if budget <= 0 {
		return nil
	}
	used, err := this.usedBytes(ctx)
	if err != nil || used < budget*8/10 {
		return err
	}
	if now.Sub(this.lastBudgetWarning) >= 24*time.Hour {
		this.lastBudgetWarning = now
		message := fmt.Sprintf("The process engine uses %d of %d MiB; the oldest history of processes is removed beyond its retention.", used>>20, budget>>20)
		// on a gateway the cloud addresses the warning to the owner of the network
		if err = this.QueueNotification(ctx, "", "", BudgetWarning, message); err != nil {
			this.logger.Warn("unable to queue the storage warning", "error", err)
		}
	}
	for round := 0; round < 100 && used > budget*7/10; round++ {
		var removed int64
		err = this.store.Tx(ctx, func(tx *store.Tx) (err error) {
			removed, err = tx.TrimOldestHistory(this.config.BatchSize * 10)
			return err
		})
		if err != nil || removed == 0 {
			if removed == 0 && err == nil {
				this.logger.Warn("storage budget exceeded by runtime state, no history left to remove", "used", used, "budget", budget)
			}
			return err
		}
		if used, err = this.usedBytes(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (this *Engine) usedBytes(ctx context.Context) (used int64, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		used, err = tx.UsedBytes()
		return err
	})
	return used, err
}
