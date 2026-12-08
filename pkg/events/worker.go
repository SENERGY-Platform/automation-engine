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

package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/engine"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/tracing"
	"github.com/SENERGY-Platform/models/go/models"
	"go.opentelemetry.io/otel/attribute"
)

type WorkerConfig struct {
	// messages older than this are dropped (EVT-06)
	MaxMessageAge time.Duration
	// how often changed descriptions are read, and how often all of them
	SyncInterval       time.Duration
	FullReloadInterval time.Duration
	// a topic no description names any more stays subscribed this long, so that deployments
	// created and deleted on the same topic do not replace the consumer every time: each
	// replacement is a rebalance of the whole consumer group
	TopicGrace time.Duration
	// at most one notification per description in this window (EVT-07)
	ErrorNotificationWindow time.Duration
	// concurrent evaluations of qos 0 descriptions
	AsyncWorkers int
	// deployments whose qos 1 descriptions of a message are handled at the same time; each holds a
	// database connection while it correlates. 1 handles them one after the other.
	CorrelationWorkers int
	// on a gateway: descriptions carry the topic event/{local device}/{local service}, and
	// messages are the raw payload of the device (FOG-06)
	Local bool
}

func DefaultWorkerConfig() WorkerConfig {
	return WorkerConfig{MaxMessageAge: time.Hour, SyncInterval: time.Second, FullReloadInterval: 10 * time.Minute, TopicGrace: 10 * time.Minute, ErrorNotificationWindow: time.Hour, AsyncWorkers: 20, CorrelationWorkers: 4}
}

// Message is a record of a device or import data topic.
type Message struct {
	Topic     string
	Partition int
	Offset    int64
	Value     []byte
	Time      time.Time
}

// Consumer reads topics until ctx is done; handle returning an error means the message is not
// acknowledged and read again.
type Consumer func(ctx context.Context, topics []string, handle func(Message) error) error

type Correlator interface {
	Correlate(ctx context.Context, request engine.CorrelationRequest) (model.CorrelationResult, error)
	QueueNotification(ctx context.Context, userId string, namespace string, title string, message string) error
}

// Worker is the event worker role: it holds the descriptions in memory, subscribes to exactly
// the topics they name, evaluates every message against the descriptions of its device and
// service or import, and correlates triggered events in the process (EVT-01 to EVT-08).
type Worker struct {
	config     WorkerConfig
	store      *store.Store
	evaluator  *Evaluator
	correlator Correlator
	consume    Consumer
	logger     *slog.Logger
	now        func() time.Time

	mux          sync.RWMutex
	byId         map[string]model.EventDescription
	index        map[string][]string
	importTopics map[string]bool
	// topics of analytics operators, shared by all pipelines with an operator of the same name
	analyticsTopics map[string]bool
	// device_log in the cloud, the logical topic of the device-manager source on a gateway
	connectionTopics map[string]bool
	revision         int64
	lastFull         time.Time

	notifyMux sync.Mutex
	notified  map[string]time.Time
	async     chan struct{}
}

func NewWorker(config WorkerConfig, s *store.Store, evaluator *Evaluator, correlator Correlator, consume Consumer, logger *slog.Logger) *Worker {
	return &Worker{
		config: config, store: s, evaluator: evaluator, correlator: correlator, consume: consume, logger: logger, now: time.Now,
		byId: map[string]model.EventDescription{}, index: map[string][]string{}, importTopics: map[string]bool{}, analyticsTopics: map[string]bool{}, connectionTopics: map[string]bool{},
		notified: map[string]time.Time{}, async: make(chan struct{}, max(config.AsyncWorkers, 1)),
	}
}

func serviceKey(deviceId string, serviceId string) string {
	return "s|" + deviceId + "|" + serviceId
}

func topicKey(topic string) string {
	return "t|" + topic
}

func importKey(importId string) string {
	return "i|" + importId
}

func analyticsKey(pipelineId string, operatorId string) string {
	return "a|" + pipelineId + "|" + operatorId
}

func connectionKey(deviceId string) string {
	return "c|" + deviceId
}

func (this *Worker) keyOf(d model.EventDescription) string {
	// the gateway source knows the device by its local id only (SNRGY-5151)
	if d.ConnectionDeviceId != "" {
		if this.config.Local {
			return connectionKey(d.LocalDeviceId)
		}
		return connectionKey(d.ConnectionDeviceId)
	}
	if this.config.Local {
		return topicKey(d.Topic)
	}
	if d.ImportId != "" {
		return importKey(d.ImportId)
	}
	if d.PipelineId != "" {
		return analyticsKey(d.PipelineId, d.OperatorId)
	}
	return serviceKey(d.DeviceId, d.ServiceId)
}

// Sync reads descriptions changed since the last revision, and all of them periodically, so
// that a worker that missed purged tombstones recovers; it returns the topics to read.
func (this *Worker) Sync(ctx context.Context) ([]string, error) {
	this.mux.RLock()
	since := this.revision
	full := this.now().Sub(this.lastFull) >= this.config.FullReloadInterval
	this.mux.RUnlock()
	if full {
		since = 0
	}
	var changed []model.EventDescription
	var removed []string
	var latest int64
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		changed, removed, latest, err = tx.EventDescriptionsSince(since)
		return err
	})
	if err != nil {
		return nil, err
	}
	this.mux.Lock()
	defer this.mux.Unlock()
	if full {
		this.byId = map[string]model.EventDescription{}
		this.lastFull = this.now()
	}
	for _, id := range removed {
		delete(this.byId, id)
	}
	for _, d := range changed {
		this.byId[d.Id] = d
	}
	this.revision = latest
	this.index = map[string][]string{}
	this.importTopics = map[string]bool{}
	this.analyticsTopics = map[string]bool{}
	this.connectionTopics = map[string]bool{}
	topics := map[string]bool{}
	for id, d := range this.byId {
		this.index[this.keyOf(d)] = append(this.index[this.keyOf(d)], id)
		topics[d.Topic] = true
		if d.ImportId != "" {
			this.importTopics[d.Topic] = true
		}
		if d.PipelineId != "" {
			this.analyticsTopics[d.Topic] = true
		}
		if d.ConnectionDeviceId != "" {
			this.connectionTopics[d.Topic] = true
		}
	}
	result := make([]string, 0, len(topics))
	for t := range topics {
		result = append(result, t)
	}
	sort.Strings(result)
	return result, nil
}

// Run syncs the descriptions and restarts the consumer when the set of topics to read changes:
// at once for a new topic, for a topic no longer named only after TopicGrace.
func (this *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(this.config.SyncInterval)
	defer ticker.Stop()
	var current []string
	// when each topic of current or of the descriptions was last named by a description
	lastNeeded := map[string]time.Time{}
	var stop context.CancelFunc
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	for {
		needed, err := this.Sync(ctx)
		if err != nil {
			if ctx.Err() == nil {
				this.logger.Warn("unable to read event descriptions", "error", err)
			}
		} else if topics := this.topicsToRead(current, needed, lastNeeded); !slices.Equal(topics, current) {
			if stop != nil {
				stop()
			}
			current = topics
			stop, err = this.startConsumer(ctx, topics)
			if err != nil {
				this.logger.Error("unable to start event consumer", "error", err)
				current = nil
			}
			this.logger.Info("event worker topics", "count", len(topics), "needed", len(needed))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// topicsToRead is the sorted set of the needed topics and of the current ones that were needed
// within TopicGrace; it records the needed topics in lastNeeded and forgets the dropped ones.
// A message on a topic kept this way finds no description and is dropped by Handle.
func (this *Worker) topicsToRead(current []string, needed []string, lastNeeded map[string]time.Time) []string {
	now := this.now()
	for _, topic := range needed {
		lastNeeded[topic] = now
	}
	result := slices.Clone(needed)
	for _, topic := range current {
		if !slices.Contains(needed, topic) && now.Sub(lastNeeded[topic]) < this.config.TopicGrace {
			result = append(result, topic)
		}
	}
	sort.Strings(result)
	for topic := range lastNeeded {
		if !slices.Contains(result, topic) {
			delete(lastNeeded, topic)
		}
	}
	return result
}

// startConsumer reads the topics until the returned function is called. A message is handled
// with ctx, not with the context of the consumer: a message in hand when the topics change and
// the consumer is replaced is correlated rather than dropped; read again, its message id keeps
// it from correlating twice (SNRGY-5037)
func (this *Worker) startConsumer(ctx context.Context, topics []string) (context.CancelFunc, error) {
	consumerCtx, cancel := context.WithCancel(ctx)
	if len(topics) == 0 {
		return cancel, nil
	}
	err := this.consume(consumerCtx, topics, func(m Message) error { return this.Handle(ctx, m) })
	return cancel, err
}

// DeviceMessage is a message of platform-connector on a device data topic: the value of a
// service, by protocol segment, as the service describes it.
type DeviceMessage struct {
	DeviceId  string         `json:"device_id"`
	ServiceId string         `json:"service_id"`
	Value     map[string]any `json:"value"`
	// set when the message replaces the value of the record time; a nil value then deletes it
	Correction *DeviceCorrection `json:"correction,omitempty"`
}

// DeviceCorrection is the correction object of a device message. Previous mirrors the envelope: an
// object with the single key "value", which holds the replaced value in the form of the value of
// the message, time field included. Source names who corrected.
type DeviceCorrection struct {
	Previous *PreviousValue `json:"previous,omitempty" description:"the replaced value in the form of the envelope: {\"value\": <value of the message as it was sent before>}; absent, null or without value: the sender did not name it"`
	Source   string         `json:"source,omitempty"`
}

// PreviousValue is the previous value of a device correction, wrapped like the value of the envelope.
type PreviousValue struct {
	Value map[string]any `json:"value"`
}

// UnmarshalJSON reads what is not of the form {"value": {...}} as no previous value, so that a
// sender of the former form (the value itself) does not make the whole message unreadable. A former
// previous whose service has an output named value is misread as the new form.
func (this *PreviousValue) UnmarshalJSON(raw []byte) error {
	this.Value = unwrapPrevious(raw, "value")
	return nil
}

// unwrapPrevious returns the object under key of a previous, nil if previous is no object or holds
// no object under key.
func unwrapPrevious(raw []byte, key string) map[string]any {
	var wrapper map[string]json.RawMessage
	if json.Unmarshal(raw, &wrapper) != nil {
		return nil
	}
	var inner map[string]any
	if json.Unmarshal(wrapper[key], &inner) != nil {
		return nil
	}
	return inner
}

// correction converts to the internal form, in which Previous is the value itself: what the
// condition script sees and what is stored. A previous without value is no previous.
func (this *DeviceCorrection) correction() *Correction {
	if this == nil {
		return nil
	}
	c := &Correction{Source: this.Source}
	if this.Previous != nil {
		c.Previous = this.Previous.Value
	}
	return c
}

// Correction marks a message as the correction of a value sent before, at the same record time.
// Previous is the value replaced, if the sender knows it, in the form of the value of the
// message (unwrapped from the message, see DeviceCorrection and OperatorCorrection); Source names
// who corrected.
type Correction struct {
	Previous map[string]any `json:"previous,omitempty"`
	Source   string         `json:"source,omitempty"`
}

// OperatorMessage is a message of an analytics operator on its output topic: the outputs of the
// operator under "analytics", with the pipeline and the operator that wrote them (SNRGY-5113).
type OperatorMessage struct {
	PipelineId string         `json:"pipeline_id" description:"id of the pipeline in analytics-pipeline"`
	OperatorId string         `json:"operator_id" description:"id of the operator in the pipeline"`
	Analytics  map[string]any `json:"analytics" description:"outputs of the operator; the local variable event of the correlation"`
	// set when the message replaces the output of the record time; nil analytics then delete it
	Correction *OperatorCorrection `json:"correction,omitempty" description:"marks the message as the correction of an output sent before"`
}

// OperatorCorrection is the correction object of an operator message. Previous mirrors the
// envelope: an object with the single key "analytics", which holds the replaced outputs in the
// form of the analytics of the message. Source names who corrected.
type OperatorCorrection struct {
	Previous *PreviousAnalytics `json:"previous,omitempty" description:"the replaced outputs in the form of the envelope: {\"analytics\": <analytics of the message as it was sent before>}; absent, null or without analytics: the sender did not name it"`
	Source   string             `json:"source,omitempty"`
}

// PreviousAnalytics is the previous value of an operator correction, wrapped like the analytics of
// the envelope.
type PreviousAnalytics struct {
	Analytics map[string]any `json:"analytics"`
}

// UnmarshalJSON reads what is not of the form {"analytics": {...}} as no previous value, so that a
// sender of the former form (the analytics themselves) does not make the whole message unreadable.
// A former previous whose operator has an output named analytics is misread as the new form.
func (this *PreviousAnalytics) UnmarshalJSON(raw []byte) error {
	this.Analytics = unwrapPrevious(raw, "analytics")
	return nil
}

// correction converts to the internal form, see DeviceCorrection.correction.
func (this *OperatorCorrection) correction() *Correction {
	if this == nil {
		return nil
	}
	c := &Correction{Source: this.Source}
	if this.Previous != nil {
		c.Previous = this.Previous.Analytics
	}
	return c
}

// ConnectionMessage is a message of platform-connector on the device_log topic: the connection
// state of a device, keyed by its id (SNRGY-5151). The gateway source reports the same, by the
// local id of the device. Other fields of the message are ignored.
type ConnectionMessage struct {
	Id        string    `json:"id" description:"id of the device"`
	Connected *bool     `json:"connected" description:"true: online, false: offline; the value of the event is online or offline"`
	Time      time.Time `json:"time" description:"when the state changed"`
}

// Handle evaluates a message against its descriptions; qos 1 descriptions are evaluated and
// correlated before the message is acknowledged, qos 0 ones afterwards (EVT-05).
func (this *Worker) Handle(ctx context.Context, m Message) error {
	age := this.now().Sub(m.Time)
	if !m.Time.IsZero() && age > this.config.MaxMessageAge {
		return nil
	}
	this.mux.RLock()
	isImport := this.importTopics[m.Topic]
	isAnalytics := this.analyticsTopics[m.Topic]
	isConnection := this.connectionTopics[m.Topic]
	this.mux.RUnlock()
	var key string
	var payload map[string]any
	var correction *Correction
	var deletion bool
	if isConnection {
		var c ConnectionMessage
		if err := json.Unmarshal(m.Value, &c); err != nil || c.Id == "" || c.Connected == nil {
			return nil
		}
		key = connectionKey(c.Id)
		payload = map[string]any{"connected": *c.Connected}
	} else if isImport {
		if err := json.Unmarshal(m.Value, &payload); err != nil {
			return nil
		}
		importId, _ := payload["import_id"].(string)
		key = importKey(importId)
	} else if isAnalytics {
		var o OperatorMessage
		if err := json.Unmarshal(m.Value, &o); err != nil || o.PipelineId == "" {
			return nil
		}
		key = analyticsKey(o.PipelineId, o.OperatorId)
		payload = o.Analytics
		correction, deletion = o.Correction.correction(), o.Correction != nil && o.Analytics == nil
		if payload == nil {
			payload = map[string]any{}
		}
	} else if this.config.Local {
		key = topicKey(m.Topic)
	} else {
		var e DeviceMessage
		if err := json.Unmarshal(m.Value, &e); err != nil {
			return nil
		}
		key = serviceKey(e.DeviceId, e.ServiceId)
		payload = e.Value
		correction, deletion = e.Correction.correction(), e.Correction != nil && e.Value == nil
	}
	this.mux.RLock()
	descriptions := make([]model.EventDescription, 0, len(this.index[key]))
	for _, id := range this.index[key] {
		descriptions = append(descriptions, this.byId[id])
	}
	this.mux.RUnlock()
	// partition and offset alone are not unique across topics (EVT-05)
	messageId := fmt.Sprintf("%s:%d:%d", m.Topic, m.Partition, m.Offset)
	ageSeconds := float64(int64(max(age, 0).Seconds()))
	if correction != nil {
		this.logger.InfoContext(ctx, "event correction received", "key", key, "time", m.Time, "source", correction.Source, "deletion", deletion)
	}
	// qos 1 descriptions per deployment
	var groups [][]pending
	group := map[string]int{}
	for _, d := range descriptions {
		// Kafka delivers again what a consumer had not committed, also after its topic was not
		// read for days; a description only counts messages from after its deployment version was
		// created. A gateway gets no messages again and timestamps them on arrival (SNRGY-5037)
		if !this.config.Local && !m.Time.IsZero() && m.Time.Before(d.ActiveSince) {
			continue
		}
		// a condition that ended the process is not evaluated again until the deployment is
		// updated or reset; its waiting instances have an incident already (EXPR-03)
		if d.Suspended != "" {
			continue
		}
		// a correction replaces a value that may have triggered already: it triggers only where
		// the description allows it, and the deletion of a value never does
		if correction != nil && (deletion || d.Corrections != model.CorrectionsTrigger) {
			continue
		}
		// its own copy: the value goes to the condition script as a live object that the script may
		// change, and descriptions are evaluated at the same time, those of qos 0 and those of qos 1
		// of different deployments
		payload := copyPayload(payload)
		var own *Correction
		if correction != nil {
			own = &Correction{Previous: copyPayload(correction.Previous), Source: correction.Source}
		}
		if this.config.Local && d.ConnectionDeviceId == "" {
			decoded, err := decodeFor(d, m.Value)
			if err != nil {
				this.notifyError(ctx, d, fmt.Errorf("unable to read the device message: %w", err))
				continue
			}
			payload = decoded
		}
		if d.Qos == 1 {
			i, ok := group[d.DeploymentId]
			if !ok {
				i = len(groups)
				group[d.DeploymentId] = i
				groups = append(groups, nil)
			}
			groups[i] = append(groups[i], pending{d, payload, own})
			continue
		}
		this.async <- struct{}{}
		go func() {
			defer func() { <-this.async }()
			if err := this.process(ctx, d, payload, own, messageId, ageSeconds); err != nil {
				this.logger.WarnContext(ctx, "event correlation failed", "event", d.MessageName, "error", err)
			}
		}()
	}
	return this.processGroups(ctx, groups, messageId, ageSeconds)
}

// pending is a qos 1 description with the payload it evaluates
type pending struct {
	d          model.EventDescription
	payload    map[string]any
	correction *Correction
}

// processGroups handles the qos 1 descriptions of a message, the deployments in parallel on at
// most CorrelationWorkers, the descriptions of a deployment one after the other, as all of them
// before: a correlation can move an instance on to another event of its deployment that waits for
// the same message. Message names are deploymentId_elementId, so two groups never correlate the
// same instance, and a correlation locks only the row of its instance. The message is committed
// when all are handled; errors are joined.
func (this *Worker) processGroups(ctx context.Context, groups [][]pending, messageId string, ageSeconds float64) error {
	errs := make([]error, len(groups))
	run := func(i int) {
		for _, p := range groups[i] {
			errs[i] = errors.Join(errs[i], this.process(ctx, p.d, p.payload, p.correction, messageId, ageSeconds))
		}
	}
	if this.config.CorrelationWorkers <= 1 || len(groups) <= 1 {
		for i := range groups {
			run(i)
		}
		return errors.Join(errs...)
	}
	slots := make(chan struct{}, this.config.CorrelationWorkers)
	var wg sync.WaitGroup
	for i := range groups {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() {
				<-slots
				wg.Done()
			}()
			run(i)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// process returns only errors worth reading the message again for
func (this *Worker) process(ctx context.Context, d model.EventDescription, payload map[string]any, correction *Correction, messageId string, ageSeconds float64) (err error) {
	ctx, span := tracing.Start(ctx, "event "+d.MessageName, tracing.Instance{Namespace: d.Namespace, DeploymentId: d.DeploymentId, Owner: d.Owner},
		attribute.String("element_id", d.ElementId), attribute.String("message_id", messageId))
	defer func() { tracing.End(span, err) }()
	evaluation, err := this.evaluator.Evaluate(d, payload)
	if errors.Is(err, ErrUnavailable) {
		return err
	}
	if err != nil {
		this.notifyError(ctx, d, err)
		return nil
	}
	if !evaluation.Triggered {
		return nil
	}
	locals := map[string]any{"event": evaluation.Value, "age": ageSeconds, "msg_id": messageId}
	if correction != nil {
		// previous is null where the sender did not know the replaced value
		var previous any
		if correction.Previous != nil {
			previous = correction.Previous
		}
		locals["correction"] = map[string]any{"previous": previous, "source": correction.Source}
	}
	if d.DeviceId != "" {
		// the member of a device group that triggered, the device itself otherwise (SNRGY-5054)
		locals["device_id"], locals["service_id"] = d.DeviceId, d.ServiceId
	}
	if d.ConnectionDeviceId != "" {
		// the platform id also on a gateway, where the source reports by the local id (SNRGY-5151)
		locals["device_id"] = d.ConnectionDeviceId
	}
	_, err = this.correlator.Correlate(ctx, engine.CorrelationRequest{
		MessageInput: model.MessageInput{
			Name: d.MessageName, All: true, MessageId: messageId + "|" + d.MessageName,
			LocalVariables: locals,
		},
		OwnerFilter:       d.Owner,
		DeploymentVersion: d.Version,
	})
	var modelErr *model.Error
	if errors.As(err, &modelErr) && modelErr.Kind != model.KindInternal && modelErr.Kind != model.KindUnavailable {
		this.logger.WarnContext(ctx, "event correlation rejected", "event", d.MessageName, "error", err)
		return nil
	}
	return err
}

// notifyError tells the owner about a failing evaluation, at most once per window, and does not
// block the consumption (EVT-07)
func (this *Worker) notifyError(ctx context.Context, d model.EventDescription, err error) {
	this.notifyMux.Lock()
	last, ok := this.notified[d.Id]
	if ok && this.now().Sub(last) < this.config.ErrorNotificationWindow {
		this.notifyMux.Unlock()
		return
	}
	this.notified[d.Id] = this.now()
	this.notifyMux.Unlock()
	source := d.DeviceId + " " + d.ServiceId
	if d.ImportId != "" {
		source = "import " + d.ImportId
	}
	if d.PipelineId != "" {
		source = "operator " + d.OperatorId + " of pipeline " + d.PipelineId
	}
	if d.ConnectionDeviceId != "" {
		source = "connection of device " + d.ConnectionDeviceId
	}
	message := fmt.Sprintf("The event %v of deployment %v could not be evaluated for %v: %v", d.ElementId, d.DeploymentId, strings.TrimSpace(source), err)
	if notifyErr := this.correlator.QueueNotification(ctx, d.Owner, d.Namespace, "Event evaluation failed", message); notifyErr != nil {
		this.logger.WarnContext(ctx, "unable to queue event error notification", "error", notifyErr)
	}
}

// decodeFor reads the raw payload of a local event with the service of the description
func decodeFor(d model.EventDescription, raw []byte) (map[string]any, error) {
	var service models.Service
	if err := json.Unmarshal(d.Service, &service); err != nil {
		return nil, fmt.Errorf("invalid service of event description: %w", err)
	}
	return DecodeLocalEvent(raw, service)
}

// copyPayload copies a decoded JSON value deeply, its maps and lists; other values are immutable
func copyPayload(payload map[string]any) map[string]any {
	if payload == nil {
		return nil
	}
	return copyValue(payload).(map[string]any)
}

func copyValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(v))
		for key, item := range v {
			result[key] = copyValue(item)
		}
		return result
	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = copyValue(item)
		}
		return result
	default:
		return v
	}
}
