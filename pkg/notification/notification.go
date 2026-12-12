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

// Package notification sends user notifications through the notifier and copies them to
// developer-notifications, in the format process-incident-api uses today (INC-02), and is the
// task type "notification" of processes (Task, BPMN-09).
package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/engine"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/tracing"
	devnotifications "github.com/SENERGY-Platform/developer-notifications/pkg/client"
)

type Notifier struct {
	notifierUrl  string
	developerUrl string
	// for both targets; the client of developer-notifications (v0.0.9) sends without a timeout,
	// and a call hanging longer than the claim of the notification would let another replica
	// send it again (SNRGY-5141)
	http   *http.Client
	logger *slog.Logger
}

// New creates a notifier; an empty URL disables the respective target.
func New(notifierUrl string, developerNotificationsUrl string, logger *slog.Logger) *Notifier {
	return &Notifier{notifierUrl: notifierUrl, developerUrl: developerNotificationsUrl, http: &http.Client{Timeout: 10 * time.Second}, logger: logger}
}

type message struct {
	UserId  string `json:"userId"`
	Title   string `json:"title"`
	Message string `json:"message"`
	Topic   string `json:"topic"`
	// the notifier replaces the notification of the user with the same tag; Silent delivers
	// without sound
	Tag    string `json:"tag,omitempty"`
	Silent bool   `json:"silent,omitempty"`
}

// Notify returns an error if the notifier did not accept the message, so that it is retried.
// developer-notifications gets a copy, best effort, except of the notifications a process sends
// (BPMN-09): they are what the owner asked for, not a fault.
func (this *Notifier) Notify(ctx context.Context, n store.Notification) error {
	if err := this.Send(ctx, n); err != nil {
		return err
	}
	if n.Topic == Topic {
		return nil
	}
	return this.copyToDevelopers(ctx, n)
}

// Configured tells whether a notifier URL is set. Send does nothing without one and returns nil.
func (this *Notifier) Configured() bool {
	return this.notifierUrl != ""
}

// Send delivers to the notifier only.
func (this *Notifier) Send(ctx context.Context, n store.Notification) error {
	if this.notifierUrl != "" {
		body, err := json.Marshal(message{UserId: n.UserId, Title: n.Title, Message: n.Message, Topic: n.Topic, Tag: n.Tag, Silent: n.Silent})
		if err != nil {
			return err
		}
		url := this.notifierUrl + "/notifications"
		if n.DuplicateWindow > 0 {
			url += "?ignore_duplicates_within_seconds=" + strconv.FormatInt(n.DuplicateWindow, 10)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if err = tracing.Inject(ctx, req); err != nil {
			return err
		}
		resp, err := this.http.Do(req)
		if err != nil {
			// no answer at all: the engine postpones the other due notifications as well
			return &engine.NotifierUnreachableError{Err: err}
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			text, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			return fmt.Errorf("notifier answered %v: %s", resp.Status, text)
		}
	}
	return nil
}

// copyToDevelopers names the namespace as a tag and in the body, so that a process and a smart
// service of the same name can be told apart
func (this *Notifier) copyToDevelopers(ctx context.Context, n store.Notification) error {
	if this.developerUrl == "" {
		return nil
	}
	tags := []string{"process-incident", "user-notification", n.UserId}
	body := fmt.Sprintf("Notification For %v\n", n.UserId)
	if n.Namespace != "" {
		tags = append(tags, n.Namespace)
		body += fmt.Sprintf("Namespace: %v\n", n.Namespace)
	}
	err := this.sendToDevelopers(ctx, devnotifications.Message{
		Sender: "github.com/SENERGY-Platform/automation-engine",
		Title:  "Process-Incident-User-Notification",
		Tags:   tags,
		Body:   body + fmt.Sprintf("Title: %v\nMessage: %v\n", n.Title, n.Message),
	})
	if err != nil {
		this.logger.Warn("unable to send developer notification", "error", err)
	}
	return nil
}

// sendToDevelopers posts the message as the client of developer-notifications does, with the
// timeout of the notifier
func (this *Notifier) sendToDevelopers(ctx context.Context, m devnotifications.Message) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, this.developerUrl+"/messages", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if err = tracing.Inject(ctx, req); err != nil {
		return err
	}
	resp, err := this.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("developer-notifications answered %v: %s", resp.Status, text)
	}
	return nil
}
