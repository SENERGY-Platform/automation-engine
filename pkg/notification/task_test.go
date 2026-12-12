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

package notification_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/client"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/engine"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/mqtt"
	"github.com/SENERGY-Platform/automation-engine/pkg/notification"
	"github.com/SENERGY-Platform/automation-engine/pkg/server"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/store/storetest"
)

// a notifier behind the cloud-proxy of a gateway: while the cloud is away, the connection closes
// without an answer
type cloudNotifier struct {
	offline  atomic.Bool
	mu       sync.Mutex
	received []map[string]string
}

func (this *cloudNotifier) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if this.offline.Load() {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	}
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	body["query"] = r.URL.RawQuery
	this.mu.Lock()
	this.received = append(this.received, body)
	this.mu.Unlock()
}

func (this *cloudNotifier) messages() []map[string]string {
	this.mu.Lock()
	defer this.mu.Unlock()
	return append([]map[string]string{}, this.received...)
}

func TestAProcessNotificationOnAGatewayWithoutCloudDoesNotFailTheProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	notifier := &cloudNotifier{}
	notifier.offline.Store(true)
	notifierServer := httptest.NewServer(notifier)
	t.Cleanup(notifierServer.Close)
	var developerCopies atomic.Int32
	developers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { developerCopies.Add(1) }))
	t.Cleanup(developers.Close)

	config := configuration.Default()
	config.SqlitePath = storetest.MemoryDsn()
	config.Mode, config.MqttBroker = "fog", "memory"
	config.NotifierUrl, config.DeveloperNotificationsUrl = notifierServer.URL, developers.URL
	srv, err := server.New(ctx, config, slog.New(slog.NewTextHandler(io.Discard, nil)), server.Dependencies{Broker: mqtt.NewMemory()})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start(ctx)
	c := srv.Controller
	alice := client.TestToken("alice")

	xml := b.Process(
		b.Start("start"),
		b.Service("notify", "notification", b.InText("title", "hot"), b.InText("message", "it is hot")),
		b.End("end"), b.Flow("start", "notify"), b.Flow("notify", "end"),
	)
	d, err := c.CreateDeployment(ctx, alice, "processes", model.DeploymentInput{Xml: xml})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "processes", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for inst.State == model.StateRunning || inst.State == model.StatePending {
		if time.Now().After(deadline) {
			t.Fatalf("still %v", inst.State)
		}
		time.Sleep(50 * time.Millisecond)
		if inst, err = c.GetInstance(ctx, alice, "processes", inst.Id); err != nil {
			t.Fatal(err)
		}
	}
	if inst.State != model.StateCompleted {
		t.Fatalf("a notifier without answer does not stop the process (FOG-05): %v %q", inst.State, inst.EndReason)
	}

	notifier.offline.Store(false)
	deadline = time.Now().Add(15 * time.Second)
	for len(notifier.messages()) == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	// a second delivery would show up within the next pass
	time.Sleep(2 * time.Second)
	sent := notifier.messages()
	if len(sent) != 1 || sent[0]["userId"] != "alice" || sent[0]["title"] != "hot" || sent[0]["message"] != "it is hot" || sent[0]["topic"] != notification.Topic {
		t.Fatalf("the notification is delivered once when the cloud is back: %v", sent)
	}
	if n := developerCopies.Load(); n != 0 {
		t.Errorf("a notification of a process gets no copy to developer-notifications, as before: %v", n)
	}
	if sent[0]["query"] != "" {
		t.Errorf("without a window in the model the notifier delivers every notification, as before (SNRGY-3911): %q", sent[0]["query"])
	}
}

// SNRGY-3911: the window given in the model reaches the notifier
func TestAProcessNotificationCarriesTheDuplicateWindowOfTheModel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	notifier := &cloudNotifier{}
	notifierServer := httptest.NewServer(notifier)
	t.Cleanup(notifierServer.Close)
	config := configuration.Default()
	config.SqlitePath = storetest.MemoryDsn()
	config.Mode, config.MqttBroker = "fog", "memory"
	config.NotifierUrl = notifierServer.URL
	srv, err := server.New(ctx, config, slog.New(slog.NewTextHandler(io.Discard, nil)), server.Dependencies{Broker: mqtt.NewMemory()})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start(ctx)
	c := srv.Controller
	alice := client.TestToken("alice")

	xml := b.Process(
		b.Start("start"),
		b.Service("notify", "notification", b.InText("title", "hot"), b.InText(notification.DuplicateWindowInput, "600")),
		b.End("end"), b.Flow("start", "notify"), b.Flow("notify", "end"),
	)
	d, err := c.CreateDeployment(ctx, alice, "processes", model.DeploymentInput{Xml: xml})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.StartInstance(ctx, alice, "processes", model.StartInstanceInput{DeploymentId: d.Id}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for len(notifier.messages()) == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	sent := notifier.messages()
	if len(sent) != 1 || sent[0]["title"] != "hot" || sent[0]["query"] != "ignore_duplicates_within_seconds=600" {
		t.Fatalf("the notifier gets the window of the model: %v", sent)
	}
}

func TestANotificationTaskQueuesOncePerJob(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		ctx := context.Background()
		task := notification.NewTask(s, notification.New("", "", slog.New(slog.NewTextHandler(io.Discard, nil))))
		job := engine.Task{JobId: "job-1", Owner: "alice", Namespace: "processes", Input: map[string]any{"title": "hot", "message": 21}}
		for range 2 {
			// the second execution is the one after a completion that did not reach the database
			result, err := task.Execute(ctx, job)
			if err != nil || result.Output == nil || result.Async {
				t.Fatalf("the task completes once queued: %+v %v", result, err)
			}
		}
		var due []store.Notification
		if err := s.Tx(ctx, func(tx *store.Tx) (err error) {
			due, err = tx.DueNotifications(time.Now().Add(time.Hour), 10)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(due) != 1 || due[0].UserId != "alice" || due[0].Title != "hot" || due[0].Message != "21" || due[0].Topic != notification.Topic || due[0].Namespace != "processes" || due[0].DuplicateWindow != 0 {
			t.Fatalf("one queued notification per job: %+v", due)
		}

		_, err := task.Execute(ctx, engine.Task{JobId: "job-2", Owner: "alice", Input: map[string]any{}})
		var permanent *engine.PermanentError
		if !errors.As(err, &permanent) {
			t.Fatalf("a notification without title and message is a permanent error: %v", err)
		}
	})
}

// SNRGY-3911: the task takes the window within which the notifier drops a repeated notification
// in whole seconds, as text from the model or as number from a script
func TestANotificationTaskTakesTheDuplicateWindow(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		ctx := context.Background()
		task := notification.NewTask(s, notification.New("", "", slog.New(slog.NewTextHandler(io.Discard, nil))))
		for i, window := range []any{"600", 600.0, " 600 "} {
			job := engine.Task{JobId: fmt.Sprint("ok-", i), Owner: "alice", Input: map[string]any{"title": "hot", notification.DuplicateWindowInput: window}}
			if _, err := task.Execute(ctx, job); err != nil {
				t.Fatalf("%#v: %v", window, err)
			}
		}
		for i, window := range []any{"", nil} {
			job := engine.Task{JobId: fmt.Sprint("none-", i), Owner: "alice", Input: map[string]any{"title": "hot", notification.DuplicateWindowInput: window}}
			if _, err := task.Execute(ctx, job); err != nil {
				t.Fatalf("%#v: %v", window, err)
			}
		}
		var due []store.Notification
		if err := s.Tx(ctx, func(tx *store.Tx) (err error) {
			due, err = tx.DueNotifications(time.Now().Add(time.Hour), 10)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		windows := map[string]int64{}
		for _, n := range due {
			windows[n.Id] = n.DuplicateWindow
		}
		if !maps.Equal(windows, map[string]int64{"task-ok-0": 600, "task-ok-1": 600, "task-ok-2": 600, "task-none-0": 0, "task-none-1": 0}) {
			t.Errorf("the window as given, none without: %v", windows)
		}

		for _, window := range []any{"-1", -1.0, "1.5", "an hour", true} {
			_, err := task.Execute(ctx, engine.Task{JobId: "bad", Owner: "alice", Input: map[string]any{"title": "hot", notification.DuplicateWindowInput: window}})
			var permanent *engine.PermanentError
			if !errors.As(err, &permanent) || !strings.Contains(err.Error(), notification.DuplicateWindowInput) {
				t.Errorf("%#v is a permanent error naming the input: %v", window, err)
			}
		}
	})
}

// BPMN-09: tag and silent are queued with the notification; silent is a boolean from a script or
// true and false as text from the model, anything else is a permanent error
func TestANotificationTaskTakesTagAndSilent(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		ctx := context.Background()
		task := notification.NewTask(s, notification.New("", "", slog.New(slog.NewTextHandler(io.Discard, nil))))
		for i, silent := range []any{true, "true", " TRUE ", false, "false", "", nil} {
			job := engine.Task{JobId: fmt.Sprint("job-", i), Owner: "alice", Input: map[string]any{"title": "dryer", notification.TagInput: fmt.Sprint("tag-", i), notification.SilentInput: silent}}
			if _, err := task.Execute(ctx, job); err != nil {
				t.Fatalf("%#v: %v", silent, err)
			}
		}
		var due []store.Notification
		if err := s.Tx(ctx, func(tx *store.Tx) (err error) {
			due, err = tx.DueNotifications(time.Now().Add(time.Hour), 10)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		silent := map[string]bool{}
		for _, n := range due {
			if n.Tag != "tag-"+strings.TrimPrefix(n.Id, "task-job-") {
				t.Errorf("tag as given: %+v", n)
			}
			silent[n.Id] = n.Silent
		}
		want := map[string]bool{"task-job-0": true, "task-job-1": true, "task-job-2": true, "task-job-3": false, "task-job-4": false, "task-job-5": false, "task-job-6": false}
		if !maps.Equal(silent, want) {
			t.Errorf("silent as given, false without: %v", silent)
		}

		for _, bad := range []any{"yes", "1", 1.0, 1, []any{true}} {
			_, err := task.Execute(ctx, engine.Task{JobId: "bad", Owner: "alice", Input: map[string]any{"title": "dryer", notification.SilentInput: bad}})
			var permanent *engine.PermanentError
			if !errors.As(err, &permanent) || !strings.Contains(err.Error(), notification.SilentInput) {
				t.Errorf("%#v is a permanent error naming the input: %v", bad, err)
			}
		}

		// without both, the notification is as before
		if _, err := task.Execute(ctx, engine.Task{JobId: "plain", Owner: "alice", Input: map[string]any{"title": "plain"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.Tx(ctx, func(tx *store.Tx) (err error) {
			due, err = tx.DueNotifications(time.Now().Add(time.Hour), 20)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, n := range due {
			if n.Id == "task-plain" && (n.Tag != "" || n.Silent) {
				t.Errorf("no tag, not silent: %+v", n)
			}
		}
	})
}

func newTestNotifier(url string) *notification.Notifier {
	return notification.New(url, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func dueNotifications(t *testing.T, s *store.Store) (due []store.Notification) {
	t.Helper()
	if err := s.Tx(context.Background(), func(tx *store.Tx) (err error) {
		due, err = tx.DueNotifications(time.Now().Add(time.Hour), 10)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return due
}

// BPMN-09: with deliver_within the task sends to the notifier and waits for it instead of queueing
func TestANotificationTaskWithDeliverWithinSendsSynchronously(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		notifier := &cloudNotifier{}
		server := httptest.NewServer(notifier)
		t.Cleanup(server.Close)
		task := notification.NewTask(s, newTestNotifier(server.URL))
		input := map[string]any{"title": "door", "message": "ring", notification.TagInput: "bell", notification.SilentInput: true, notification.DuplicateWindowInput: 5, notification.DeliverWithinInput: "PT1S"}
		result, err := task.Execute(context.Background(), engine.Task{JobId: "job-1", Owner: "alice", Input: input})
		if err != nil || result.Output == nil || result.Async {
			t.Fatalf("the task completes once the notifier answered: %+v %v", result, err)
		}
		sent := notifier.messages()
		if len(sent) != 1 || sent[0]["userId"] != "alice" || sent[0]["title"] != "door" || sent[0]["message"] != "ring" || sent[0]["topic"] != notification.Topic || sent[0]["tag"] != "bell" || sent[0]["query"] != "ignore_duplicates_within_seconds=5" {
			t.Errorf("the notifier gets the notification at once: %v", sent)
		}
		if due := dueNotifications(t, s); len(due) != 0 {
			t.Errorf("a synchronous notification is not queued: %+v", due)
		}
	})
}

func TestANotificationTaskWithDeliverWithinFailsPermanently(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		ctx := context.Background()
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
		t.Cleanup(failing.Close)
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		t.Cleanup(slow.Close)
		gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		goneUrl := gone.URL
		gone.Close()

		cases := map[string]struct {
			url      string
			fragment string
			within   string
			max      time.Duration
		}{
			"status 500":      {failing.URL, "notification not delivered within 1s", "PT1S", 3 * time.Second},
			"too slow":        {slow.URL, "notification not delivered within 300ms", "PT0.3S", 3 * time.Second},
			"not reachable":   {goneUrl, "notification not delivered within 1s", "PT1S", 3 * time.Second},
			"no notifier url": {"", "no notifier configured", "PT1S", time.Second},
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				task := notification.NewTask(s, newTestNotifier(c.url))
				start := time.Now()
				_, err := task.Execute(ctx, engine.Task{JobId: "job-" + name, Owner: "alice", Input: map[string]any{"title": "door", notification.DeliverWithinInput: c.within}})
				var permanent *engine.PermanentError
				if !errors.As(err, &permanent) || !strings.Contains(err.Error(), c.fragment) {
					t.Fatalf("a failed delivery is a permanent error containing %q: %v", c.fragment, err)
				}
				if elapsed := time.Since(start); elapsed > c.max {
					t.Errorf("the failure comes within the time of the model, not after the 10 s of the client: %v", elapsed)
				}
			})
		}
		if due := dueNotifications(t, s); len(due) != 0 {
			t.Errorf("a failed synchronous notification is not queued: %+v", due)
		}
	})
}

func TestANotificationTaskRejectsABadDeliverWithin(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		notifier := &cloudNotifier{}
		server := httptest.NewServer(notifier)
		t.Cleanup(server.Close)
		task := notification.NewTask(s, newTestNotifier(server.URL))
		for _, within := range []any{"abc", "PT0S", "PT2M", "PT61S", "-PT1S", "P1D", "1", 1.0, true} {
			_, err := task.Execute(context.Background(), engine.Task{JobId: "bad", Owner: "alice", Input: map[string]any{"title": "door", notification.DeliverWithinInput: within}})
			var permanent *engine.PermanentError
			if !errors.As(err, &permanent) || !strings.Contains(err.Error(), notification.DeliverWithinInput) {
				t.Errorf("%#v is a permanent error naming the input: %v", within, err)
			}
		}
		if sent := notifier.messages(); len(sent) != 0 {
			t.Errorf("nothing is sent for a bad value: %v", sent)
		}
		// the largest value and the empty ones
		if _, err := task.Execute(context.Background(), engine.Task{JobId: "max", Owner: "alice", Input: map[string]any{"title": "door", notification.DeliverWithinInput: "PT1M"}}); err != nil {
			t.Errorf("PT1M is allowed: %v", err)
		}
		for i, within := range []any{"", " ", nil} {
			if _, err := task.Execute(context.Background(), engine.Task{JobId: fmt.Sprint("queued-", i), Owner: "alice", Input: map[string]any{"title": "door", notification.DeliverWithinInput: within}}); err != nil {
				t.Errorf("%#v queues as without the input: %v", within, err)
			}
		}
		if due := dueNotifications(t, s); len(due) != 3 {
			t.Errorf("an empty deliver_within queues: %+v", due)
		}
	})
}

// BPMN-09: a model catches a notification that was not delivered in time at an error boundary event
// and takes another way, e.g. a doorbell on a gateway whose cloud is away
func TestAProcessNotificationNotDeliveredInTimeTakesTheErrorBoundary(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	notifier := &cloudNotifier{}
	notifier.offline.Store(true)
	notifierServer := httptest.NewServer(notifier)
	t.Cleanup(notifierServer.Close)

	config := configuration.Default()
	config.SqlitePath = storetest.MemoryDsn()
	config.Mode, config.MqttBroker = "fog", "memory"
	config.NotifierUrl = notifierServer.URL
	srv, err := server.New(ctx, config, slog.New(slog.NewTextHandler(io.Discard, nil)), server.Dependencies{Broker: mqtt.NewMemory()})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start(ctx)
	c := srv.Controller
	alice := client.TestToken("alice")

	xml := b.Process(
		b.Start("start"),
		b.Service("notify", "notification", b.InText("title", "bell"), b.InText(notification.DeliverWithinInput, "PT1S")),
		b.ErrorBoundary("lost", "notify", ""),
		b.End("delivered"), b.End("gong"),
		b.Flow("start", "notify"), b.Flow("notify", "delivered"), b.Flow("lost", "gong"),
	)
	d, err := c.CreateDeployment(ctx, alice, "processes", model.DeploymentInput{Xml: xml})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "processes", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for inst.State == model.StateRunning || inst.State == model.StatePending {
		if time.Now().After(deadline) {
			t.Fatalf("still %v", inst.State)
		}
		time.Sleep(50 * time.Millisecond)
		if inst, err = c.GetInstance(ctx, alice, "processes", inst.Id); err != nil {
			t.Fatal(err)
		}
	}
	if inst.State != model.StateCompleted {
		t.Fatalf("the boundary event catches the failure: %v %q", inst.State, inst.EndReason)
	}
	page, err := c.ListActivities(ctx, alice, "processes", inst.Id, model.ActivityListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	entered := map[string]bool{}
	for _, a := range page.Items {
		if a.Kind == model.ActivityElementEntered {
			entered[a.ElementId] = true
		}
	}
	if !entered["lost"] || !entered["gong"] || entered["delivered"] {
		t.Errorf("the token takes the way of the boundary event: %v", entered)
	}
	// the notification is not queued: it does not arrive when the cloud is back
	if due := dueNotifications(t, srv.Store); len(due) != 0 {
		t.Errorf("a notification that was not delivered in time is not queued: %v", due)
	}
}
