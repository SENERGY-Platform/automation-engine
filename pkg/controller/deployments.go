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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/migrate/rewrite"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/prepare"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/timer"
	"github.com/SENERGY-Platform/service-commons/pkg/jwt"
	"github.com/google/uuid"
)

// resolvedDeployment is the BPMN a deployment input refers to, validated for the namespace
type resolvedDeployment struct {
	xml          string
	svg          string
	name         string
	modelId      string
	modelVersion int
	// what was converted from the format of Camunda 7 or the old designer
	conversion model.ConversionReport
}

// resolve takes the BPMN from a model version or from the input, converts it where it is in
// the format of Camunda 7 or the old designer (MIG-04) and validates it; a model that does not
// pass, or has parts the conversion cannot rewrite, is rejected naming the elements (BPMN-18)
func (this *Controller) resolve(ctx context.Context, tx *store.Tx, user jwt.Token, ns model.Namespace, input model.DeploymentInput) (result resolvedDeployment, err error) {
	result, err = this.source(ctx, tx, user, ns, input.ModelId, input.ModelVersion, input.Xml, input.Svg)
	if err != nil {
		return result, err
	}
	checked, err := rewrite.Check(result.xml, this.engine.Rules(ns))
	if err != nil {
		return result, model.ValidationFailed([]model.Issue{{Message: err.Error()}})
	}
	issues := append(checked.Issues, prepare.ValidateSelections(checked.Process, input.Selections)...)
	issues = append(issues, prepare.ValidatePayloads(checked.Process)...)
	if len(issues) > 0 {
		return result, model.ValidationFailed(issues)
	}
	result.xml, result.conversion = checked.Xml, checked.Report
	result.name = firstNonEmpty(input.Name, result.name, checked.Process.Name, checked.Process.Id)
	return result, nil
}

// conversionOf is the conversion for an answer; nil if there was nothing to convert
func conversionOf(report model.ConversionReport) *model.ConversionReport {
	if report.Empty() {
		return nil
	}
	return &report
}

// source reads the BPMN of a model version or takes the given BPMN
func (this *Controller) source(ctx context.Context, tx *store.Tx, user jwt.Token, ns model.Namespace, modelId string, modelVersion int, xml string, svg string) (result resolvedDeployment, err error) {
	input := model.DeploymentInput{ModelId: modelId, ModelVersion: modelVersion, Xml: xml, Svg: svg}
	switch {
	case input.ModelId != "":
		m, err := tx.GetModel(input.ModelId, false)
		if err != nil {
			return result, err
		}
		if err = inNamespace(m.Namespace, ns.Name, KindModel, m.Id); err != nil {
			return result, err
		}
		// deploying needs the execute right on the model, as process-deployment checks today (MOD-02)
		if err = this.check(ctx, user, ns.Name, KindModel, m.Id, m.Owner, Execute); err != nil {
			return result, err
		}
		version := input.ModelVersion
		if version == 0 {
			version = m.Version
		}
		v, err := tx.GetModelVersion(m.Id, version)
		if err != nil {
			return result, err
		}
		result = resolvedDeployment{xml: v.Xml, svg: v.Svg, name: m.Name, modelId: m.Id, modelVersion: v.Version}
		if input.Xml != "" {
			// the content of the model in another form, e.g. rewritten for this engine (MIG-04);
			// the deployment keeps its reference to the model
			result.xml = input.Xml
			if input.Svg != "" {
				result.svg = input.Svg
			}
		}
	case input.Xml != "":
		result = resolvedDeployment{xml: withDiagram(input.Xml), svg: input.Svg}
	default:
		return result, model.BadRequest("model_id or xml is required")
	}
	result.svg = withSvg(result.xml, result.svg)
	return result, nil
}

func (this *Controller) CreateDeployment(ctx context.Context, token string, namespace string, input model.DeploymentInput) (model.Deployment, error) {
	return this.createDeployment(ctx, token, namespace, uuid.NewString(), input)
}

// checkRetention rejects a retention above the limits of namespace, platform and owner (HIST-04)
func (this *Controller) checkRetention(tx *store.Tx, namespace string, deploymentOwner string, days int) error {
	if days < 0 {
		return model.BadRequest("retention_days must not be negative")
	}
	if days == 0 {
		return nil
	}
	maximum, err := this.engine.MaxRetention(tx, namespace, deploymentOwner)
	if err != nil {
		return err
	}
	if maximum > 0 && days > maximum {
		return model.BadRequest("retention_days %v exceeds the limit of %v days", days, maximum)
	}
	return nil
}

func sameSelections(a, b map[string]model.Selection) bool {
	return sameAsJson(a, b)
}

// sameParameters compares deploy parameters by effect: nil and empty maps are equal, and an
// element without any parameter is the same as no entry for it
func sameParameters(a, b map[string]model.ElementParameters) bool {
	effective := func(p map[string]model.ElementParameters) map[string]model.ElementParameters {
		result := map[string]model.ElementParameters{}
		for id, params := range p {
			if len(params.Inputs) > 0 || len(params.Variables) > 0 || params.Timer != "" || len(params.Defaults) > 0 {
				result[id] = params
			}
		}
		return result
	}
	return sameAsJson(effective(a), effective(b))
}

// sameAsJson compares values as they are stored: nil and empty maps are equal, and numbers
// compare by value whatever their Go type
func sameAsJson[T any](a, b map[string]T) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return reflect.DeepEqual(a, b)
	}
	var na, nb any
	if json.Unmarshal(ra, &na) != nil || json.Unmarshal(rb, &nb) != nil {
		return reflect.DeepEqual(a, b)
	}
	return reflect.DeepEqual(na, nb)
}

// unchanged reports whether an update would change nothing, so that repeating it is harmless.
// Every field of the input is considered:
//   - counted: name, description, model id and version, xml, svg if given (one the engine drew
//     for a deployment without one is no change of its own), incident
//     handling (nil is the namespace default), retention, selections, parameters, and source if
//     given (an empty source keeps the stored one);
//   - not counted: update_strategy (how a change is applied, not a change), owner and network
//     id (an update must not change them and is refused if it tries), managed_by (set by the
//     engine at creation only), filter_id_elements (how the selections were given, which are
//     compared as corrected).
func unchanged(d model.Deployment, current model.DeploymentVersion, resolved resolvedDeployment, input model.DeploymentInput, handling model.IncidentHandling) bool {
	return current.Xml == resolved.xml && (strings.TrimSpace(input.Svg) == "" || current.Svg == resolved.svg) && d.Name == resolved.name && d.Description == input.Description &&
		d.ModelId == resolved.modelId && d.ModelVersion == resolved.modelVersion && current.IncidentHandling == handling &&
		d.RetentionDays == input.RetentionDays && (input.Source == "" || input.Source == d.Source) &&
		sameSelections(current.Selections, input.Selections) && sameParameters(current.Parameters, input.Parameters)
}

func incidentHandling(ns model.Namespace, input *model.IncidentHandling) model.IncidentHandling {
	if input != nil {
		return *input
	}
	return ns.IncidentHandling
}

func (this *Controller) createDeployment(ctx context.Context, token string, namespace string, id string, input model.DeploymentInput) (result model.Deployment, err error) {
	user, ns, err := this.begin(token, namespace)
	if err != nil {
		return result, err
	}
	if err = ns.CheckGateway(input.NetworkId); err != nil {
		return result, err
	}
	var deploymentOwner string
	if input.NetworkId != "" {
		if err = this.checkNetwork(ctx, user, input.NetworkId, Administrate); err != nil {
			return result, err
		}
		// a deployment of a gateway belongs to the owner of the network, not to the deploying user (FOG-11)
		if deploymentOwner, err = this.networkOwner(ctx, token, input.NetworkId, input.Owner); err != nil {
			return result, err
		}
		// before the deployment exists, so that a failure leaves nothing the user cannot see
		if err = this.grant(ctx, user, ns, KindDeployment, id, deploymentOwner); err != nil {
			return result, err
		}
	} else if deploymentOwner, err = owner(user, input.Owner); err != nil {
		return result, err
	}
	plan, err := this.planSelections(ctx, user, ns, input, model.Deployment{Id: id, Namespace: ns.Name, Owner: deploymentOwner, NetworkId: input.NetworkId}, 1)
	if err != nil {
		return result, err
	}
	input.Selections = plan.selections
	// read outside the transaction, as the descriptions (DEP-13)
	selected := this.readSelected(ctx, deploymentOwner, input.Selections)
	var conversion model.ConversionReport
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		resolved, err := this.resolve(ctx, tx, user, ns, input)
		if err != nil {
			return err
		}
		conversion = resolved.conversion
		if err = this.checkRetention(tx, namespace, deploymentOwner, input.RetentionDays); err != nil {
			return err
		}
		now := time.Now().UTC()
		result = model.Deployment{
			Id: id, Namespace: ns.Name, Name: resolved.name, Description: input.Description, Owner: deploymentOwner,
			ModelId: resolved.modelId, ModelVersion: resolved.modelVersion, Version: 1, Source: input.Source, RetentionDays: input.RetentionDays,
			ManagedBy: input.ManagedBy, NetworkId: input.NetworkId, CreatedAt: now, UpdatedAt: now,
		}
		if err = tx.InsertDeployment(result); err != nil {
			return err
		}
		version := model.DeploymentVersion{
			DeploymentId: id, Version: 1, ModelVersion: resolved.modelVersion, Xml: resolved.xml, Svg: resolved.svg,
			IncidentHandling: incidentHandling(ns, input.IncidentHandling), Selections: input.Selections, Parameters: input.Parameters, CreatedAt: now,
		}
		if err = tx.InsertDeploymentVersion(version); err != nil {
			return err
		}
		if len(plan.descriptions) > 0 || len(plan.groups) > 0 {
			if err = tx.ReplaceEventDescriptions(id, 1, plan.descriptions, plan.groups, now); err != nil {
				return err
			}
		}
		if err = this.writeDependencies(tx, result, 1, selected, false, now); err != nil {
			return err
		}
		if result.DefectiveSince, err = defectiveSince(tx, id); err != nil {
			return err
		}
		if result.NetworkId != "" {
			// runs on the gateway, not here
			return this.desireDeployment(tx, result)
		}
		// deployment, version, event descriptions and start events are written in one transaction (DEP-03)
		return this.engine.ActivateVersion(tx, id, 1)
	})
	if err == nil && result.NetworkId != "" {
		this.networks.Wake()
	}
	if err == nil {
		result.Conversion = conversionOf(conversion)
	}
	return result, err
}

// PutDeployment creates a deployment with the given id or updates it. An update with the same
// BPMN and metadata as the current version changes nothing, so that repeating it is harmless.
func (this *Controller) PutDeployment(ctx context.Context, token string, namespace string, id string, input model.DeploymentInput) (result model.Deployment, err error) {
	if err = validId(id); err != nil {
		return result, err
	}
	user, ns, err := this.begin(token, namespace)
	if err != nil {
		return result, err
	}
	var existing model.Deployment
	err = this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		existing, err = tx.GetDeployment(id, false)
		return err
	})
	if err != nil && !isNotFound(err) {
		return result, err
	}
	if err == nil && input.NetworkId != "" && input.NetworkId != existing.NetworkId {
		return result, model.BadRequest("the network of a deployment cannot change")
	}
	// a gateway deployment from before the namespace became cloud only keeps running, but is
	// not updated; a new deployment is checked by createDeployment
	if err == nil && existing.Namespace == namespace {
		if checkErr := ns.CheckGateway(existing.NetworkId); checkErr != nil {
			return result, checkErr
		}
	}
	if err == nil && existing.NetworkId != "" {
		if err = this.checkNetwork(ctx, user, existing.NetworkId, Administrate); err != nil {
			return result, err
		}
	}
	var plan eventPlan
	if err == nil && existing.Namespace == namespace {
		if plan, err = this.planSelections(ctx, user, ns, input, existing, existing.Version+1); err != nil {
			return result, err
		}
		// corrected before the comparison, so that repeating an update with the same swapped
		// filter_ids changes nothing (SNRGY-2174)
		input.Selections = plan.selections
	}
	var selected selectedRead
	if err == nil && existing.Namespace == namespace {
		selected = this.readSelected(ctx, existing.Owner, input.Selections)
	}
	created := false
	var conversion model.ConversionReport
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		result, err = tx.GetDeployment(id, true)
		if isNotFound(err) {
			created = true
			return nil
		}
		if err != nil {
			return err
		}
		if err = inNamespace(result.Namespace, namespace, KindDeployment, id); err != nil {
			// the id is taken in another namespace
			return model.Conflict("deployment id %v is already used", id)
		}
		if err = this.checkResource(ctx, user, namespace, KindDeployment, id, result.Owner, result.NetworkId, Write); err != nil {
			return err
		}
		if input.Owner != "" && input.Owner != result.Owner {
			return model.BadRequest("the owner cannot be changed by an update")
		}
		resolved, err := this.resolve(ctx, tx, user, ns, input)
		if err != nil {
			return err
		}
		conversion = resolved.conversion
		if err = this.checkRetention(tx, namespace, result.Owner, input.RetentionDays); err != nil {
			return err
		}
		current, err := tx.GetDeploymentVersion(id, result.Version)
		if err != nil {
			return err
		}
		handling := incidentHandling(ns, input.IncidentHandling)
		if unchanged(result, current, resolved, input, handling) {
			return nil
		}
		if !input.UpdateStrategy.Valid() {
			return model.BadRequest("update_strategy must be one of stop, drain or restart")
		}
		now := time.Now().UTC()
		result.Version++
		result.Name = resolved.name
		result.Description = input.Description
		result.ModelId = resolved.modelId
		result.ModelVersion = resolved.modelVersion
		result.ModelDeleted = false
		result.Source = firstNonEmpty(input.Source, result.Source)
		result.RetentionDays = input.RetentionDays
		result.UpdatedAt = now
		// an update ends a restart loop, the user has acted (INC-04)
		result.FaultySince = nil
		if err = tx.UpdateDeployment(result); err != nil {
			return err
		}
		if err = this.engine.ResetRestarts(tx, id); err != nil {
			return err
		}
		err = tx.InsertDeploymentVersion(model.DeploymentVersion{
			DeploymentId: id, Version: result.Version, ModelVersion: resolved.modelVersion, Xml: resolved.xml, Svg: resolved.svg,
			UpdateStrategy: input.UpdateStrategy, IncidentHandling: handling, Selections: input.Selections, Parameters: input.Parameters, CreatedAt: now,
		})
		if err != nil {
			return err
		}
		for i := range plan.descriptions {
			plan.descriptions[i].Version = result.Version
		}
		if err = tx.ReplaceEventDescriptions(id, result.Version, plan.descriptions, plan.groups, now); err != nil {
			return err
		}
		// before the update is applied, so that restarts see the mark of the new version (DEP-14)
		if err = this.writeDependencies(tx, result, result.Version, selected, false, now); err != nil {
			return err
		}
		if result.DefectiveSince, err = defectiveSince(tx, id); err != nil {
			return err
		}
		if result.NetworkId != "" {
			return this.desireDeployment(tx, result)
		}
		if err = this.engine.ActivateVersion(tx, id, result.Version); err != nil {
			return err
		}
		return this.engine.ApplyUpdate(tx, id, input.UpdateStrategy)
	})
	if err == nil && result.NetworkId != "" {
		this.networks.Wake()
	}
	if err == nil && created {
		return this.createDeployment(ctx, token, namespace, id, input)
	}
	if err == nil {
		result.Conversion = conversionOf(conversion)
	}
	return result, err
}

// UpdateDeploymentModel updates a deployment to the newest version of its model, when its user
// decides to, instead of following every save of the model (SNRGY-5180). The new version keeps
// what the deployment set: name, description, source, retention, incident handling, and the
// selections and parameters the elements of the new model version can still take. A timer the
// model leaves empty gets the time the deployed BPMN has for it, as the deploy dialog of the
// web-ui wrote it there; a time of the model wins. The update goes through PutDeployment, which
// checks the rights and validates the result, so that a validation error names the elements; a
// deployment on the newest version already is returned unchanged.
func (this *Controller) UpdateDeploymentModel(ctx context.Context, token string, namespace string, id string, input model.ModelUpdateInput) (result model.Deployment, err error) {
	strategy := input.UpdateStrategy
	if strategy == "" {
		strategy = model.UpdateRestart
	}
	if !strategy.Valid() {
		return result, model.BadRequest("update_strategy must be one of stop, drain or restart")
	}
	_, ns, err := this.begin(token, namespace)
	if err != nil {
		return result, err
	}
	var update model.DeploymentInput
	latest := false
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		if result, err = this.readDeployment(ctx, tx, token, namespace, id, Read, false); err != nil {
			return err
		}
		if result.ModelId == "" {
			return model.BadRequest("deployment %v was not deployed from a model; deploy it again from its model", id)
		}
		m, err := tx.GetModel(result.ModelId, false)
		if result.ModelDeleted || isNotFound(err) {
			return model.BadRequest("the model %v of deployment %v was deleted; deploy it again from a model", result.ModelId, id)
		}
		if err != nil {
			return err
		}
		if result.ModelVersion >= m.Version {
			latest = true
			return nil
		}
		current, err := tx.GetDeploymentVersion(id, result.Version)
		if err != nil {
			return err
		}
		newest, err := tx.GetModelVersion(m.Id, m.Version)
		if err != nil {
			return err
		}
		handling := current.IncidentHandling
		update = model.DeploymentInput{
			Name: result.Name, Description: result.Description, ModelId: m.Id, ModelVersion: newest.Version, Source: result.Source,
			RetentionDays: result.RetentionDays, IncidentHandling: &handling, NetworkId: result.NetworkId, UpdateStrategy: strategy,
			Selections: current.Selections, Parameters: current.Parameters,
		}
		xml, carried := carryOverTimers(newest.Xml, current.Xml)
		if carried {
			// the content of the model with the times of the deployment; source() keeps the reference
			update.Xml = xml
		}
		// the elements as resolve() reads them; a model it cannot read is reported by
		// PutDeployment, after the rights on the model are checked
		if checked, err := rewrite.Check(xml, this.engine.Rules(ns)); err == nil {
			update.Selections, update.Parameters = keptSettings(checked.Process, current.Selections, current.Parameters)
		}
		return nil
	})
	if err != nil || latest {
		return result, err
	}
	return this.PutDeployment(ctx, token, namespace, id, update)
}

// carryOverTimers fills the timers that xml leaves empty with the literal time the deployed BPMN
// has for the same element; carried reports whether one was filled
func carryOverTimers(xml string, deployed string) (result string, carried bool) {
	process, _, err := bpmn.Parse(deployed)
	if err != nil {
		return xml, false
	}
	filled, _, err := bpmn.FillEmptyTimers(xml, func(elementId string) (timer.Kind, string) {
		e := process.Element(elementId)
		if e == nil || e.Timer == nil || e.Timer.Expression || e.Timer.Value == "" {
			return "", ""
		}
		carried = true
		return e.Timer.Kind, e.Timer.Value
	})
	if err != nil || !carried {
		return xml, false
	}
	return filled, true
}

// keptSettings are the selections and parameters of a deployment that the elements of process
// can still take: those of an element the model no longer has go, as do a selection of an
// element that no longer takes one, and inputs, variables, a timer and form field defaults the
// element no longer has. Otherwise the update would be rejected for something the user cannot
// change through it.
func keptSettings(process *bpmn.Process, selections map[string]model.Selection, parameters map[string]model.ElementParameters) (map[string]model.Selection, map[string]model.ElementParameters) {
	keptSelections := map[string]model.Selection{}
	for elementId, s := range selections {
		if e := process.Element(elementId); e != nil && (e.IsDeviceCommand() || e.IsDeviceEvent() || e.IsDeviceConnection()) {
			keptSelections[elementId] = s
		}
	}
	keptParameters := map[string]model.ElementParameters{}
	for elementId, params := range parameters {
		e := process.Element(elementId)
		if e == nil {
			continue
		}
		var kept model.ElementParameters
		for name, value := range params.Inputs {
			if slices.ContainsFunc(e.Inputs, func(m bpmn.Mapping) bool { return m.Name == name }) {
				if kept.Inputs == nil {
					kept.Inputs = map[string]string{}
				}
				kept.Inputs[name] = value
			}
		}
		if e.IsDeviceEvent() {
			kept.Variables = params.Variables
		}
		if e.Timer != nil {
			kept.Timer = params.Timer
		}
		for field, value := range params.Defaults {
			if slices.ContainsFunc(e.FormFields, func(f bpmn.FormField) bool { return f.Id == field }) {
				if kept.Defaults == nil {
					kept.Defaults = map[string]string{}
				}
				kept.Defaults[field] = value
			}
		}
		if len(kept.Inputs) > 0 || len(kept.Variables) > 0 || kept.Timer != "" || len(kept.Defaults) > 0 {
			keptParameters[elementId] = kept
		}
	}
	return keptSelections, keptParameters
}

func (this *Controller) readDeployment(ctx context.Context, tx *store.Tx, token string, namespace string, id string, right Right, lock bool) (model.Deployment, error) {
	user, _, err := this.begin(token, namespace)
	if err != nil {
		return model.Deployment{}, err
	}
	d, err := tx.GetDeployment(id, lock)
	if err != nil {
		return d, err
	}
	if err = inNamespace(d.Namespace, namespace, KindDeployment, id); err != nil {
		return d, err
	}
	return d, this.checkResource(ctx, user, namespace, KindDeployment, id, d.Owner, d.NetworkId, right)
}

func (this *Controller) GetDeployment(ctx context.Context, token string, namespace string, id string) (result model.Deployment, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		if result, err = this.readDeployment(ctx, tx, token, namespace, id, Read, false); err != nil {
			return err
		}
		deployments := []model.Deployment{result}
		if err = withLatestModelVersions(tx, deployments); err != nil {
			return err
		}
		if err = withDefects(tx, deployments); err != nil {
			return err
		}
		result = deployments[0]
		return nil
	})
	return result, err
}

// withLatestModelVersions sets the newest version of the referenced model on deployments, with
// one query for all of them; a deployment whose model is gone keeps 0 (SNRGY-5180)
func withLatestModelVersions(tx *store.Tx, deployments []model.Deployment) error {
	var ids []string
	seen := map[string]bool{}
	for _, d := range deployments {
		if d.ModelId != "" && !seen[d.ModelId] {
			seen[d.ModelId] = true
			ids = append(ids, d.ModelId)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	versions, err := tx.ModelVersions(ids)
	if err != nil {
		return err
	}
	for i := range deployments {
		deployments[i].ModelLatestVersion = versions[deployments[i].ModelId]
	}
	return nil
}

func (this *Controller) ListDeployments(ctx context.Context, token string, namespace string, options model.DeploymentListOptions) (result model.Page[model.Deployment], err error) {
	user, _, err := this.begin(token, namespace)
	if err != nil {
		return result, err
	}
	access, err := this.access(ctx, user, namespace, KindDeployment, Read)
	if err != nil {
		return result, err
	}
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		if result, err = tx.ListDeployments(namespace, options, access); err != nil {
			return err
		}
		if err = withLatestModelVersions(tx, result.Items); err != nil {
			return err
		}
		return withDefects(tx, result.Items)
	})
	return result, err
}

// DeleteDeployment removes all versions with instances, history, incidents and start events
// in one transaction (DEP-11).
func (this *Controller) DeleteDeployment(ctx context.Context, token string, namespace string, id string) error {
	err := this.store.Tx(ctx, func(tx *store.Tx) error {
		d, err := this.readDeployment(ctx, tx, token, namespace, id, Administrate, true)
		if err != nil {
			return err
		}
		if d.NetworkId != "" {
			user, _, err := this.begin(token, namespace)
			if err != nil {
				return err
			}
			if err = this.checkNetwork(ctx, user, d.NetworkId, Administrate); err != nil {
				return err
			}
			if err = this.desireDeletedDeployment(tx, d); err != nil {
				return err
			}
		}
		return tx.DeleteDeployment(id)
	})
	if err == nil {
		this.wake()
	}
	return err
}

func (this *Controller) ListDeploymentVersions(ctx context.Context, token string, namespace string, id string, options model.PageOptions) (result model.Page[model.DeploymentVersion], err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		if _, err := this.readDeployment(ctx, tx, token, namespace, id, Read, false); err != nil {
			return err
		}
		result, err = tx.ListDeploymentVersions(id, options)
		return err
	})
	return result, err
}

func (this *Controller) GetDeploymentVersion(ctx context.Context, token string, namespace string, id string, version int) (result model.DeploymentVersion, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		if _, err := this.readDeployment(ctx, tx, token, namespace, id, Read, false); err != nil {
			return err
		}
		if result, err = tx.GetDeploymentVersion(id, version); err != nil {
			return err
		}
		return this.addResources(tx, &result)
	})
	return result, err
}

// DeploymentVersions lists the versions of the deployments ids the caller may read: with current
// the current version of each, otherwise every version kept. They follow the order of ids, newest
// first per deployment; an id the caller may not read is left out, as is a repeated id. limit and
// offset select a window of that order before the content is read, a limit of 0 means all; total
// counts the whole order. The rights are read once and checked in the query, so the versions of
// a list cost one transaction instead of one per version with a check each.
func (this *Controller) DeploymentVersions(ctx context.Context, token string, namespace string, ids []string, current bool, limit int, offset int) (result []model.DeploymentVersion, total int, err error) {
	user, _, err := this.begin(token, namespace)
	if err != nil {
		return nil, 0, err
	}
	access, err := this.access(ctx, user, namespace, KindDeployment, Read)
	if err != nil {
		return nil, 0, err
	}
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		numbers, err := tx.DeploymentVersionNumbers(namespace, ids, current, access)
		if err != nil {
			return err
		}
		var refs []store.VersionRef
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			for _, version := range numbers[id] {
				refs = append(refs, store.VersionRef{Id: id, Version: version})
			}
		}
		total = len(refs)
		end := len(refs)
		if limit > 0 {
			end = min(offset+limit, len(refs))
		}
		refs = refs[min(max(offset, 0), end):end]
		versions, err := tx.GetDeploymentVersions(refs)
		if err != nil {
			return err
		}
		result = make([]model.DeploymentVersion, 0, len(refs))
		checks := map[string]map[int]store.ResourceCheck{}
		for _, ref := range refs {
			v, ok := versions[ref]
			if !ok {
				continue
			}
			if err = this.addResourcesWith(tx, &v, checks); err != nil {
				return err
			}
			result = append(result, v)
		}
		return nil
	})
	return result, total, err
}

// GetDeploymentSource returns the model version a version of a deployment was created from, as
// it was saved, before the conversion for the engine. Reading the deployment is enough: whoever
// sees a release sees what it was made of, as with the copy smart-service-repository kept.
// ErrNotFound if the version names no model or the model version is gone.
func (this *Controller) GetDeploymentSource(ctx context.Context, token string, namespace string, id string, version int) (result model.ModelVersion, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		d, err := this.readDeployment(ctx, tx, token, namespace, id, Read, false)
		if err != nil {
			return err
		}
		v, err := tx.GetDeploymentVersion(id, version)
		if err != nil {
			return err
		}
		if d.ModelId == "" || v.ModelVersion == 0 {
			return model.NotFound("version %v of deployment %v names no model", version, id)
		}
		result, err = tx.GetModelVersion(d.ModelId, v.ModelVersion)
		return err
	})
	return result, err
}

func (this *Controller) GetStartParameters(ctx context.Context, token string, namespace string, deploymentId string) (result []model.StartParameter, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		d, err := this.readDeployment(ctx, tx, token, namespace, deploymentId, Read, false)
		if err != nil {
			return err
		}
		v, err := tx.GetDeploymentVersion(d.Id, d.Version)
		if err != nil {
			return err
		}
		process, _, err := bpmn.Parse(v.Xml)
		if err != nil {
			return err
		}
		bpmn.ApplyParameters(process, v.Parameters)
		result = bpmn.StartParameters(process.NoneStartEvent())
		return nil
	})
	return result, err
}

// RecomputeEvents derives the event descriptions again, e.g. after a device group changed
// (DEP-08): of the current version and of every older version that still has descriptions for
// instances running on it (DEP-04), each from its own model and selections. A gateway gets
// those of its current version with its deployment; older ones it keeps as it got them. Device
// groups and devices are read without cache, and those the owner may no longer read are left
// out (SNRGY-3936).
func (this *Controller) RecomputeEvents(ctx context.Context, deploymentId string) error {
	if this.describer == nil {
		return nil
	}
	var deployment model.Deployment
	var versions []int
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if deployment, err = tx.GetDeployment(deploymentId, false); err != nil {
			return err
		}
		if deployment.NetworkId == "" {
			if versions, err = tx.DescribedVersions(deploymentId); err != nil {
				return err
			}
		}
		if !slices.Contains(versions, deployment.Version) {
			versions = append(versions, deployment.Version)
		}
		return nil
	})
	if err != nil {
		return ignoreNotFound(err)
	}
	var errs []error
	for _, version := range versions {
		errs = append(errs, this.recomputeVersion(ctx, deployment, version))
	}
	return errors.Join(errs...)
}

// recomputeVersion derives the event descriptions of a version again. Two replicas may do so for
// the same version at once, e.g. for a change of a group and of a device; the ticket taken before
// the reads keeps the descriptions of an earlier read from being stored over those of a later one
// (SNRGY-3936).
func (this *Controller) recomputeVersion(ctx context.Context, deployment model.Deployment, number int) error {
	var version model.DeploymentVersion
	var ticket int64
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if ticket, err = tx.DescribeTicket(); err != nil {
			return err
		}
		version, err = tx.GetDeploymentVersion(deployment.Id, number)
		return err
	})
	if err != nil {
		return ignoreNotFound(err)
	}
	process, _, err := bpmn.Parse(version.Xml)
	if err != nil {
		return err
	}
	bpmn.ApplyParameters(process, version.Parameters)
	// after a change: past the cache, leaving out what the owner may no longer use (SNRGY-3936)
	describer := this.describer.Again()
	if deployment.NetworkId != "" {
		describer = describer.Local()
	}
	descriptions, groups, err := describer.Describe(ctx, deployment, version.Version, process, version.Selections)
	if err != nil {
		return err
	}
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		current, err := tx.GetDeployment(deployment.Id, true)
		if err != nil {
			return ignoreNotFound(err)
		}
		if number != current.Version {
			// an older version keeps descriptions only while instances run on it; once the
			// cleanup removed them, nothing waits for them any more
			described, err := tx.DescribedVersions(deployment.Id)
			if err != nil || !slices.Contains(described, number) {
				return err
			}
		}
		written, err := tx.ReplaceEventDescriptionsOf(deployment.Id, number, ticket, descriptions, groups, time.Now())
		if err != nil || !written {
			return ignoreNotFound(err)
		}
		if current.NetworkId != "" && this.networks != nil && number == current.Version {
			// a gateway gets changed descriptions with its deployment (SYNC-06)
			return this.desireDeployment(tx, current)
		}
		return nil
	})
}

// RecomputeDeviceGroup recomputes the deployments whose events depend on a device group.
func (this *Controller) RecomputeDeviceGroup(ctx context.Context, groupId string) error {
	var ids []string
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		ids, err = tx.DeploymentsOfDeviceGroup(groupId)
		return err
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, this.RecomputeEvents(ctx, id))
	}
	return errors.Join(errs...)
}

func ignoreNotFound(err error) error {
	if isNotFound(err) {
		return nil
	}
	return err
}

// ListEventDescriptions lists the event descriptions of the current version of a deployment;
// those of older versions serve instances still running on them (DEP-04).
func (this *Controller) ListEventDescriptions(ctx context.Context, token string, namespace string, deploymentId string) (result []model.EventDescription, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		d, err := this.readDeployment(ctx, tx, token, namespace, deploymentId, Read, false)
		if err != nil {
			return err
		}
		result, err = tx.ListEventDescriptions(deploymentId, d.Version)
		return err
	})
	return result, err
}

// SetDeploymentDisabled switches a deployment off or on (DEP-12). Off stops its running
// instances; while it is off, starts through the API are refused and schedules, timer and
// message starts are skipped. Updates keep the state. Deployments of gateways cannot be
// switched off, as with the engine wrapper.
func (this *Controller) SetDeploymentDisabled(ctx context.Context, token string, namespace string, id string, input model.DisabledInput) (result model.Deployment, err error) {
	var running []string
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		result, err = this.readDeployment(ctx, tx, token, namespace, id, Write, true)
		if err != nil {
			return err
		}
		if result.NetworkId != "" {
			return model.BadRequest("deployments of gateways cannot be switched off")
		}
		if err = tx.SetDeploymentDisabled(id, input.Disabled); err != nil {
			return err
		}
		result.Disabled = input.Disabled
		if !input.Disabled {
			// enabled by its user, also out of a quarantine of the crash brake (EXPR-03), which kept
			// no due start timers; they are computed again then
			lifted, err := this.engine.LiftQuarantine(tx, id)
			if err != nil || !lifted {
				return err
			}
			return this.engine.ActivateVersion(tx, id, result.Version)
		}
		instances, err := tx.ListInstances(namespace, model.InstanceListOptions{DeploymentId: id, State: "running", PageOptions: model.PageOptions{Limit: 100000}}, store.Access{Admin: true})
		for _, inst := range instances.Items {
			running = append(running, inst.Id)
		}
		return err
	})
	if err != nil {
		return result, err
	}
	var errs []error
	for _, instanceId := range running {
		if err := this.engine.StopInstance(ctx, instanceId, "deployment disabled"); err != nil && !errors.Is(err, model.ErrConflict) {
			errs = append(errs, err)
		}
	}
	return result, errors.Join(errs...)
}
