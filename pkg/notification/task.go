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

package notification

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/engine"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/timer"
)

const TaskType = "notification"

// Topic of process notifications in the notifier, as before.
const Topic = "processes"

// Task is the task type "notification" (BPMN-09): it sends a notification to the owner of the
// instance, which process-deployment did by filling an http-connector. The notification goes into
// the queue of the engine that also carries the incident notifications, so that a notifier out of
// reach, e.g. the cloud behind the cloud-proxy of an offline gateway, delays it instead of ending
// the process with an incident (FOG-05). The queue retries for a day.
//
// With the input deliver_within the task does not queue: it sends to the notifier at once and
// fails with a permanent error unless the notifier confirms within that time, so that an error
// boundary event of the task can take another way, e.g. a local alarm on a gateway whose cloud
// is out of reach. A notification that failed this way is not queued afterwards.
type Task struct {
	store  *store.Store
	sender Sender
}

// Sender is the notifier as the task needs it for the synchronous delivery.
type Sender interface {
	// Send delivers to the notifier and returns once it answered or ctx ended.
	Send(ctx context.Context, n store.Notification) error
	// Configured tells whether there is a notifier to send to; Send does nothing otherwise.
	Configured() bool
}

func NewTask(s *store.Store, sender Sender) *Task {
	return &Task{store: s, sender: sender}
}

// DeliverWithinInput names the optional input with the ISO 8601 duration within which the notifier
// has to confirm the notification, up to MaxDeliverWithin. Without it the notification is queued.
const DeliverWithinInput = "deliver_within"

// MaxDeliverWithin is the longest time deliver_within may name; a task waiting longer holds a
// worker of the engine and is better queued.
const MaxDeliverWithin = time.Minute

// deliverWithin reads the input as ISO 8601 duration of clock units; empty is none (queue)
func deliverWithin(input map[string]any) (time.Duration, error) {
	var raw string
	switch v := input[DeliverWithinInput].(type) {
	case nil:
		return 0, nil
	case string:
		raw = strings.TrimSpace(v)
	default:
		return 0, fmt.Errorf("%v needs an ISO 8601 duration like PT1S: %v", DeliverWithinInput, v)
	}
	if raw == "" {
		return 0, nil
	}
	d, err := timer.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%v: %w", DeliverWithinInput, err)
	}
	if d.Years != 0 || d.Months != 0 || d.Weeks != 0 || d.Days != 0 || d.Clock <= 0 || d.Clock > MaxDeliverWithin {
		return 0, fmt.Errorf("%v needs a duration above 0 and up to %v: %q", DeliverWithinInput, MaxDeliverWithin, raw)
	}
	return d.Clock, nil
}

func text(input map[string]any, name string) string {
	switch v := input[name].(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// DuplicateWindowInput names the optional input with the seconds within which the notifier drops
// a notification the owner already has with the same title and message (SNRGY-3911). Without it
// every notification is delivered, as with process-deployment.
const DuplicateWindowInput = "ignore_duplicates_within_seconds"

// duplicateWindow reads the input as whole seconds; empty is none
func duplicateWindow(input map[string]any) (int64, error) {
	var seconds float64
	switch v := input[DuplicateWindowInput].(type) {
	case nil:
		return 0, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return 0, nil
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, fmt.Errorf("%v is not a number: %q", DuplicateWindowInput, v)
		}
		seconds = parsed
	case float64:
		seconds = v
	case int:
		seconds = float64(v)
	case int64:
		seconds = float64(v)
	default:
		return 0, fmt.Errorf("%v is not a number: %v", DuplicateWindowInput, v)
	}
	if seconds < 0 || seconds != math.Trunc(seconds) || seconds > math.MaxInt32 {
		return 0, fmt.Errorf("%v needs whole seconds from 0: %v", DuplicateWindowInput, seconds)
	}
	return int64(seconds), nil
}

// TagInput names the optional input with a key that identifies the notification of the owner: the
// notifier replaces the notification it has with that tag instead of adding another one, so that a
// process keeps one notification up to date, e.g. the remaining time of a dryer.
const TagInput = "tag"

// SilentInput names the optional input that delivers the notification without sound or vibration.
const SilentInput = "silent"

// silent reads the input as boolean, from a script as bool or from the model as text; empty is false
func silent(input map[string]any) (bool, error) {
	switch v := input[SilentInput].(type) {
	case nil:
		return false, nil
	case bool:
		return v, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "":
			return false, nil
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return false, fmt.Errorf("%v needs true or false: %q", SilentInput, v)
	default:
		return false, fmt.Errorf("%v needs true or false: %v", SilentInput, v)
	}
}

// Execute queues title and message, or with deliver_within sends them and waits for the notifier.
// The id of a queued notification follows from the job, so that executing the job again, after a
// completion that did not reach the database, queues nothing a second time. A sent notification
// has no such id: executing the job again sends it again (at least once), and a notification that
// failed by timeout may have reached the notifier all the same.
func (this *Task) Execute(ctx context.Context, task engine.Task) (engine.TaskResult, error) {
	n := store.Notification{Id: "task-" + task.JobId, UserId: task.Owner, Title: text(task.Input, "title"), Message: text(task.Input, "message"), Topic: Topic, Namespace: task.Namespace, CreatedAt: time.Now()}
	if n.Title == "" && n.Message == "" {
		return engine.TaskResult{}, &engine.PermanentError{Message: "notification needs the input title or message"}
	}
	window, err := duplicateWindow(task.Input)
	if err != nil {
		return engine.TaskResult{}, &engine.PermanentError{Message: err.Error()}
	}
	n.DuplicateWindow = window
	if n.Silent, err = silent(task.Input); err != nil {
		return engine.TaskResult{}, &engine.PermanentError{Message: err.Error()}
	}
	n.Tag = text(task.Input, TagInput)
	within, err := deliverWithin(task.Input)
	if err != nil {
		return engine.TaskResult{}, &engine.PermanentError{Message: err.Error()}
	}
	if within > 0 {
		if err := this.deliver(ctx, n, within); err != nil {
			return engine.TaskResult{}, err
		}
		return engine.TaskResult{Output: map[string]any{}}, nil
	}
	if err := this.store.Tx(ctx, func(tx *store.Tx) error { return tx.InsertNotification(n) }); err != nil {
		return engine.TaskResult{}, err
	}
	return engine.TaskResult{Output: map[string]any{}}, nil
}

// deliver sends without the queue. Every failure is permanent: a retry would exceed the time
// the model allows, and the error boundary event of the task catches only the last attempt.
func (this *Task) deliver(ctx context.Context, n store.Notification, within time.Duration) error {
	if this.sender == nil || !this.sender.Configured() {
		return &engine.PermanentError{Message: "notification not delivered: no notifier configured"}
	}
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	if err := this.sender.Send(ctx, n); err != nil {
		return &engine.PermanentError{Message: fmt.Sprintf("notification not delivered within %v: %v", within, err)}
	}
	return nil
}
