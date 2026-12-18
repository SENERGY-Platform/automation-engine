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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/commons"
	"github.com/SENERGY-Platform/automation-engine/pkg/fogsync"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/models/go/models"
	"github.com/google/uuid"
)

const (
	TypeProcessDeployment      = "process_deployment"
	TypeProcessDeploymentStart = "process_deployment_start"
)

// Processes is the part of the engine API the process modules use, with the owner's token.
type Processes interface {
	GetModel(ctx context.Context, token string, namespace string, id string) (model.Model, error)
	GetModelVersion(ctx context.Context, token string, namespace string, id string, version int) (model.ModelVersion, error)
	CreateDeployment(ctx context.Context, token string, namespace string, input model.DeploymentInput) (model.Deployment, error)
	PutDeployment(ctx context.Context, token string, namespace string, id string, input model.DeploymentInput) (model.Deployment, error)
	StartInstance(ctx context.Context, token string, namespace string, input model.StartInstanceInput) (model.Instance, error)
	// the gateways the user may read (SYNC-12)
	ListNetworks(ctx context.Context, token string) ([]model.Network, error)
	// removes the deployments and instances these modules create (SMS-06)
	Resources
}

// Namespaces gives the referenced namespaces of the namespace of an instance (NS-08).
type Namespaces interface {
	Get(name string) (model.Namespace, bool)
}

// AddProcessModules registers process_deployment (TASK-20) and process_deployment_start (TASK-21).
func (this *Runtime) AddProcessModules(processes Processes, namespaces Namespaces) {
	p := &processModules{runtime: this, processes: processes, namespaces: namespaces}
	this.resources = processes
	this.add(TypeProcessDeployment, &deployHandler{p})
	this.add(TypeProcessDeploymentStart, &startHandler{p})
	this.AddCheck(TypeProcessDeployment, p.checkDeployment)
	this.AddCheck(TypeProcessDeploymentStart, p.checkInstance)
}

type processModules struct {
	runtime    *Runtime
	processes  Processes
	namespaces Namespaces
}

// input reads a task input; values that are not strings are given as JSON, like the worker did
func input(task Task, name string) (string, bool) {
	v, ok := task.Inputs[name]
	if !ok || v == nil {
		return "", false
	}
	if s, ok := v.(string); ok {
		return s, true
	}
	raw, _ := json.Marshal(v)
	return string(raw), true
}

func boolInput(task Task, name string) (value bool, given bool) {
	v, ok := task.Inputs[name]
	if !ok {
		return false, false
	}
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		return b == "true", true
	}
	return false, false
}

// context of a task: owner, token, root instance and target namespace
type processTask struct {
	owner     string
	token     string
	root      store.Instance
	namespace string
}

func (this *processModules) begin(ctx context.Context, task Task, requested string) (result processTask, err error) {
	err = this.runtime.store.Tx(ctx, func(tx *store.Tx) error {
		result.root, err = tx.GetInstance(task.RootInstanceId, false)
		return err
	})
	if err != nil {
		return result, err
	}
	result.owner = result.root.Owner
	ns, _ := this.namespaces.Get(result.root.Namespace)
	result.namespace = requested
	if result.namespace == "" && len(ns.ReferencedNamespaces) > 0 {
		result.namespace = ns.ReferencedNamespaces[0]
	}
	if result.namespace == "" || !slices.Contains(ns.ReferencedNamespaces, result.namespace) {
		return result, fmt.Errorf("namespace %v may not create resources in namespace %q (NS-08)", result.root.Namespace, result.namespace)
	}
	if result.token, err = this.runtime.token(result.owner); err != nil {
		return result, fmt.Errorf("token of %v: %w", result.owner, err)
	}
	return result, nil
}

type deployHandler struct {
	*processModules
}

const deployPrefix = TypeProcessDeployment + "."

// Do deploys a process like the process deployment worker, internally instead of over the
// prepared deployment of process-deployment (TASK-20). With a key, an existing deployment of
// the instance is updated instead, e.g. by a maintenance procedure.
func (this *deployHandler) Do(ctx context.Context, task Task) (modules []model.Module, outputs map[string]any, err error) {
	namespace, _ := input(task, deployPrefix+"namespace")
	p, err := this.begin(ctx, task, namespace)
	if err != nil {
		return nil, nil, err
	}
	modelId, _ := input(task, deployPrefix+"process_model_id")
	if modelId == "" {
		return nil, nil, fmt.Errorf("missing process model id")
	}
	m, err := this.processes.GetModel(ctx, p.token, p.namespace, modelId)
	if err != nil {
		return nil, nil, err
	}
	version, err := this.processes.GetModelVersion(ctx, p.token, p.namespace, modelId, m.Version)
	if err != nil {
		return nil, nil, err
	}
	proc, _, err := bpmn.Parse(version.Xml)
	if err != nil {
		return nil, nil, err
	}
	deployment := model.DeploymentInput{ModelId: modelId, Name: m.Name, Source: "smart_service", ManagedBy: p.root.Id,
		Selections: map[string]model.Selection{}, Parameters: map[string]model.ElementParameters{}}
	if name, ok := input(task, deployPrefix+"name"); ok && name != "" {
		deployment.Name = name
	}
	handling := model.IncidentHandling{Restart: false, Notify: true}
	if v, ok := boolInput(task, deployPrefix+"on_incident.restart"); ok {
		handling.Restart = v
	}
	if v, ok := boolInput(task, deployPrefix+"on_incident.notify"); ok {
		handling.Notify = v
	}
	deployment.IncidentHandling = &handling
	if err = this.elementInputs(task, proc, &deployment); err != nil {
		return nil, nil, err
	}
	runtimeDevices, err := devicesInput(task)
	if err != nil {
		return nil, nil, err
	}

	moduleData := map[string]any{}
	if raw, ok := input(task, deployPrefix+"module_data"); ok {
		// invalid JSON is ignored, as by the worker
		_ = json.Unmarshal([]byte(raw), &moduleData)
	}
	key, hasKey := input(task, deployPrefix+"key")
	moduleId := task.ModuleId()
	var result model.Deployment
	existing := ""
	if hasKey && key != "" {
		existingModules, err := this.runtime.existing(ctx, task, key, TypeProcessDeployment)
		if err != nil {
			return nil, nil, err
		}
		if len(existingModules) > 0 {
			existing, _ = existingModules[0].Data["process_deployment_id"].(string)
			if existing != "" {
				moduleId = existingModules[0].Id
				for k, v := range existingModules[0].Data {
					if _, set := moduleData[k]; !set {
						moduleData[k] = v
					}
				}
			}
		}
	}
	// the deployment of the key, read before the gateway choice, which keeps its gateway
	var current *model.Deployment
	if existing != "" {
		if current, err = this.deploymentOf(ctx, existing); err != nil {
			return nil, nil, err
		}
	}
	if prefer, ok := boolInput(task, deployPrefix+"prefer_fog_deployment"); ok && prefer {
		if target, _ := this.namespaces.Get(p.namespace); target.CloudOnly {
			// a preference, not a demand: the deployment stays in the cloud (NS-10)
			this.runtime.logger.InfoContext(ctx, "a process deployment stays in the cloud, its namespace runs only there", "namespace", p.namespace)
		} else {
			currentNetwork := ""
			if current != nil {
				currentNetwork = current.NetworkId
			}
			if deployment.NetworkId, err = this.gatewayFor(ctx, p.token, deployment.Selections, runtimeDevices, currentNetwork); err != nil {
				return nil, nil, err
			}
		}
	}
	if existing != "" {
		putId, replaced, err := this.replacementOf(ctx, p, existing, current, deployment.NetworkId)
		if err != nil {
			return nil, nil, err
		}
		strategy, _ := input(task, deployPrefix+"update_strategy")
		if strategy == "" {
			strategy = string(model.UpdateRestart)
		}
		// the controller reads the strategy only when the id exists, so a replacement is created
		// without it on the first run and updated with it on a retry
		deployment.UpdateStrategy = model.UpdateStrategy(strategy)
		if result, err = this.processes.PutDeployment(ctx, p.token, p.namespace, putId, deployment); err != nil {
			return nil, nil, err
		}
		if replaced {
			if err = this.processes.RemoveResource(ctx, model.ResourceRef{Kind: model.ResourceDeployment, Namespace: p.namespace, Id: existing}); err != nil {
				return nil, nil, fmt.Errorf("remove deployment %v after its replacement %v: %w", existing, putId, err)
			}
		}
	} else if result, err = this.processes.CreateDeployment(ctx, p.token, p.namespace, deployment); err != nil {
		return nil, nil, err
	}
	moduleData["process_deployment_id"] = result.Id
	moduleData["process_deployment_name"] = result.Name
	keys := []string{}
	if hasKey && key != "" {
		keys = []string{key}
	}
	// the deployment is complete now; the runtime delivers the done event as soon as the
	// instance waits for it (SMS-04)
	done := "deployment_done_" + result.Id
	modules = []model.Module{{Id: moduleId, ModuleType: TypeProcessDeployment, Data: moduleData, Keys: keys,
		DeleteInfo: &model.ModuleDeleteInfo{UserId: p.owner, Resource: &model.ResourceRef{Kind: model.ResourceDeployment, Namespace: p.namespace, Id: result.Id}}}}
	return modules, map[string]any{"process_deployment_id": result.Id, "done_event": done, "is_fog_deployment": result.NetworkId != "", "fog_hub": result.NetworkId}, nil
}

// waits for a deployment on a gateway, see gatewayWaiter
func (this *deployHandler) waits(_ context.Context, task Task, outputs map[string]any) (bool, error) {
	if fog, _ := outputs["is_fog_deployment"].(bool); !fog {
		return false, nil
	}
	return this.runtime.waitsForGateway(task, deployPrefix), nil
}

// acknowledged once the gateway applied the current version of the deployment; a deployment
// the cloud no longer desires there, e.g. deleted meanwhile, has nothing to wait for
func (this *deployHandler) acknowledged(tx *store.Tx, outputs map[string]any) (bool, error) {
	id, _ := outputs["process_deployment_id"].(string)
	network, _ := outputs["fog_hub"].(string)
	d, found, err := tx.GetDesired(network, fogsync.ResourceDeployment, id)
	if err != nil || !found || d.Deleted {
		return true, err
	}
	if d.AppliedVersion < d.Version {
		return false, nil
	}
	if d.Error != "" {
		return false, fmt.Errorf("deployment %v failed on gateway %v: %v", id, network, d.Error)
	}
	return true, nil
}

// replacementNamespace derives the ids of replacement deployments
var replacementNamespace = uuid.MustParse("f40a301c-b1db-4f63-8fac-a3beee7cdd11")

// replacementId is the id of the deployment that replaces existing on the network networkId. It is
// derived, so that a retry puts the same deployment, and differs from every earlier id, so that a
// deleted id is never put again.
func replacementId(existing string, networkId string) string {
	return uuid.NewSHA1(replacementNamespace, []byte(existing+"/"+networkId)).String()
}

// deploymentOf reads a deployment of the engine; nil if it does not exist
func (this *deployHandler) deploymentOf(ctx context.Context, id string) (*model.Deployment, error) {
	var result model.Deployment
	err := this.runtime.store.Tx(ctx, func(tx *store.Tx) (err error) {
		result, err = tx.GetDeployment(id, false)
		return err
	})
	if errors.Is(err, model.ErrNotFound) {
		return nil, nil
	}
	return &result, err
}

// replacementOf gives the id to put the deployment of a key under and whether existing is removed
// after: a network cannot change, so one on another network is replaced, except in another or a
// cloud-only namespace or when switched off, where the controller's refusal is kept rather than a
// replacement that runs; a missing one gets the derived id too, since a deleted id has its rights
// queued for removal.
func (this *deployHandler) replacementOf(ctx context.Context, p processTask, existing string, current *model.Deployment, networkId string) (id string, remove bool, err error) {
	if current == nil {
		id = replacementId(existing, networkId)
		this.runtime.logger.InfoContext(ctx, "the process deployment of a key no longer exists and is put under a new id",
			"old_deployment_id", existing, "new_deployment_id", id)
		return id, false, nil
	}
	if current.NetworkId == networkId {
		return existing, false, nil
	}
	if target, _ := this.namespaces.Get(p.namespace); target.CloudOnly || current.Disabled || current.Namespace != p.namespace {
		return existing, false, nil
	}
	id = replacementId(existing, networkId)
	this.runtime.logger.InfoContext(ctx, "a process deployment moves to another network and is replaced",
		"old_deployment_id", existing, "old_network_id", current.NetworkId, "new_deployment_id", id, "new_network_id", networkId)
	return id, true, nil
}

// devicesInput reads the devices a process finds only at runtime, e.g. targets of commands whose
// payload a script builds, as a JSON list of device ids (SNRGY-5060). Invalid JSON is an error:
// ignored, it would put the process on a gateway that does not carry these devices.
func devicesInput(task Task) ([]string, error) {
	raw, ok := input(task, deployPrefix+"devices")
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil, fmt.Errorf("%vdevices must be a JSON list of device ids: %w", deployPrefix, err)
	}
	return slices.DeleteFunc(ids, func(id string) bool { return id == "" }), nil
}

// gatewayFor chooses the first gateway that carries every selected device, with the devices of
// selected groups, as smart-service-module-worker-process did, and the devices the process finds
// at runtime (SNRGY-5060); without devices, with imports or without such gateway the deployment
// stays in the cloud (TASK-20, DEP-09); so does one with analytics events, whose operators the
// gateway cannot read (SNRGY-5113). The current gateway of the deployment comes first, so that a
// gateway listed before it does not move a deployment it still fits (SNRGY-5137).
func (this *processModules) gatewayFor(ctx context.Context, token string, selections map[string]model.Selection, runtimeDevices []string, current string) (string, error) {
	selected := slices.Clone(runtimeDevices)
	for _, s := range selections {
		if s.ImportId != "" || s.PipelineId != "" {
			return "", nil
		}
		if s.DeviceId != "" {
			selected = append(selected, s.DeviceId)
		}
		if s.ConnectionDeviceId != "" {
			// the gateway must carry the device to see its connection (SNRGY-5151)
			selected = append(selected, s.ConnectionDeviceId)
		}
		if s.DeviceGroupId != "" {
			group, err, _ := this.runtime.iot.ReadDeviceGroup(ctx, s.DeviceGroupId, token, false)
			if err != nil {
				return "", err
			}
			selected = append(selected, group.DeviceIds...)
		}
	}
	if len(selected) == 0 {
		this.runtime.logger.WarnContext(ctx, "a process deployment without devices stays in the cloud")
		return "", nil
	}
	networks, err := this.processes.ListNetworks(ctx, token)
	if err != nil {
		return "", err
	}
	if i := slices.IndexFunc(networks, func(n model.Network) bool { return current != "" && n.Id == current }); i > 0 {
		networks = slices.Concat(networks[i:i+1], networks[:i], networks[i+1:])
	}
	for _, network := range networks {
		if !network.Compatible {
			continue
		}
		hub, err, code := this.runtime.iot.ReadHub(ctx, network.Id, token, models.Read)
		if code == http.StatusNotFound || code == http.StatusForbidden {
			continue
		}
		if err != nil {
			return "", err
		}
		carries := true
		for _, id := range selected {
			pure, _ := commons.SplitModifier(id)
			if !slices.Contains(hub.DeviceIds, pure) && !slices.Contains(hub.DeviceIds, id) {
				carries = false
				break
			}
		}
		if carries {
			return network.Id, nil
		}
	}
	return "", nil
}

// elementInputs reads the selections and overrides per element (TASK-20). An element whose
// selection came from filter_ids is marked, so that the deploy checks the pair for the order of
// the flow engine when it cannot read the pipeline (SNRGY-2174).
func (this *deployHandler) elementInputs(task Task, proc *bpmn.Process, deployment *model.DeploymentInput) error {
	for _, e := range proc.Ordered() {
		prefix := deployPrefix + e.Id + "."
		if raw, ok := input(task, prefix+"selection"); ok {
			selection, filterIds, err := selectionOf(raw)
			if err != nil {
				return fmt.Errorf("%vselection: %w", prefix, err)
			}
			if filterIds {
				deployment.FilterIdElements = append(deployment.FilterIdElements, e.Id)
			}
			deployment.Selections[e.Id] = selection
		}
		params := model.ElementParameters{}
		for _, m := range e.Inputs {
			if value, ok := input(task, prefix+"parameter."+m.Name); ok {
				if keep, err := keepsModel(prefix+"parameter."+m.Name, value, m.Value.Text); err != nil {
					return err
				} else if keep {
					continue
				}
				if params.Inputs == nil {
					params.Inputs = map[string]string{}
				}
				params.Inputs[m.Name] = value
			}
		}
		for name := range task.Inputs {
			if variable, ok := strings.CutPrefix(name, prefix+"variables."); ok {
				value, _ := input(task, name)
				if params.Variables == nil {
					params.Variables = map[string]string{}
				}
				params.Variables[variable] = value
			}
		}
		if value, ok := input(task, prefix+"time"); ok && e.Timer != nil {
			if keep, err := keepsModel(prefix+"time", value, e.Timer.Value); err != nil {
				return err
			} else if !keep {
				params.Timer = value
			}
		}
		if e.Type == bpmn.StartEvent {
			for _, field := range e.FormFields {
				if value, ok := input(task, deployPrefix+"start_parameter.default."+field.Id); ok {
					if params.Defaults == nil {
						params.Defaults = map[string]string{}
					}
					params.Defaults[field.Id] = value
				}
			}
		}
		if len(params.Inputs) > 0 || len(params.Variables) > 0 || params.Timer != "" || len(params.Defaults) > 0 {
			deployment.Parameters[e.Id] = params
		}
	}
	return nil
}

// keepsModel reports whether a value is the JUEL expression the model has at that place. Designs
// pass such an expression, e.g. "${timer}", for the process to evaluate at runtime, as Camunda
// did with what process-deployment inserted. The engine converts the expressions of the model at
// deploy, so the model keeps its own, as in the deploy dialog; a parameter is a value and cannot
// carry a different expression, which is rejected rather than taken as text.
func keepsModel(name string, value string, original string) (bool, error) {
	if !strings.Contains(value, "${") && !strings.Contains(value, "#{") {
		return false, nil
	}
	if strings.TrimSpace(value) == strings.TrimSpace(original) {
		return true, nil
	}
	return false, fmt.Errorf("%v: the expression %q is not the one of the model; a deploy parameter is a value", name, value)
}

// selectionOf converts the iot option of smart services into a device selection. The output of
// an analytics operator is given as {"pipeline_id": ..., "operator_id": ...}, as the designer
// writes it, or as generic_event_source of the iot option with filter_type operatorId and
// filter_ids "<pipeline id>:<operator id>", as smart-service-module-worker-process read it
// (SNRGY-5113). The connection state of a device is given as {"connection_device_id": "<id>"}
// or as {"device_connection": <iot option>}, the form the designer writes for the connection
// state of an iot field: the option names the device in device_selection.device_id; its service,
// path and characteristic are ignored, as the connection belongs to the device, and a form field
// whose user picked a value of a service still names the device (SNRGY-5151). filterIds tells
// that pipeline and operator came from filter_ids, whose order a caller may check (SNRGY-2174).
func selectionOf(raw string) (result model.Selection, filterIds bool, err error) {
	var option struct {
		PipelineId         string `json:"pipeline_id"`
		OperatorId         string `json:"operator_id"`
		ConnectionDeviceId string `json:"connection_device_id"`
		DeviceConnection   *struct {
			DeviceSelection *struct {
				DeviceId string `json:"device_id"`
			} `json:"device_selection"`
		} `json:"device_connection"`
		DeviceSelection *struct {
			DeviceId         string  `json:"device_id"`
			ServiceId        *string `json:"service_id"`
			Path             *string `json:"path"`
			CharacteristicId *string `json:"characteristic_id"`
		} `json:"device_selection"`
		DeviceGroupSelection *struct {
			Id string `json:"id"`
		} `json:"device_group_selection"`
		ImportSelection *struct {
			Id               string  `json:"id"`
			Path             *string `json:"path"`
			CharacteristicId *string `json:"characteristic_id"`
		} `json:"import_selection"`
		GenericEventSource *struct {
			FilterType string `json:"filter_type"`
			FilterIds  string `json:"filter_ids"`
			Path       string `json:"path"`
		} `json:"generic_event_source"`
	}
	if err = json.Unmarshal([]byte(raw), &option); err != nil {
		return result, false, err
	}
	path := func(p *string, characteristic *string) *model.SelectedPath {
		if p == nil {
			return nil
		}
		result := &model.SelectedPath{Path: *p}
		if characteristic != nil {
			result.CharacteristicId = *characteristic
		}
		return result
	}
	switch {
	case option.DeviceSelection != nil:
		result.DeviceId = option.DeviceSelection.DeviceId
		if option.DeviceSelection.ServiceId != nil {
			result.ServiceId = *option.DeviceSelection.ServiceId
		}
		result.Path = path(option.DeviceSelection.Path, option.DeviceSelection.CharacteristicId)
	case option.DeviceGroupSelection != nil:
		result.DeviceGroupId = option.DeviceGroupSelection.Id
	case option.ImportSelection != nil:
		result.ImportId = option.ImportSelection.Id
		result.Path = path(option.ImportSelection.Path, option.ImportSelection.CharacteristicId)
	case option.PipelineId != "" || option.OperatorId != "":
		if option.PipelineId == "" || option.OperatorId == "" {
			return result, false, fmt.Errorf("an analytics operator needs pipeline_id and operator_id")
		}
		result.PipelineId, result.OperatorId = option.PipelineId, option.OperatorId
	case option.ConnectionDeviceId != "":
		result.ConnectionDeviceId = option.ConnectionDeviceId
	case option.DeviceConnection != nil:
		selected := option.DeviceConnection.DeviceSelection
		if selected == nil || selected.DeviceId == "" {
			return result, false, fmt.Errorf("a device connection needs the device of an iot option, device_selection.device_id")
		}
		result.ConnectionDeviceId = selected.DeviceId
	case option.GenericEventSource != nil:
		source := option.GenericEventSource
		if !strings.EqualFold(source.FilterType, "operatorId") {
			return result, false, fmt.Errorf("generic event sources are supported only with filter_type operatorId")
		}
		// "<pipeline id>:<operator id>"; the pipeline request of analytics-flow-engine has the
		// opposite order, which the deploy checks for
		pipelineId, operatorId, ok := strings.Cut(source.FilterIds, ":")
		if !ok || pipelineId == "" || operatorId == "" {
			return result, false, fmt.Errorf("filter_ids of a generic event source must be <pipeline id>:<operator id>")
		}
		if source.Path != "" {
			// the old event-worker read the value at the path; the engine hands the whole output
			// of the operator to the condition, which reads the field it needs
			return result, false, fmt.Errorf("a generic event source takes no path; the event is the whole output of the operator")
		}
		result.PipelineId, result.OperatorId, filterIds = pipelineId, operatorId, true
	default:
		return result, false, fmt.Errorf("no device, device group, import, analytics operator or device connection selected; a device connection is {\"connection_device_id\": ...} or {\"device_connection\": <iot option>}")
	}
	return result, filterIds, nil
}

type startHandler struct {
	*processModules
}

const startPrefix = TypeProcessDeploymentStart + "."

// Do starts an instance of a deployment, normally one the instance deployed before (TASK-21).
func (this *startHandler) Do(ctx context.Context, task Task) (modules []model.Module, outputs map[string]any, err error) {
	deploymentId, _ := input(task, startPrefix+"process_deployment_id")
	if deploymentId == "" {
		return nil, nil, fmt.Errorf("missing process_deployment_id")
	}
	namespace := ""
	err = this.runtime.store.Tx(ctx, func(tx *store.Tx) error {
		deployed, err := tx.ModulesOfInstance(task.RootInstanceId, "", TypeProcessDeployment)
		for _, m := range deployed {
			if m.Data["process_deployment_id"] == deploymentId && m.DeleteInfo != nil && m.DeleteInfo.Resource != nil {
				namespace = m.DeleteInfo.Resource.Namespace
			}
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	p, err := this.begin(ctx, task, namespace)
	if err != nil {
		return nil, nil, err
	}
	variables := map[string]any{}
	for name, value := range task.Inputs {
		if variable, ok := strings.CutPrefix(name, startPrefix+"input."); ok {
			if s, ok := value.(string); ok {
				var parsed any
				if json.Unmarshal([]byte(s), &parsed) == nil {
					value = parsed
				}
			}
			variables[variable] = value
		}
	}
	inst, err := this.processes.StartInstance(ctx, p.token, p.namespace, model.StartInstanceInput{DeploymentId: deploymentId, Variables: variables})
	if err != nil {
		return nil, nil, err
	}
	// the instance id serves as business key of the former engine wrapper
	data := map[string]any{"process_instance_id": inst.Id, "business_key": inst.Id}
	modules = []model.Module{{Id: task.ModuleId(), ModuleType: TypeProcessDeploymentStart, Data: data, Keys: []string{},
		DeleteInfo: &model.ModuleDeleteInfo{UserId: p.owner, Resource: &model.ResourceRef{Kind: model.ResourceInstance, Namespace: p.namespace, Id: inst.Id}}}}
	return modules, map[string]any{"process_instance_id": inst.Id, "business_key": inst.Id}, nil
}

// waits for a start on a gateway, see gatewayWaiter
func (this *startHandler) waits(ctx context.Context, task Task, outputs map[string]any) (wait bool, err error) {
	if !this.runtime.waitsForGateway(task, startPrefix) {
		return false, nil
	}
	id, _ := outputs["process_instance_id"].(string)
	err = this.runtime.store.Tx(ctx, func(tx *store.Tx) error {
		inst, err := tx.GetInstance(id, false)
		wait = err == nil && inst.NetworkId != ""
		return ignoreNotFound(err)
	})
	return wait, err
}

// acknowledged once the gateway has started the instance; the user can work with it from then on,
// before the cloud learns that it runs. A start the gateway refused ends the instance with an
// incident and is forgotten (SNRGY-3689), as is the start of an instance the gateway reported as
// ended; an instance that is gone has nothing to wait for.
func (this *startHandler) acknowledged(tx *store.Tx, outputs map[string]any) (bool, error) {
	id, _ := outputs["process_instance_id"].(string)
	inst, err := tx.GetInstance(id, false)
	if err != nil {
		return true, ignoreNotFound(err)
	}
	d, found, err := tx.GetDesired(inst.NetworkId, fogsync.ResourceInstance, id)
	if err != nil {
		return false, err
	}
	switch {
	case !found && inst.State == model.StateIncident:
		return false, fmt.Errorf("instance %v on gateway %v ended with an incident: %v", id, inst.NetworkId, inst.EndReason)
	case !found:
		return true, nil
	case d.AppliedVersion < d.Version:
		return false, nil
	case d.Error != "":
		return false, fmt.Errorf("instance %v did not start on gateway %v: %v", id, inst.NetworkId, d.Error)
	}
	return true, nil
}

func ignoreNotFound(err error) error {
	if errors.Is(err, model.ErrNotFound) {
		return nil
	}
	return err
}

// checkDeployment reports a deployment that no longer exists
func (this *processModules) checkDeployment(ctx context.Context, m model.Module) (string, error) {
	return this.checkResource(ctx, m, func(tx *store.Tx, ref model.ResourceRef) (string, error) {
		_, err := tx.GetDeployment(ref.Id, false)
		if errors.Is(err, model.ErrNotFound) {
			return fmt.Sprintf("deployment %v not found", ref.Id), nil
		}
		return "", err
	})
}

// checkInstance reports a started instance that ended other than completed
func (this *processModules) checkInstance(ctx context.Context, m model.Module) (string, error) {
	return this.checkResource(ctx, m, func(tx *store.Tx, ref model.ResourceRef) (string, error) {
		inst, err := tx.GetInstance(ref.Id, false)
		if errors.Is(err, model.ErrNotFound) {
			return fmt.Sprintf("instance %v not found", ref.Id), nil
		}
		if err != nil {
			return "", err
		}
		if inst.State == model.StateIncident || inst.State == model.StateTerminated {
			return fmt.Sprintf("instance %v is %v: %v", ref.Id, inst.State, inst.EndReason), nil
		}
		return "", nil
	})
}

func (this *processModules) checkResource(ctx context.Context, m model.Module, check func(tx *store.Tx, ref model.ResourceRef) (string, error)) (problem string, err error) {
	if m.DeleteInfo == nil || m.DeleteInfo.Resource == nil {
		return "module names no resource", nil
	}
	err = this.runtime.store.Tx(ctx, func(tx *store.Tx) error {
		problem, err = check(tx, *m.DeleteInfo.Resource)
		return err
	})
	return problem, err
}
