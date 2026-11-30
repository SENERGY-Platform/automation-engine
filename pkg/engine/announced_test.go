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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
)

// announcing waits with an output and effects of its execution, and answers its timeouts from a
// list; it records what the timeouts saw
type announcing struct {
	now      func() time.Time
	mux      sync.Mutex
	timeouts []func() (*TaskResult, error)
	seen     []Task
}

func (this *announcing) Execute(_ context.Context, _ Task) (TaskResult, error) {
	return TaskResult{Async: true, WaitUntil: this.now().Add(time.Second), Output: map[string]any{"result": []any{"announced"}},
		Effects: &Effects{Variables: map[string]any{"marker": "set"}}}, nil
}

func (this *announcing) OnTimeout(_ context.Context, _ *store.Tx, task Task) (*TaskResult, error) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.seen = append(this.seen, task)
	next := this.timeouts[0]
	this.timeouts = this.timeouts[1:]
	return next()
}

// SNRGY-5158: an asynchronous execution can announce its output and effects. The effects apply
// when the task starts waiting, the output completes it with an answer that brings none.
func TestAnAsynchronousTaskCompletesWithTheOutputItAnnounced(t *testing.T) {
	run(t, func(t *testing.T, h *harness) {
		task := &announcing{now: h.now}
		task.timeouts = []func() (*TaskResult, error){
			func() (*TaskResult, error) { return &TaskResult{Async: true, WaitUntil: h.now().Add(time.Second)}, nil },
			func() (*TaskResult, error) { return &TaskResult{}, nil },
		}
		h.e.RegisterTaskType("echo", task)
		started := h.now()
		inst := h.start(h.deploy(serviceProcess(`senergy:timeout="PT30S" senergy:retries="0"`)), map[string]any{"x": 1})
		h.process()
		h.expectState(inst.Id, model.StateRunning)
		h.expectVars(inst.Id, map[string]any{"marker": "set"})
		h.advance(time.Second)
		h.expectState(inst.Id, model.StateRunning)
		h.advance(time.Second)
		h.expectState(inst.Id, model.StateCompleted)
		h.expectVars(inst.Id, map[string]any{"out": "announced", "marker": "set"})
		task.mux.Lock()
		defer task.mux.Unlock()
		for _, seen := range task.seen {
			if seen.WaitingSince.Before(started) || seen.WaitingSince.After(started.Add(time.Second)) || seen.Output["result"] == nil {
				t.Errorf("a timeout sees since when the task waits and what it announced: %v %v", seen.WaitingSince, seen.Output)
			}
		}
	})
}

// A timeout handler can fail the attempt with its own error; a permanent one skips the retries.
func TestATimeoutHandlerFailsTheTaskWithItsError(t *testing.T) {
	run(t, func(t *testing.T, h *harness) {
		task := &announcing{now: h.now}
		task.timeouts = []func() (*TaskResult, error){
			func() (*TaskResult, error) {
				return nil, &Failed{Err: &PermanentError{Message: "refused by the gateway"}}
			},
		}
		h.e.RegisterTaskType("echo", task)
		inst := h.start(h.deploy(serviceProcess(`senergy:timeout="PT30S" senergy:retries="3"`)), map[string]any{"x": 1})
		h.process()
		h.advance(time.Second)
		h.expectState(inst.Id, model.StateIncident)
		incidents := h.incidents(inst.Id)
		if len(incidents) != 1 || !strings.Contains(incidents[0].Message, "refused by the gateway") {
			t.Fatalf("the incident carries the error of the handler: %+v", incidents)
		}
	})
}
