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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/auth"
	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/crashbrake"
	"github.com/SENERGY-Platform/automation-engine/pkg/engine"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/modules/compat"
	"github.com/SENERGY-Platform/automation-engine/pkg/script"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/tracing"
	devicerepository "github.com/SENERGY-Platform/device-repository/v3/lib/client"
	dsclient "github.com/SENERGY-Platform/device-selection/v2/pkg/client"
)

// Settings are the configuration values of the former module workers (TASK-29). The parameter
// prefixes are part of the model format and stay those of the workers: "<task type>.".
type Settings struct {
	// nil if not configured
	DeviceRepository   devicerepository.Interface
	DeviceSelection    dsclient.Client
	DeviceSelectionUrl string
	// device-repository the task type device_repository writes its device groups to; empty on a
	// gateway
	DeviceRepositoryUrl string
	FlowEngineUrl       string
	FlowParserUrl       string
	ImportDeployUrl     string
	ServingServiceUrl   string
	// repositories of flows and import types, asked whether used resources changed (SMS-15)
	FlowRepoUrl         string
	ImportRepositoryUrl string

	AnalyticsEnableMultiplePaths  bool
	AnalyticsDevicePathPrefix     string
	AnalyticsGroupPathPrefix      string
	AnalyticsImportPathPrefix     string
	AnalyticsRemoveImportPathRoot bool

	DeviceGroupNamePrefix      string
	DeviceGroupAttributeOrigin string

	InfoAdditionalModuleDataFields bool

	// whether process tasks wait for the gateway by default, for how long, and whether a timeout
	// fails the task instead of completing it (SNRGY-5158)
	WaitForGateway              bool
	WaitForGatewayTimeout       time.Duration
	WaitForGatewayFailOnTimeout bool
}

// Task types of the former module workers (TASK-22 to TASK-26).
const (
	TypeInfo             = "info"
	TypeImport           = "import"
	TypeExport           = "export"
	TypeAnalytics        = "analytics"
	TypeDeviceRepository = "device_repository"
)

// Task is a module task as a handler sees it: the inputs after the templates were rendered.
type Task struct {
	// the job; module ids are "<instance>.<job>", as "<process instance>.<task>" before
	Id             string
	InstanceId     string
	RootInstanceId string
	DeploymentId   string
	ElementId      string
	Namespace      string
	Owner          string
	Inputs         map[string]any
}

// ModuleId is the id of a module the task creates; suffixes tell several apart.
func (this Task) ModuleId(suffix ...string) string {
	return strings.Join(append([]string{this.InstanceId, this.Id}, suffix...), ".")
}

// String reads an input that has to be a string.
func (this Task) String(name string) (string, bool) {
	value, ok := this.Inputs[name].(string)
	return value, ok
}

// Handler implements a module task type. Modules it returns become effects of the task; the
// runtime removes new ones again if the engine cannot apply the result.
type Handler interface {
	Do(ctx context.Context, task Task) (modules []model.Module, outputs map[string]any, err error)
}

// Runtime runs module handlers like the module workers did: string inputs are rendered as
// templates against the variables, prescripts and postscripts run with the script API of the
// worker library, and modules and variable changes become effects of the task (TASK-28).
type Runtime struct {
	store    *store.Store
	settings Settings
	tokens   auth.UserTokenSource
	iot      devicerepository.Interface
	// a client without url if not configured, whose calls fail
	selection dsclient.Client
	scripts   compat.Scripts
	http      *http.Client
	logger    *slog.Logger
	types     map[string]*moduleType
	// health checks per module type (SMS-11)
	checks map[string]Check
	// nil until AddWatcher
	watcher *watcher
	now     func() time.Time
	// the token of the engine, for resources the owner may no longer read
	adminToken auth.TokenSource
	// set by Register
	engine *engine.Engine
	// the controller once AddProcessModules is called
	resources Resources
	// nil while off; see SetCrashBrake
	brake *crashbrake.Brake
	// nil without dependency lists; see SetDependencies
	dependencies Dependencies
	// the cycle of RunResourceChecks; two observations of a resource gone count as such only
	// half a cycle apart, 0 when the checks run only on call
	resourceCycle time.Duration
}

// Dependencies takes the result of the resource check into the dependency lists (DEP-14): the
// resources a check confirmed gone and those it saw there.
type Dependencies interface {
	ResourcesChecked(ctx context.Context, deploymentId string, version int, gone []model.ChangedResource, present []model.ChangedResource) error
}

// SetDependencies lets the resource check mark resources that are gone in the dependency lists.
func (this *Runtime) SetDependencies(dependencies Dependencies) {
	this.dependencies = dependencies
}

// SetCrashBrake records the pre- and postscripts of module tasks as running in the brake (EXPR-03).
func (this *Runtime) SetCrashBrake(brake *crashbrake.Brake) {
	this.brake = brake
}

// SetBlocklist refuses to run pre- and postscripts that ended the engine (EXPR-03).
func (this *Runtime) SetBlocklist(blocklist *script.Blocklist) {
	this.scripts.Blocklist = blocklist
}

// SetAdminToken sets the token of the engine for the check of used resources.
func (this *Runtime) SetAdminToken(token auth.TokenSource) {
	this.adminToken = token
}

// NewRuntime creates the runtime; tokens gives the tokens of owners, e.g. the token exchange.
func NewRuntime(s *store.Store, settings Settings, tokens auth.UserTokenSource, logger *slog.Logger) *Runtime {
	iot := settings.DeviceRepository
	if iot == nil {
		// a read fails with an error, as with an empty url, instead of a nil dereference
		iot = devicerepository.NewClient("", devicerepository.Options{})
	}
	selection := settings.DeviceSelection
	if selection == nil {
		selection = dsclient.NewClient("", dsclient.Options{})
	}
	result := &Runtime{store: s, settings: settings, tokens: tokens, iot: iot, selection: selection, logger: logger, http: &http.Client{Timeout: 30 * time.Second},
		types: map[string]*moduleType{}, checks: map[string]Check{}, now: time.Now, resources: storeResources{s}}
	result.scripts = compat.Scripts{Logger: logger, Tokens: result.token, Iot: iot}
	result.addExternalChecks()
	result.add(TypeInfo, &infoHandler{runtime: result})
	result.add(TypeImport, &importHandler{runtime: result})
	result.add(TypeExport, &exportHandler{runtime: result})
	result.add(TypeAnalytics, &analyticsHandler{runtime: result})
	result.add(TypeDeviceRepository, &deviceGroupHandler{runtime: result})
	return result
}

func (this *Runtime) add(name string, handler Handler) {
	this.types[name] = &moduleType{runtime: this, name: name, handler: handler}
}

// Register makes the module task types available to an engine whose services are configured,
// so that a deploy reports a missing one instead of an incident later.
func (this *Runtime) Register(e *engine.Engine, settings Settings) {
	this.engine = e
	configured := map[string]bool{
		TypeInfo:                   true,
		TypeProcessDeployment:      true,
		TypeProcessDeploymentStart: true,
		TypeWatcher:                this.watcher != nil && settings.DeviceSelectionUrl != "",
		TypeImport:                 settings.ImportDeployUrl != "",
		TypeExport:                 settings.ServingServiceUrl != "",
		TypeAnalytics:              settings.FlowEngineUrl != "" && settings.FlowParserUrl != "" && settings.DeviceRepository != nil,
		TypeDeviceRepository:       settings.DeviceRepositoryUrl != "" && settings.DeviceSelectionUrl != "",
	}
	for name, t := range this.types {
		if configured[name] {
			e.RegisterTaskType(name, t)
		}
	}
}

// token returns a token of a user, the owner of the instance in general
func (this *Runtime) token(userId string) (string, error) {
	if this.tokens == nil {
		return "", fmt.Errorf("no token source for user %v", userId)
	}
	return this.tokens(userId)
}

// existing lists the modules of the root instance of a task with a key and a type; an empty
// type selects every type
func (this *Runtime) existing(ctx context.Context, task Task, key string, moduleType string) (result []model.Module, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		result, err = tx.ModulesOfInstance(task.RootInstanceId, key, moduleType)
		return err
	})
	return result, err
}

type moduleType struct {
	runtime *Runtime
	name    string
	handler Handler
}

func (this *moduleType) Execute(ctx context.Context, task engine.Task) (engine.TaskResult, error) {
	rt := this.runtime
	variables := map[string]any{}
	var lists map[string]bool
	err := rt.store.Tx(ctx, func(tx *store.Tx) error {
		list, err := tx.GetVariables(task.RootInstanceId)
		for _, v := range list {
			variables[v.Name] = v.Value
		}
		if err != nil {
			return err
		}
		lists, err = listParameters(tx, task.RootInstanceId)
		return err
	})
	if err != nil {
		return engine.TaskResult{}, err
	}
	// the worker library fetched its tasks without naming variables, so Camunda handed every
	// variable of the instance to the scripts as inputs, overlaid by the inputs of the task;
	// designs read start parameters that way, e.g. inputs.get("input") for a selection
	instanceVariables := maps.Clone(variables)
	// smart-service-repository kept a multiple selection as the list it was given, Camunda got it
	// as JSON text, which the engine stores (SMS-08); variables.read and templates read the
	// list, e.g. variables.read("meters")[0]
	for name := range lists {
		if text, ok := variables[name].(string); ok {
			var list []any
			if json.Unmarshal([]byte(text), &list) == nil {
				variables[name] = list
			}
		}
	}
	// the order of the worker library: prescripts on the raw inputs, templates against the
	// variables they changed, the handler, postscripts with all outputs
	// a script that ends the process stops the instance at the next start instead of running again;
	// a script can panic out of goja, so the release is deferred
	unit := crashbrake.Unit{Kind: crashbrake.KindInstance, Id: task.InstanceId, Element: task.ElementId, Deployment: task.DeploymentId}
	runScripts := func(prefix string, outputs map[string]any) (map[string]any, map[string]any, error) {
		defer rt.brake.EnterScript(unit, script.JoinParts(prefix, task.Input))()
		return rt.scripts.Run(ctx, task.Owner, prefix, task.Input, outputs, variables, instanceVariables)
	}
	changes, outputs, err := runScripts(compat.PreScriptPrefix, nil)
	if err != nil {
		return engine.TaskResult{}, err
	}
	maps.Copy(variables, changes)
	inputs, err := compat.Render(task.Input, variables)
	if err != nil {
		return engine.TaskResult{}, err
	}
	moduleTask := Task{Id: task.JobId, InstanceId: task.InstanceId, RootInstanceId: task.RootInstanceId, DeploymentId: task.DeploymentId,
		ElementId: task.ElementId, Namespace: task.Namespace, Owner: task.Owner, Inputs: inputs}
	modules, handlerOutputs, err := this.handler.Do(ctx, moduleTask)
	if err != nil {
		// an incident of the instance (TASK-28); the worker library stopped the process instead
		return engine.TaskResult{}, err
	}
	maps.Copy(outputs, handlerOutputs)
	postChanges, outputs, err := runScripts(compat.PostScriptPrefix, outputs)
	if err != nil {
		return engine.TaskResult{}, err
	}
	maps.Copy(changes, postChanges)
	effects := &engine.Effects{Modules: modules}
	if len(changes) > 0 {
		effects.Variables = changes
	}
	if w, ok := this.handler.(gatewayWaiter); ok {
		wait, err := w.waits(ctx, moduleTask, outputs)
		if err != nil {
			return engine.TaskResult{}, err
		}
		if wait {
			// modules and variables now, so that the resource is removed with the instance while
			// the task waits; the done event with the completion, see OnTimeout
			return engine.TaskResult{Output: outputs, Async: true, WaitUntil: rt.now().Add(gatewayPoll), Effects: effects}, nil
		}
	}
	effects.Messages = doneEvent(outputs)
	return engine.TaskResult{Output: outputs, Effects: effects}, nil
}

// doneEvent is the message of a done event, e.g. deployment_done_<id> or permission_done_<group>,
// which arrives once the instance waits for it; nothing sends it otherwise (SMS-04, SMS-05)
func doneEvent(outputs map[string]any) []string {
	if done, ok := outputs["done_event"].(string); ok && done != "" {
		return []string{done}
	}
	return nil
}

// gatewayPoll is how often a task that waits for its gateway checks the acknowledgement
const gatewayPoll = time.Second

// gatewayWaiter is implemented by handlers whose resource can go to a gateway: their task
// completes once the gateway has acknowledged it, so that the user can work with it, unless the
// task input or the configuration says not to wait (SNRGY-5158). Both read the output of the
// task, the one waits from the execution, the other while the task waits.
type gatewayWaiter interface {
	// waits tells whether the task waits for the gateway
	waits(ctx context.Context, task Task, outputs map[string]any) (bool, error)
	// acknowledged tells whether the gateway has acknowledged the resource; an error tells why it
	// could not apply it
	acknowledged(tx *store.Tx, outputs map[string]any) (bool, error)
}

// waitsForGateway reads <prefix>wait_for_gateway; without a value the configuration decides
func (this *Runtime) waitsForGateway(task Task, prefix string) bool {
	if v, ok := task.Inputs[prefix+"wait_for_gateway"]; ok && v != nil && v != "" {
		wait, _ := boolInput(task, prefix+"wait_for_gateway")
		return wait
	}
	return this.settings.WaitForGateway
}

// OnTimeout checks whether the gateway has acknowledged what a waiting task created. The task
// completes when it has; after the configured time without, it completes with a warning or fails
// with an incident, as configured. A resource the gateway could not apply fails the task without
// retries, a new deployment or start would only fail again.
func (this *moduleType) OnTimeout(ctx context.Context, tx *store.Tx, task engine.Task) (*engine.TaskResult, error) {
	w, ok := this.handler.(gatewayWaiter)
	if !ok || task.WaitingSince.IsZero() {
		// an execution that ran past its timeout, as before: a failed attempt
		return nil, nil
	}
	rt := this.runtime
	done, err := w.acknowledged(tx, task.Output)
	if err != nil {
		return nil, &engine.Failed{Err: &engine.PermanentError{Message: err.Error()}}
	}
	if !done {
		waited := rt.now().Sub(task.WaitingSince)
		if waited < rt.settings.WaitForGatewayTimeout {
			return &engine.TaskResult{Async: true, WaitUntil: rt.now().Add(gatewayPoll)}, nil
		}
		message := fmt.Sprintf("the gateway did not acknowledge within %v", rt.settings.WaitForGatewayTimeout)
		if rt.settings.WaitForGatewayFailOnTimeout {
			return nil, &engine.Failed{Err: &engine.PermanentError{Message: message}}
		}
		rt.logger.WarnContext(ctx, message+", the task completes without", "task_type", this.name, "instance_id", task.InstanceId, "element_id", task.ElementId)
	}
	return &engine.TaskResult{Effects: &engine.Effects{Messages: doneEvent(task.Output)}}, nil
}

// listParameters names the start fields of the instance's process that take a multiple
// selection as text, those whose value is a list stored as JSON text
func listParameters(tx *store.Tx, instanceId string) (map[string]bool, error) {
	inst, err := tx.GetInstance(instanceId, false)
	if err != nil {
		return nil, err
	}
	version, err := tx.GetDeploymentVersion(inst.DeploymentId, inst.DeploymentVersion)
	if errors.Is(err, model.ErrNotFound) {
		// without its version nothing tells the fields apart; the variables stay as stored
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	proc, _, err := bpmn.Parse(version.Xml)
	if err != nil {
		return nil, err
	}
	result := map[string]bool{}
	for _, e := range proc.Ordered() {
		for _, field := range e.FormFields {
			if field.Type == "string" && field.Properties["multiple"] == "true" {
				result[field.Id] = true
			}
		}
	}
	return result, nil
}

// Undo removes the resources of modules a result created that the engine could not apply.
// Modules that existed before stay: a handler that updated one by its key would otherwise
// remove a resource that is still in use.
func (this *moduleType) Undo(ctx context.Context, task engine.Task, effects *engine.Effects, reason error) {
	rt := this.runtime
	for _, m := range effects.Modules {
		var exists bool
		err := rt.store.Tx(ctx, func(tx *store.Tx) error {
			_, err := tx.GetModule(m.Id)
			exists = err == nil
			if errors.Is(err, model.ErrNotFound) {
				err = nil
			}
			return err
		})
		if err != nil || exists || m.DeleteInfo == nil {
			continue
		}
		if m.DeleteInfo.Resource != nil {
			ref := *m.DeleteInfo.Resource
			err = rt.resources.RemoveResource(ctx, ref)
		} else if m.DeleteInfo.Url != "" {
			err = Delete(ctx, rt.http, rt.tokens, *m.DeleteInfo)
		}
		if err != nil {
			rt.logger.WarnContext(ctx, "unable to undo a module", "task_type", this.name, "module_id", m.Id, "reason", reason, "error", err)
		}
	}
}

// moduleData reads the input <prefix>module_data, a JSON object; anything else gives an empty
// object, as with the workers
func moduleData(task Task, prefix string) map[string]any {
	result := map[string]any{}
	if raw, ok := task.String(prefix + "module_data"); ok {
		if json.Unmarshal([]byte(raw), &result) != nil {
			return map[string]any{}
		}
	}
	return result
}

// moduleUpdateVersion counts updates of a module by its key, as the workers did
const moduleUpdateVersion = "module_update_version"

func setModuleUpdateVersion(m *model.Module) {
	version, _ := m.Data[moduleUpdateVersion].(float64)
	m.Data[moduleUpdateVersion] = version + 1
}

// request sends a request to a platform service with the token of the owner; with result, a
// JSON answer is decoded
func (this *Runtime) request(ctx context.Context, client *http.Client, method string, target string, owner string, userIdHeader bool, body any, result any) error {
	token, err := this.token(owner)
	if err != nil {
		return err
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", token)
	if userIdHeader {
		req.Header.Set("X-UserId", owner)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err = tracing.Inject(ctx, req); err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &statusError{method: method, target: target, status: resp.StatusCode, body: strings.TrimSpace(string(raw))}
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

type statusError struct {
	method, target string
	status         int
	body           string
}

func (this *statusError) Error() string {
	return fmt.Sprintf("%v %v: unexpected status %v: %v", this.method, this.target, this.status, this.body)
}
