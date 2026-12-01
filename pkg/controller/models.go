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
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/migrate/rewrite"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/service-commons/pkg/jwt"
	"github.com/google/uuid"
)

func (this *Controller) Validate(ctx context.Context, token string, namespace string, xml string) ([]model.Issue, error) {
	_, ns, err := this.begin(token, namespace)
	if err != nil {
		return nil, err
	}
	checked, err := rewrite.Check(xml, this.engine.Rules(ns))
	if err != nil {
		return nil, model.ValidationFailed([]model.Issue{{Message: err.Error()}})
	}
	return append(checked.Issues, checked.Hints()...), nil
}

// Convert rewrites a model written for Camunda 7 and validates the result against the rules of
// the namespace, without storing it (MIG-04).
func (this *Controller) Convert(ctx context.Context, token string, namespace string, xml string) (model.Conversion, error) {
	_, ns, err := this.begin(token, namespace)
	if err != nil {
		return model.Conversion{}, err
	}
	result, report, err := rewrite.Rewrite(xml)
	if err != nil {
		return model.Conversion{}, model.ValidationFailed([]model.Issue{{Message: err.Error()}})
	}
	conversion := model.Conversion{Xml: result, Rewritten: nonNil(report.Rewritten), Check: nonNil(report.Check), Unsupported: nonNil(report.Unsupported), Issues: []model.Issue{}}
	if _, issues, err := bpmn.ParseAndValidate(result, this.engine.Rules(ns)); err == nil && issues != nil {
		conversion.Issues = issues
	}
	return conversion, nil
}

func nonNil(issues []model.Issue) []model.Issue {
	if issues == nil {
		return []model.Issue{}
	}
	return issues
}

// modelIssues validates a model on save as it would be deployed, converted where it is in the
// format of Camunda 7 or the old designer, which a hint then says; issues are hints as well,
// the model is stored anyway and unchanged (MOD-04, MIG-04)
func (this *Controller) modelIssues(ns model.Namespace, xml string) (processName string, issues []model.Issue, err error) {
	if strings.TrimSpace(xml) == "" {
		return "", nil, model.BadRequest("xml is required")
	}
	checked, err := rewrite.Check(xml, this.engine.Rules(ns))
	if err != nil {
		// unreadable XML is rejected even on save
		return "", nil, model.ValidationFailed([]model.Issue{{Message: err.Error()}})
	}
	return firstNonEmpty(checked.Process.Name, checked.Process.Id), append(checked.Issues, checked.Hints()...), nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// withDiagram adds a diagram to a model a client sent without one, so that the designer can
// show it; anything else stays as sent
func withDiagram(xml string) string {
	if result, added, err := bpmn.WithDiagram(xml); err == nil && added {
		return result
	}
	return xml
}

// withSvg returns the SVG a client sent, or one drawn from the diagram of the model when it sent
// none, so that lists and exports show a picture of every model
func withSvg(xml string, svg string) string {
	if strings.TrimSpace(svg) != "" {
		return svg
	}
	if result, ok := bpmn.RenderSvg(xml); ok {
		return result
	}
	return svg
}

func (this *Controller) CreateModel(ctx context.Context, token string, namespace string, input model.ModelInput) (result model.Model, err error) {
	user, ns, err := this.begin(token, namespace)
	if err != nil {
		return result, err
	}
	return this.createModel(ctx, user, ns, uuid.NewString(), input)
}

// PutModel creates a model with the given id or updates it, as smart-service-repository did with
// designs (SNRGY-5035). An id that a model the caller cannot see or a deployment of another user
// carries is refused with a conflict, so that nobody takes over the releases of others
// (SNRGY-4993).
func (this *Controller) PutModel(ctx context.Context, token string, namespace string, id string, input model.ModelInput) (result model.Model, err error) {
	if err = validId(id); err != nil {
		return result, err
	}
	user, ns, err := this.begin(token, namespace)
	if err != nil {
		return result, err
	}
	var existing model.Model
	err = this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		existing, err = tx.GetModel(id, false)
		return err
	})
	if err != nil && !isNotFound(err) {
		return result, err
	}
	if err == nil {
		if existing.Namespace != namespace || this.check(ctx, user, namespace, KindModel, id, existing.Owner, Read) != nil {
			return result, model.Conflict("model id %v is already used", id)
		}
		return this.UpdateModel(ctx, token, namespace, id, input)
	}
	return this.createModel(ctx, user, ns, id, input)
}

func (this *Controller) createModel(ctx context.Context, user jwt.Token, ns model.Namespace, id string, input model.ModelInput) (result model.Model, err error) {
	modelOwner, err := owner(user, input.Owner)
	if err != nil {
		return result, err
	}
	input.Xml = withDiagram(input.Xml)
	input.Svg = withSvg(input.Xml, input.Svg)
	processName, issues, err := this.modelIssues(ns, input.Xml)
	if err != nil {
		return result, err
	}
	now := time.Now().UTC()
	result = model.Model{
		Id: id, Namespace: ns.Name, Name: firstNonEmpty(input.Name, processName), Description: input.Description,
		Owner: modelOwner, Version: 1, CreatedAt: now, UpdatedAt: now, Issues: issues,
	}
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		others, err := tx.DeploymentsOfOthers(id, modelOwner)
		if err != nil {
			return err
		}
		if others > 0 {
			return model.Conflict("model id %v is already used by deployments of another user", id)
		}
		if err := tx.InsertModel(result); err != nil {
			return err
		}
		return tx.InsertModelVersion(model.ModelVersion{ModelId: result.Id, Version: 1, Xml: input.Xml, Svg: input.Svg, CreatedAt: now, Issues: issues})
	})
	return result, err
}

func (this *Controller) UpdateModel(ctx context.Context, token string, namespace string, id string, input model.ModelInput) (result model.Model, err error) {
	user, ns, err := this.begin(token, namespace)
	if err != nil {
		return result, err
	}
	input.Xml = withDiagram(input.Xml)
	input.Svg = withSvg(input.Xml, input.Svg)
	processName, issues, err := this.modelIssues(ns, input.Xml)
	if err != nil {
		return result, err
	}
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		result, err = tx.GetModel(id, true)
		if err != nil {
			return err
		}
		if err = inNamespace(result.Namespace, namespace, KindModel, id); err != nil {
			return err
		}
		if err = this.check(ctx, user, namespace, KindModel, id, result.Owner, Write); err != nil {
			return err
		}
		if input.Owner != "" && input.Owner != result.Owner {
			return model.BadRequest("the owner cannot be changed by an update")
		}
		now := time.Now().UTC()
		result.Version++
		result.Name = firstNonEmpty(input.Name, processName)
		result.Description = input.Description
		result.UpdatedAt = now
		result.Issues = issues
		if err = tx.UpdateModel(result); err != nil {
			return err
		}
		return tx.InsertModelVersion(model.ModelVersion{ModelId: id, Version: result.Version, Xml: input.Xml, Svg: input.Svg, CreatedAt: now, Issues: issues})
	})
	return result, err
}

// readModel loads a model with its latest issues after checking a right
func (this *Controller) readModel(ctx context.Context, tx *store.Tx, token string, namespace string, id string, right Right, lock bool) (model.Model, error) {
	user, _, err := this.begin(token, namespace)
	if err != nil {
		return model.Model{}, err
	}
	m, err := tx.GetModel(id, lock)
	if err != nil {
		return m, err
	}
	if err = inNamespace(m.Namespace, namespace, KindModel, id); err != nil {
		return m, err
	}
	if err = this.check(ctx, user, namespace, KindModel, id, m.Owner, right); err != nil {
		return m, err
	}
	latest, err := tx.GetModelVersion(id, m.Version)
	if err != nil {
		return m, err
	}
	m.Issues = latest.Issues
	return m, nil
}

func (this *Controller) GetModel(ctx context.Context, token string, namespace string, id string) (result model.Model, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		result, err = this.readModel(ctx, tx, token, namespace, id, Read, false)
		return err
	})
	return result, err
}

func (this *Controller) ListModels(ctx context.Context, token string, namespace string, options model.ModelListOptions) (result model.Page[model.Model], err error) {
	user, _, err := this.begin(token, namespace)
	if err != nil {
		return result, err
	}
	access, err := this.auth.Access(ctx, user, namespace, KindModel, Read)
	if err != nil {
		return result, err
	}
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		result, err = tx.ListModels(namespace, options, access)
		return err
	})
	return result, err
}

// DeleteModel deletes a model unless deployments of module tasks use it; force deletes it
// anyway and is for admins (SMS-15)
func (this *Controller) DeleteModel(ctx context.Context, token string, namespace string, id string, force bool) error {
	user, _, err := this.begin(token, namespace)
	if err != nil {
		return err
	}
	if force && !user.IsAdmin() {
		return model.Forbidden("only admins may force the delete of a model in use")
	}
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		if _, err := this.readModel(ctx, tx, token, namespace, id, Administrate, true); err != nil {
			return err
		}
		if !force {
			if err := this.modelInUse(ctx, tx, user, id); err != nil {
				return err
			}
		}
		return tx.DeleteModel(id)
	})
}

func (this *Controller) PublishModel(ctx context.Context, token string, namespace string, id string, input model.PublishInput) (result model.Model, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		result, err = this.readModel(ctx, tx, token, namespace, id, Administrate, true)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		result.Published = input.Published
		result.PublishDescription = input.Description
		result.PublishedAt = nil
		if input.Published {
			result.PublishedAt = &now
		}
		return tx.UpdateModel(result)
	})
	return result, err
}

func (this *Controller) ListModelVersions(ctx context.Context, token string, namespace string, id string, options model.PageOptions) (result model.Page[model.ModelVersion], err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		if _, err := this.readModel(ctx, tx, token, namespace, id, Read, false); err != nil {
			return err
		}
		result, err = tx.ListModelVersions(id, options)
		return err
	})
	return result, err
}

// CurrentModelVersions reads the current version of the models ids the caller may read, keyed by
// model id; an id the caller may not read is missing. The rights are read once and checked in the
// query, so a list costs one transaction instead of one per model with a check each.
func (this *Controller) CurrentModelVersions(ctx context.Context, token string, namespace string, ids []string) (result map[string]model.ModelVersion, err error) {
	user, _, err := this.begin(token, namespace)
	if err != nil {
		return nil, err
	}
	access, err := this.auth.Access(ctx, user, namespace, KindModel, Read)
	if err != nil {
		return nil, err
	}
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		result, err = tx.CurrentModelVersions(namespace, ids, access)
		return err
	})
	return result, err
}

func (this *Controller) GetModelVersion(ctx context.Context, token string, namespace string, id string, version int) (result model.ModelVersion, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		if _, err := this.readModel(ctx, tx, token, namespace, id, Read, false); err != nil {
			return err
		}
		result, err = tx.GetModelVersion(id, version)
		return err
	})
	return result, err
}
