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
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/google/uuid"
)

const NotificationTopic = "incident"

// handleIncident applies the incident handling of the deployment version (INC-02): it queues
// a notification and schedules a restart after a backoff that grows with consecutive incidents.
// Whether the restart happens is decided when it is due, see processRestarts.
func (this *runner) handleIncident(message string) error {
	handling, err := this.tx.GetIncidentHandling(this.inst.DeploymentId, this.inst.DeploymentVersion)
	if err != nil {
		return err
	}
	if handling.Restart && !this.noRestart {
		n, err := this.tx.ConsecutiveIncidentRuns(this.inst.Id)
		if err != nil {
			return err
		}
		due := this.now.Add(this.e.restartBackoff(this.inst.Namespace, n))
		this.inst.RestartAt = &due
		this.scheduled = true
		if err = this.log(model.ActivityRestartScheduled, nil, map[string]any{"due": due}); err != nil {
			return err
		}
	}
	if handling.Notify && this.inst.Owner != "" {
		text := message
		if handling.Restart && !this.noRestart {
			text += "\n\nprocess will be restarted"
		}
		return this.e.queueNotification(this.tx, this.inst.Owner, this.inst.Namespace, "Process-Incident in "+this.inst.DeploymentName, text)
	}
	return nil
}

func (this *Engine) restartBackoff(namespace string, consecutive int) time.Duration {
	ns, _ := this.namespaces.Get(namespace)
	_, initial, maximum := ns.WithDefaults().RestartPolicy.Durations()
	backoff := initial
	for i := 1; i < consecutive && backoff < maximum; i++ {
		backoff *= 2
	}
	return min(backoff, maximum)
}

// QueueNotification queues a notification to a user, sent after commit with retries; namespace
// is the one of the resource it is about, empty for none.
func (this *Engine) QueueNotification(ctx context.Context, userId string, namespace string, title string, message string) error {
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		return this.queueNotification(tx, userId, namespace, title, message)
	})
}

func (this *Engine) queueNotification(tx *store.Tx, userId string, namespace string, title string, message string) error {
	return tx.InsertNotification(store.Notification{Id: uuid.NewString(), UserId: userId, Title: title, Message: message, Topic: NotificationTopic, Namespace: namespace, DuplicateWindow: store.DefaultDuplicateWindow, CreatedAt: this.now()})
}

// processRestarts restarts instances whose restart after an incident is due. It counts
// automatic restarts per deployment and marks the deployment faulty above the restart policy;
// a faulty deployment gets no automatic restarts until it is reset (INC-04). The deployment is
// locked before the instance, in the order deployment updates use.
func (this *Engine) processRestarts(ctx context.Context, now time.Time) error {
	var due []string
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		due, err = tx.DueRestarts(now, this.config.BatchSize)
		return err
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range due {
		errs = append(errs, this.store.Tx(ctx, func(tx *store.Tx) error {
			peek, err := tx.GetInstance(id, false)
			if err != nil {
				return ignoreNotFound(err)
			}
			deployment, err := tx.GetDeployment(peek.DeploymentId, true)
			if err != nil {
				return ignoreNotFound(err)
			}
			inst, err := tx.GetInstance(id, true)
			if err != nil {
				return ignoreNotFound(err)
			}
			if inst.RestartAt == nil || inst.RestartAt.After(now) || inst.State == model.StateRunning {
				return nil
			}
			inst.RestartAt = nil
			if err = tx.UpdateInstance(inst); err != nil {
				return err
			}
			allowed, err := this.countRestart(tx, deployment, now)
			if err != nil {
				return err
			}
			this.metrics.Restart(inst.Namespace, inst.DeploymentId, allowed)
			if !allowed {
				return nil
			}
			_, err = this.restartInstance(tx, id, 0, model.CauseIncident)
			if restartRefused(err) {
				// the restart itself is not possible, e.g. the current version has neither the start
				// event of the failed run nor one without definition (see restartStart); the instance
				// stays ended with its incident and the owner is told
				this.logger.Warn("restart after incident not possible", "instance_id", inst.Id, "deployment_id", inst.DeploymentId, "error", err)
				return this.queueNotification(tx, inst.Owner, inst.Namespace, "ERROR: unable to restart process after incident in: "+inst.DeploymentName, fmt.Sprintf("Restart-Error: %v\n\nIncident: %v", err, inst.EndReason))
			}
			return err
		}))
	}
	return errors.Join(errs...)
}

// countRestart counts an automatic restart in the window of the deployment and reports whether
// it may happen
func (this *Engine) countRestart(tx *store.Tx, deployment model.Deployment, now time.Time) (bool, error) {
	stats, err := tx.GetRestartStats(deployment.Id)
	if err != nil {
		return false, err
	}
	if stats.FaultySince != nil {
		return false, nil
	}
	ns, _ := this.namespaces.Get(deployment.Namespace)
	policy := ns.WithDefaults().RestartPolicy
	window, _, _ := policy.Durations()
	if now.Sub(stats.WindowStart) > window {
		stats.WindowStart = now
		stats.Count = 0
	}
	stats.Count++
	if stats.Count > policy.MaxRestarts {
		stats.FaultySince = &now
		if err = tx.SetRestartStats(deployment.Id, stats); err != nil {
			return false, err
		}
		this.logger.Warn("deployment marked faulty after restart loop", "deployment_id", deployment.Id, "restarts", policy.MaxRestarts, "window", policy.Window)
		return false, this.queueNotification(tx, deployment.Owner, deployment.Namespace, "Deployment stopped restarting: "+deployment.Name,
			fmt.Sprintf("Instances of this deployment were restarted %v times within %v after incidents. Automatic restarts are paused until the deployment is updated or reset.", policy.MaxRestarts, policy.Window))
	}
	return true, tx.SetRestartStats(deployment.Id, stats)
}

// ResetRestarts clears the faulty mark and the restart count of a deployment, and evaluates its
// event conditions again that the crash brake suspended (ApplyCrashDecisions). It does not lift a
// quarantine: an update calls it too, also a gateway applying again the very version that ended
// the process. The explicit reset lifts it (LiftQuarantine).
func (this *Engine) ResetRestarts(tx *store.Tx, deploymentId string) error {
	if err := tx.SetRestartStats(deploymentId, store.RestartStats{}); err != nil {
		return err
	}
	return tx.ResumeEventDescriptions(deploymentId)
}

// notificationBatch is how many notifications one claim takes (SNRGY-5140)
const notificationBatch = 10

// notificationClaim is how long a replica holds the notifications it claimed: each of a batch may
// take the timeout of the notifier and that of the copy to developer-notifications (10 s each),
// with a minute to spare, so that no other replica sends one again while this one still works on
// the batch; a replica that ends while sending leaves them due again after this time
const notificationClaim = notificationBatch*20*time.Second + time.Minute

// notificationMaxAge is how long a notification is retried; a failed attempt after it discards
// the notification with an error log
const notificationMaxAge = 24 * time.Hour

// ProcessNotifications sends queued notifications; failures are retried with backoff, each with a
// warning from the loop, and dropped after a day with an error log, so that a notifier outage does not fill the database. Without answer from
// the notifier, the notifications due after the failed one wait as long as it does, instead of
// each running into the same timeout (SNRGY-5064).
func (this *Engine) ProcessNotifications(ctx context.Context) error {
	var errs []error
	// at most BatchSize per call, as before the batches were claimed
	for handled := 0; handled < this.config.BatchSize && ctx.Err() == nil; {
		now := this.now()
		claimed := now.Add(notificationClaim)
		var due []store.Notification
		err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
			due, err = tx.ClaimNotifications(now, claimed, notificationBatch)
			return err
		})
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if len(due) == 0 {
			break
		}
		handled += len(due)
		var postponed bool
		if errs, postponed = this.sendClaimed(ctx, now, claimed, due, errs); postponed {
			break
		}
	}
	return errors.Join(errs...)
}

// sendClaimed sends the notifications of a batch this replica claimed until claimed; postponed
// reports that the notifier did not answer and the rest of the batch waits
func (this *Engine) sendClaimed(ctx context.Context, now time.Time, claimed time.Time, due []store.Notification, errs []error) (_ []error, postponed bool) {
	for i, n := range due {
		var sendErr error
		if this.notifier != nil {
			sendErr = this.notifier.Notify(ctx, n)
		}
		var unreachable *NotifierUnreachableError
		postpone := errors.As(sendErr, &unreachable)
		discard := sendErr != nil && now.Sub(n.CreatedAt) > notificationMaxAge
		errs = append(errs, this.store.Tx(ctx, func(tx *store.Tx) error {
			if sendErr == nil || discard {
				return tx.DeleteNotification(n.Id)
			}
			retryAt := now.Add(time.Duration(min(1<<min(n.Attempts, 10), 3600)) * time.Second)
			if err := tx.RetryNotification(n.Id, retryAt, sendErr.Error()); err != nil || !postpone {
				return err
			}
			// not attempted, so without counting an attempt
			for _, rest := range due[i+1:] {
				if err := tx.PostponeNotification(rest.Id, retryAt, claimed); err != nil {
					return err
				}
			}
			return nil
		}))
		if discard {
			// the owner never learns of it; someone has to look at the notifier or the way to it
			this.logger.Error("notification discarded without delivery", "notification_id", n.Id, "user_id", n.UserId,
				"namespace", n.Namespace, "topic", n.Topic, "title", n.Title, "attempts", n.Attempts+1,
				"created_at", n.CreatedAt, "error", sendErr)
		} else if sendErr != nil {
			// logged as a warning by the loop, one per failed attempt
			errs = append(errs, fmt.Errorf("notification %v (attempt %v, discarded after %v): %w", n.Id, n.Attempts+1, n.CreatedAt.Add(notificationMaxAge).Format(time.RFC3339), sendErr))
		}
		if postpone {
			return errs, true
		}
	}
	return errs, false
}
