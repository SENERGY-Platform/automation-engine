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

package modules

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/tracing"
)

const TypeWatcher = "watcher"

// Maintenance starts maintenance procedures without a caller (SMS-13). While a run of the
// procedure is running, StartMaintenanceInternal queues a rerun instead, which
// StartMaintenanceRerun starts once that run ended (SNRGY-5143).
type Maintenance interface {
	StartMaintenanceInternal(ctx context.Context, id string, procedure string, variables map[string]any) (model.Instance, error)
	StartMaintenanceRerun(ctx context.Context, rerun store.MaintenanceRerun) (model.Instance, error)
}

// GenericHttp sends requests from models under the HTTP policy of a namespace (NS-04).
type GenericHttp interface {
	Do(namespace string, req *http.Request) (*http.Response, error)
}

// WatcherSettings are the values of the former watcher worker (TASK-29).
type WatcherSettings struct {
	AllowGenericRequests bool
	MinInterval          time.Duration
	DefaultInterval      time.Duration
	// device-repository announces changes of device groups and deletions of devices to the
	// engine (Kafka), so a watch of a device group is checked on those instead of by interval
	// (SNRGY-5132)
	DeviceGroupEvents bool
	// with announcements, a watch of a device group is still checked after this time since its
	// last check, in case an announcement was missed; 24 h if not positive
	DeviceGroupRecheck time.Duration
}

// AddWatcher registers the watcher task type (TASK-27): instead of an own database and API, the
// watches are rows of the engine, checked by every replica in turn.
func (this *Runtime) AddWatcher(maintenance Maintenance, generic GenericHttp, settings WatcherSettings) {
	w := &watcher{runtime: this, maintenance: maintenance, generic: generic, settings: settings, http: &http.Client{Timeout: 5 * time.Second}}
	this.watcher = w
	this.add(TypeWatcher, w)
}

type watcher struct {
	runtime     *Runtime
	maintenance Maintenance
	generic     GenericHttp
	settings    WatcherSettings
	http        *http.Client
}

const watchPrefix = TypeWatcher + "."

func (this *watcher) Do(ctx context.Context, task Task) (modules []model.Module, outputs map[string]any, err error) {
	var root store.Instance
	err = this.runtime.store.Tx(ctx, func(tx *store.Tx) error {
		root, err = tx.GetInstance(task.RootInstanceId, false)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	procedure, _ := input(task, watchPrefix+"maintenance_procedure")
	if procedure == "" {
		return nil, nil, fmt.Errorf("missing variable: %vmaintenance_procedure", watchPrefix)
	}
	parameters := map[string]any{}
	for name, value := range task.Inputs {
		if id, ok := strings.CutPrefix(name, watchPrefix+"maintenance_procedure_inputs."); ok {
			if s, ok := value.(string); ok {
				var parsed any
				if json.Unmarshal([]byte(s), &parsed) == nil {
					value = parsed
				}
			}
			parameters[id] = value
		}
	}
	interval := this.settings.DefaultInterval
	if raw, ok := input(task, watchPrefix+"watch_interval"); ok {
		if d, err := time.ParseDuration(raw); err == nil {
			interval = d
		}
	}
	interval = max(interval, this.settings.MinInterval)
	hashType, _ := input(task, watchPrefix+"hash_type")
	if hashType == "" {
		hashType = "md5"
	}
	id := task.ModuleId()
	now := this.runtime.now()
	w := store.Watch{Id: id, InstanceId: root.Id, Namespace: root.Namespace, Owner: root.Owner, Procedure: procedure, Parameters: parameters,
		HashType: hashType, Interval: interval, NextAt: now, CreatedAt: now}
	var members []string
	if w.DeviceGroupId, err = this.deviceGroup(task); err != nil {
		return nil, nil, err
	}
	if w.DeviceGroupId != "" {
		// the baseline is the group as it is now, so that a change before the first announcement
		// counts; a group the owner cannot read fails the task instead of every check. The watch
		// is still checked once at once, for a change announced before it was stored.
		var message string
		w.LastHash, members, message, _ = this.checkDeviceGroup(ctx, w)
		if message != "" {
			return nil, nil, errors.New(message)
		}
		w.HashType = hashTypeDeviceIds
	} else if w.Request, err = this.request(task); err != nil {
		return nil, nil, err
	}
	err = this.runtime.store.Tx(ctx, func(tx *store.Tx) error {
		if err := tx.SaveWatch(w); err != nil {
			return err
		}
		return tx.SetWatchDevices(id, members)
	})
	if err != nil {
		return nil, nil, err
	}
	modules = []model.Module{{Id: id, ModuleType: TypeWatcher, Data: map[string]any{"watcher_id": id}, Keys: []string{},
		DeleteInfo: &model.ModuleDeleteInfo{UserId: root.Owner, Resource: &model.ResourceRef{Kind: model.ResourceWatch, Namespace: root.Namespace, Id: id}}}}
	return modules, map[string]any{"watcher_id": id}, nil
}

const hashTypeDeviceIds = "deviceids"

// recheck is the time after which a parked watch of a device group is checked anyway
func (this *watcher) recheck() time.Duration {
	if this.settings.DeviceGroupRecheck <= 0 {
		return 24 * time.Hour
	}
	return this.settings.DeviceGroupRecheck
}

// deviceGroup reads the device group to watch (SNRGY-5132): its id, as text or JSON string, or
// the IoT option of a device group as the start form gives it. Empty without the variable or
// when one of the criteria comes first, which wins as with the worker.
func (this *watcher) deviceGroup(task Task) (string, error) {
	for _, name := range []string{"watch_devices_by_criteria", "watch_modified_devices_by_criteria"} {
		if _, ok := input(task, watchPrefix+name); ok {
			return "", nil
		}
	}
	raw, ok := input(task, watchPrefix+"watch_device_group")
	if !ok {
		return "", nil
	}
	raw = strings.TrimSpace(raw)
	var id string
	switch {
	case strings.HasPrefix(raw, "{"):
		var option struct {
			DeviceGroupSelection *struct {
				Id string `json:"id"`
			} `json:"device_group_selection"`
		}
		if err := json.Unmarshal([]byte(raw), &option); err != nil {
			return "", fmt.Errorf("invalid %vwatch_device_group: %w", watchPrefix, err)
		}
		if option.DeviceGroupSelection == nil {
			return "", fmt.Errorf("invalid %vwatch_device_group: the option selects no device group", watchPrefix)
		}
		id = option.DeviceGroupSelection.Id
	case strings.HasPrefix(raw, `"`):
		if err := json.Unmarshal([]byte(raw), &id); err != nil {
			return "", fmt.Errorf("invalid %vwatch_device_group: %w", watchPrefix, err)
		}
	default:
		id = raw
	}
	if id = strings.TrimSpace(id); id == "" {
		return "", fmt.Errorf("invalid %vwatch_device_group: empty device group id", watchPrefix)
	}
	return id, nil
}

// request reads what to watch: devices matching criteria through device-selection, or a
// generic request if allowed; the first variable present wins, as with the worker
func (this *watcher) request(task Task) (model.WatchRequest, error) {
	selectables := func(raw string, query string) (model.WatchRequest, error) {
		// the body goes to device-selection unchanged; aspect_ids is checked like the worker did,
		// so that a wrong type fails the task and not every later check
		var criteria []struct {
			AspectIds []string `json:"aspect_ids"`
		}
		if err := json.Unmarshal([]byte(raw), &criteria); err != nil {
			return model.WatchRequest{}, fmt.Errorf("invalid criteria: %w", err)
		}
		return model.WatchRequest{Method: http.MethodPost, Endpoint: this.runtime.settings.DeviceSelectionUrl + "/v2/query/selectables?" + query, Body: []byte(raw), AddAuthToken: true}, nil
	}
	if raw, ok := input(task, watchPrefix+"watch_devices_by_criteria"); ok {
		return selectables(raw, "include_devices=true")
	}
	if raw, ok := input(task, watchPrefix+"watch_modified_devices_by_criteria"); ok {
		return selectables(raw, "include_devices=true&include_id_modified=true")
	}
	if raw, ok := input(task, watchPrefix+"watch_request"); ok && this.settings.AllowGenericRequests {
		var request struct {
			Method       string `json:"method"`
			Endpoint     string `json:"endpoint"`
			Body         []byte `json:"body"`
			AddAuthToken bool   `json:"add_auth_token"`
		}
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			return model.WatchRequest{}, fmt.Errorf("invalid watch request: %w", err)
		}
		return model.WatchRequest{Method: request.Method, Endpoint: request.Endpoint, Body: request.Body, AddAuthToken: request.AddAuthToken, Generic: true}, nil
	}
	return model.WatchRequest{}, fmt.Errorf("missing variable: no known watch request found")
}

// RunWatches checks due watches until ctx is done.
func (this *Runtime) RunWatches(ctx context.Context, tick time.Duration) {
	if this.watcher == nil {
		return
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		if err := this.CheckWatches(ctx); err != nil && ctx.Err() == nil {
			this.logger.WarnContext(ctx, "watches incomplete", "error", err)
		}
		if err := this.StartReruns(ctx); err != nil && ctx.Err() == nil {
			this.logger.WarnContext(ctx, "reruns of maintenance procedures incomplete", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CheckWatches checks the due watches once.
func (this *Runtime) CheckWatches(ctx context.Context) error {
	// claimed watches are due one interval after the start of the pass, not again within it
	start := this.now()
	for {
		var due []store.Watch
		err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
			due, err = tx.ClaimDueWatches(start, 20)
			return err
		})
		if err != nil || len(due) == 0 {
			return err
		}
		results := make([]watchResult, len(due))
		fired := map[string][]int{}
		var order []string
		for i, w := range due {
			r := &results[i]
			if w.DeviceGroupId != "" {
				r.hash, r.members, r.message, r.gone = this.watcher.checkDeviceGroup(ctx, w)
			} else {
				r.hash, r.message = this.watcher.check(ctx, w)
			}
			if r.message == "" && r.hash != w.LastHash && w.LastHash != "" {
				// a change starts the procedure; the first check only sets the baseline
				key := triggerKey(w)
				if _, ok := fired[key]; !ok {
					order = append(order, key)
				}
				fired[key] = append(fired[key], i)
			}
		}
		// watches of an instance that fired for the same procedure and inputs start it once, since
		// a run reads the whole current state (SNRGY-5143)
		for _, key := range order {
			w := due[fired[key][0]]
			if _, err := this.watcher.maintenance.StartMaintenanceInternal(ctx, w.InstanceId, w.Procedure, w.Parameters); err != nil {
				// the hashes stay, the next checks trigger again instead of losing the change
				for _, i := range fired[key] {
					results[i].hash, results[i].message = due[i].LastHash, "trigger: "+err.Error()
				}
			}
		}
		for i, w := range due {
			hash, members, message, gone := results[i].hash, results[i].members, results[i].message, results[i].gone
			if message != "" {
				hash = w.LastHash
			}
			// once checked, the watch of a device group waits for the next announcement, or the
			// recheck for a missed one; so does that of a deleted group, whose recreation would be
			// announced. Other failures, a failed trigger among them, are retried after the
			// interval.
			park := w.DeviceGroupId != "" && this.watcher.settings.DeviceGroupEvents && (message == "" || gone)
			err = this.store.Tx(ctx, func(tx *store.Tx) error {
				if err := tx.UpdateWatch(w.Id, hash, message); err != nil {
					return err
				}
				if members != nil {
					if err := tx.SetWatchDevices(w.Id, members); err != nil {
						return err
					}
				}
				if park {
					return tx.ParkWatch(w.Id, w.NextAt, this.now().Add(this.watcher.recheck()))
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
}

// watchResult is the outcome of the check of a claimed watch
type watchResult struct {
	hash    string
	members []string
	message string
	gone    bool
}

// triggerKey identifies the start a fired watch asks for: instance, procedure and its inputs
// as JSON with sorted keys, no inputs the same as empty ones
func triggerKey(w store.Watch) string {
	inputs := "{}"
	if len(w.Parameters) > 0 {
		raw, _ := json.Marshal(w.Parameters)
		inputs = string(raw)
	}
	return w.InstanceId + "\x00" + w.Procedure + "\x00" + inputs
}

// rerunClaim is how long a replica holds a claimed rerun; a rerun whose start failed is
// retried when its claim ran out
const rerunClaim = time.Minute

// StartReruns starts the reruns of maintenance procedures whose run ended (SNRGY-5143). A rerun
// that cannot start is retried, unless the instance or its procedure is gone or the start is
// invalid, which a retry would not change.
func (this *Runtime) StartReruns(ctx context.Context) error {
	if this.watcher == nil || this.watcher.maintenance == nil {
		return nil
	}
	start := this.now()
	for {
		var due []store.MaintenanceRerun
		err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
			due, err = tx.ClaimMaintenanceReruns(start, start.Add(rerunClaim), 20)
			return err
		})
		if err != nil || len(due) == 0 {
			return err
		}
		for _, r := range due {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_, err := this.watcher.maintenance.StartMaintenanceRerun(ctx, r)
			if err == nil {
				continue
			}
			if !errors.Is(err, model.ErrNotFound) && !errors.Is(err, model.ErrBadRequest) {
				this.logger.WarnContext(ctx, "rerun of a maintenance procedure failed, retried", "instance_id", r.InstanceId, "procedure", r.Procedure, "error", err)
				continue
			}
			this.logger.WarnContext(ctx, "rerun of a maintenance procedure dropped", "instance_id", r.InstanceId, "procedure", r.Procedure, "error", err)
			err = this.store.Tx(ctx, func(tx *store.Tx) error {
				return tx.DeleteMaintenanceRerun(r.InstanceId, r.Procedure, r.VariablesHash)
			})
			if err != nil {
				return err
			}
		}
	}
}

// check requests the watched resource and hashes its answer; message reports a failure
func (this *watcher) check(ctx context.Context, w store.Watch) (hash string, message string) {
	req, err := http.NewRequestWithContext(ctx, w.Request.Method, w.Request.Endpoint, bytes.NewReader(w.Request.Body))
	if err != nil {
		return "", err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	if w.Request.AddAuthToken {
		token, err := this.runtime.token(w.Owner)
		if err != nil {
			return "", "token: " + err.Error()
		}
		req.Header.Set("Authorization", token)
	}
	var resp *http.Response
	if w.Request.Generic {
		if this.generic == nil {
			return "", "generic watch requests are not available"
		}
		resp, err = this.generic.Do(w.Namespace, req)
	} else {
		if err = tracing.Inject(ctx, req); err != nil {
			return "", err.Error()
		}
		resp, err = this.http.Do(req)
	}
	if err != nil {
		return "", err.Error()
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", err.Error()
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Sprintf("%v %v: %v", w.Request.Method, w.Request.Endpoint, resp.Status)
	}
	return hashOf(w.HashType, body), ""
}

// checkDeviceGroup reads the device group of a watch with the token of the owner, uncached, and
// hashes its sorted device ids as the deviceids hash does an answer (SNRGY-5132). device-repository
// leaves out the devices the owner may not execute, as for the read of the generic watch it
// replaces. message reports a failure, gone that the group does not exist.
func (this *watcher) checkDeviceGroup(ctx context.Context, w store.Watch) (hash string, members []string, message string, gone bool) {
	token, err := this.runtime.token(w.Owner)
	if err != nil {
		return "", nil, "token: " + err.Error(), false
	}
	group, err, code := this.runtime.iot.ReadDeviceGroup(ctx, w.DeviceGroupId, token, false)
	if code == http.StatusNotFound {
		return "", nil, fmt.Sprintf("device group %v not found", w.DeviceGroupId), true
	}
	if err != nil {
		return "", nil, fmt.Sprintf("device group %v: %v", w.DeviceGroupId, err), false
	}
	members = slices.Clone(group.DeviceIds)
	if members == nil {
		members = []string{}
	}
	slices.Sort(members)
	members = slices.Compact(members)
	raw, _ := json.Marshal(members)
	sum := md5.Sum(raw)
	return hex.EncodeToString(sum[:]), members, "", false
}

// DeviceGroupChanged makes the watches of a device group due, after device-repository announced
// that the group was written or deleted (SNRGY-5132).
func (this *Runtime) DeviceGroupChanged(ctx context.Context, groupId string) error {
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		_, err := tx.DueWatchesOfDeviceGroup(groupId, this.now())
		return err
	})
}

// DeviceChanged makes the watches due whose device group contained a device that
// device-repository announced as deleted or whose rights permissions-v2 changed: the stored group
// keeps the device and therefore announces no change, but a read with the token of the owner no
// longer returns it (SNRGY-5132, SNRGY-3936). A device the last check did not return, e.g. one the
// owner gets the right on again, makes nothing due; the periodic recheck of the watch finds it.
func (this *Runtime) DeviceChanged(ctx context.Context, deviceId string) error {
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		_, err := tx.DueWatchesOfDevice(deviceId, this.now())
		return err
	})
}

var deviceIdPattern = regexp.MustCompile(`urn:infai:ses:device:[0-9a-x-]{36}`)

// hashOf hashes an answer like the watcher worker; deviceids compares only the sorted device ids
func hashOf(hashType string, body []byte) string {
	switch hashType {
	case "sha256":
		sum := sha256.Sum256(body)
		return hex.EncodeToString(sum[:])
	case "deviceids":
		ids := deviceIdPattern.FindAllString(string(body), -1)
		slices.Sort(ids)
		raw, _ := json.Marshal(ids)
		sum := md5.Sum(raw)
		return hex.EncodeToString(sum[:])
	default:
		sum := md5.Sum(body)
		return hex.EncodeToString(sum[:])
	}
}
