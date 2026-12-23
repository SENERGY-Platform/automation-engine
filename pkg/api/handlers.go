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

package api

import (
	"net/http"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

// listNamespaces godoc
//
//	@Summary	list namespaces
//	@Tags		namespaces
//	@Security	Bearer
//	@Produce	json
//	@Success	200	{array}		model.Namespace
//	@Failure	403	{object}	model.Error
//	@Router		/namespaces [get]
func (h *handlers) listNamespaces(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.ListNamespaces(r.Context(), token(r))
	respond(w, http.StatusOK, result, err)
}

// getNamespace godoc
//
//	@Summary	get a namespace with its rules
//	@Tags		namespaces
//	@Security	Bearer
//	@Produce	json
//	@Param		ns	path		string	true	"namespace"
//	@Success	200	{object}	model.Namespace
//	@Failure	404	{object}	model.Error
//	@Router		/namespaces/{ns} [get]
func (h *handlers) getNamespace(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.GetNamespace(r.Context(), token(r), r.PathValue("ns"))
	respond(w, http.StatusOK, result, err)
}

// ValidateInput is the body of the validate endpoint.
type ValidateInput struct {
	Xml string `json:"xml"`
}

// validate godoc
//
//	@Summary		validate BPMN against the rules of a namespace
//	@Description	BPMN of Camunda 7 or the old designer is validated as converted at deploy; a hint says so. Issues other than hints keep the BPMN from deploying.
//	@Tags			namespaces
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string			true	"namespace"
//	@Param			body	body		ValidateInput	true	"BPMN"
//	@Success		200		{array}		model.Issue
//	@Failure		400		{object}	model.Error
//	@Router			/namespaces/{ns}/validate [post]
func (h *handlers) validate(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[ValidateInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.Validate(r.Context(), token(r), r.PathValue("ns"), input.Xml)
	respond(w, http.StatusOK, result, err)
}

// convert godoc
//
//	@Summary		rewrite a model written for Camunda 7
//	@Description	JUEL becomes JavaScript, external task topics become task types, the http-connector becomes a notification or HTTP call; nothing is stored. The result lists what was rewritten, what to check by hand, what is unsupported and the issues under the rules of the namespace. Deploy and prepare convert on their own; BPMN in the format of the engine comes back unchanged with empty lists.
//	@Tags			namespaces
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string			true	"namespace"
//	@Param			body	body		ValidateInput	true	"BPMN"
//	@Success		200		{object}	model.Conversion
//	@Failure		400		{object}	model.Error
//	@Router			/namespaces/{ns}/convert [post]
func (h *handlers) convert(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[ValidateInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.Convert(r.Context(), token(r), r.PathValue("ns"), input.Xml)
	respond(w, http.StatusOK, result, err)
}

// listModels godoc
//
//	@Summary	list models
//	@Tags		models
//	@Security	Bearer
//	@Produce	json
//	@Param		ns		path		string	true	"namespace"
//	@Param		limit	query		int		false	"page size, default 100, max 1000"
//	@Param		offset	query		int		false	"offset"
//	@Param		search	query		string	false	"substring of the name"
//	@Param		sort	query		string	false	"name, created_at or updated_at, with .asc or .desc"
//	@Param		ids		query		string	false	"comma separated ids"
//	@Param		owner	query		string	false	"owner"
//	@Param		not_owner	query		string	false	"models of other owners"
//	@Success	200		{object}	model.Page[model.Model]
//	@Failure	400		{object}	model.Error
//	@Router		/namespaces/{ns}/models [get]
func (h *handlers) listModels(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	options := model.ModelListOptions{PageOptions: q.page(), Search: q.str("search"), Sort: q.str("sort"), Ids: q.list("ids"), Owner: q.str("owner"), NotOwner: q.str("not_owner")}
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.ListModels(r.Context(), token(r), r.PathValue("ns"), options)
	respond(w, http.StatusOK, result, err)
}

// createModel godoc
//
//	@Summary		create a model
//	@Description	Validation findings are returned as issues; a model with issues other than hints is stored but cannot be deployed. The BPMN is stored as given; BPMN of Camunda 7 or the old designer is validated as converted at deploy, which a hint says.
//	@Tags			models
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string				true	"namespace"
//	@Param			body	body		model.ModelInput	true	"model"
//	@Success		201		{object}	model.Model
//	@Failure		400		{object}	model.Error
//	@Router			/namespaces/{ns}/models [post]
func (h *handlers) createModel(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.ModelInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.CreateModel(r.Context(), token(r), r.PathValue("ns"), input)
	respond(w, http.StatusCreated, result, err)
}

// getModel godoc
//
//	@Summary	get a model
//	@Tags		models
//	@Security	Bearer
//	@Produce	json
//	@Param		ns	path		string	true	"namespace"
//	@Param		id	path		string	true	"model id"
//	@Success	200	{object}	model.Model
//	@Failure	404	{object}	model.Error
//	@Router		/namespaces/{ns}/models/{id} [get]
func (h *handlers) getModel(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.GetModel(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"))
	respond(w, http.StatusOK, result, err)
}

// updateModel godoc
//
//	@Summary	save a new version of a model
//	@Tags		models
//	@Security	Bearer
//	@Accept		json
//	@Produce	json
//	@Param		ns		path		string				true	"namespace"
//	@Param		id		path		string				true	"model id"
//	@Param		body	body		model.ModelInput	true	"model"
//	@Success	200		{object}	model.Model
//	@Failure	400,403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/models/{id} [put]
func (h *handlers) updateModel(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.ModelInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.UpdateModel(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), input)
	respond(w, http.StatusOK, result, err)
}

// deleteModel godoc
//
//	@Summary		delete a model with all versions
//	@Description	Deployments keep their copy of the BPMN and mark the model as deleted.
//	@Tags			models
//	@Security		Bearer
//	@Param			ns	path	string	true	"namespace"
//	@Param			id	path	string	true	"model id"
//	@Param			force	query	bool	false	"delete a model module tasks deploy; admins only"
//	@Success		204
//	@Failure		403,404	{object}	model.Error
//	@Router			/namespaces/{ns}/models/{id} [delete]
func (h *handlers) deleteModel(w http.ResponseWriter, r *http.Request) {
	respondEmpty(w, h.c.DeleteModel(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), r.URL.Query().Get("force") == "true"))
}

// publishModel godoc
//
//	@Summary	publish or unpublish a model
//	@Tags		models
//	@Security	Bearer
//	@Accept		json
//	@Produce	json
//	@Param		ns		path		string				true	"namespace"
//	@Param		id		path		string				true	"model id"
//	@Param		body	body		model.PublishInput	true	"publication"
//	@Success	200		{object}	model.Model
//	@Failure	403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/models/{id}/publish [post]
func (h *handlers) publishModel(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.PublishInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.PublishModel(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), input)
	respond(w, http.StatusOK, result, err)
}

// listModelVersions godoc
//
//	@Summary	list versions of a model, newest first, without XML and SVG
//	@Tags		models
//	@Security	Bearer
//	@Produce	json
//	@Param		ns		path		string	true	"namespace"
//	@Param		id		path		string	true	"model id"
//	@Param		limit	query		int		false	"page size"
//	@Param		offset	query		int		false	"offset"
//	@Success	200		{object}	model.Page[model.ModelVersion]
//	@Failure	404		{object}	model.Error
//	@Router		/namespaces/{ns}/models/{id}/versions [get]
func (h *handlers) listModelVersions(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	page := q.page()
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.ListModelVersions(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), page)
	respond(w, http.StatusOK, result, err)
}

// getModelVersion godoc
//
//	@Summary	get a version of a model
//	@Tags		models
//	@Security	Bearer
//	@Produce	json
//	@Param		ns		path		string	true	"namespace"
//	@Param		id		path		string	true	"model id"
//	@Param		version	path		int		true	"version"
//	@Success	200		{object}	model.ModelVersion
//	@Failure	404		{object}	model.Error
//	@Router		/namespaces/{ns}/models/{id}/versions/{version} [get]
func (h *handlers) getModelVersion(w http.ResponseWriter, r *http.Request) {
	version, err := pathInt(r, "version")
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := h.c.GetModelVersion(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), version)
	respond(w, http.StatusOK, result, err)
}

// prepareDeployment godoc
//
//	@Summary		prepare a deployment
//	@Description	Lists start parameters, validation findings and, per device task and device event, the devices, device groups and imports that can be selected. BPMN of Camunda 7 or the old designer is prepared as converted at deploy; conversion names what is converted.
//	@Tags			deployments
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string				true	"namespace"
//	@Param			body	body		model.PrepareInput	true	"model version or BPMN"
//	@Success		200		{object}	model.PreparedDeployment
//	@Failure		400,403,404,503	{object}	model.Error
//	@Router			/namespaces/{ns}/prepared-deployments [post]
func (h *handlers) prepareDeployment(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.PrepareInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.PrepareDeployment(r.Context(), token(r), r.PathValue("ns"), input)
	respond(w, http.StatusOK, result, err)
}

// listDeployments godoc
//
//	@Summary	list deployments
//	@Tags		deployments
//	@Security	Bearer
//	@Produce	json
//	@Param		ns			path		string	true	"namespace"
//	@Param		limit		query		int		false	"page size"
//	@Param		offset		query		int		false	"offset"
//	@Param		search		query		string	false	"substring of the name"
//	@Param		sort		query		string	false	"name, created_at or updated_at, with .asc or .desc"
//	@Param		ids			query		string	false	"comma separated ids"
//	@Param		model_id	query		string	false	"model id"
//	@Param		owner		query		string	false	"owner"
//	@Param		source		query		string	false	"source, e.g. generated"
//	@Param		network_id	query		string	false	"cloud for deployments of the cloud, a network id for those of a gateway"
//	@Success	200			{object}	model.Page[model.Deployment]
//	@Failure	400			{object}	model.Error
//	@Router		/namespaces/{ns}/deployments [get]
func (h *handlers) listDeployments(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	options := model.DeploymentListOptions{PageOptions: q.page(), Search: q.str("search"), Sort: q.str("sort"), Ids: q.list("ids"), ModelId: q.str("model_id"), Owner: q.str("owner"), Source: q.str("source"), NetworkId: q.str("network_id")}
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.ListDeployments(r.Context(), token(r), r.PathValue("ns"), options)
	respond(w, http.StatusOK, result, err)
}

// createDeployment godoc
//
//	@Summary		deploy a model version or own BPMN
//	@Description	Rejected with a validation error naming the elements if the BPMN is outside the supported subset or the rules of the namespace. BPMN of Camunda 7 or the old designer is converted first and the version holds the result; conversion in the answer names what was rewritten and what to check, parts that cannot be converted reject the deploy.
//	@Tags			deployments
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string					true	"namespace"
//	@Param			body	body		model.DeploymentInput	true	"deployment"
//	@Success		201		{object}	model.Deployment
//	@Failure		400,403,404	{object}	model.Error
//	@Router			/namespaces/{ns}/deployments [post]
func (h *handlers) createDeployment(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.DeploymentInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.CreateDeployment(r.Context(), token(r), r.PathValue("ns"), input)
	respond(w, http.StatusCreated, result, err)
}

// getDeployment godoc
//
//	@Summary	get a deployment
//	@Tags		deployments
//	@Security	Bearer
//	@Produce	json
//	@Param		ns	path		string	true	"namespace"
//	@Param		id	path		string	true	"deployment id"
//	@Success	200	{object}	model.Deployment
//	@Failure	404	{object}	model.Error
//	@Router		/namespaces/{ns}/deployments/{id} [get]
func (h *handlers) getDeployment(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.GetDeployment(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"))
	respond(w, http.StatusOK, result, err)
}

// putDeployment godoc
//
//	@Summary		create a deployment with this id or update it
//	@Description	An update creates a new version and needs update_strategy (stop, drain or restart) for the running instances. BPMN of Camunda 7 or the old designer is converted as on create.
//	@Tags			deployments
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string					true	"namespace"
//	@Param			id		path		string					true	"deployment id"
//	@Param			body	body		model.DeploymentInput	true	"deployment"
//	@Success		200		{object}	model.Deployment
//	@Failure		400,403,404,409	{object}	model.Error
//	@Router			/namespaces/{ns}/deployments/{id} [put]
func (h *handlers) putDeployment(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.DeploymentInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.PutDeployment(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), input)
	respond(w, http.StatusOK, result, err)
}

// updateDeploymentModel godoc
//
//	@Summary		update a deployment to the newest version of its model
//	@Description	Creates a new version from the newest version of the model the deployment refers to (model_id). It keeps name, description, source, retention, incident handling, and the selections and parameters of the elements the model still has; those of removed elements are dropped. A timer the model leaves empty keeps the time the deployment has for it, e.g. from the deploy dialog; a time of the model wins. update_strategy decides about running instances, default restart. A deployment on the newest version already is returned unchanged. 400 if the deployment refers to no model or its model was deleted, or if the new version does not validate, e.g. a new device task without selection (issues name the elements).
//	@Tags			deployments
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string					true	"namespace"
//	@Param			id		path		string					true	"deployment id"
//	@Param			body	body		model.ModelUpdateInput	false	"update strategy"
//	@Success		200		{object}	model.Deployment
//	@Failure		400,403,404,409	{object}	model.Error
//	@Router			/namespaces/{ns}/deployments/{id}/model-update [post]
func (h *handlers) updateDeploymentModel(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.ModelUpdateInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.UpdateDeploymentModel(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), input)
	respond(w, http.StatusOK, result, err)
}

// deleteDeployment godoc
//
//	@Summary	delete a deployment with all versions, instances, history and incidents
//	@Tags		deployments
//	@Security	Bearer
//	@Param		ns	path	string	true	"namespace"
//	@Param		id	path	string	true	"deployment id"
//	@Success	204
//	@Failure	403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/deployments/{id} [delete]
func (h *handlers) deleteDeployment(w http.ResponseWriter, r *http.Request) {
	respondEmpty(w, h.c.DeleteDeployment(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id")))
}

// listDeploymentVersions godoc
//
//	@Summary		list versions of a deployment, newest first, without XML and SVG
//	@Description	An older version is removed once no instance and no run refers to it any more, i.e. after the retention removed the last instance on it; the current version stays. In a namespace with keep_versions (smart-services), every version stays until the deployment is deleted (DEP-04).
//	@Tags		deployments
//	@Security	Bearer
//	@Produce	json
//	@Param		ns		path		string	true	"namespace"
//	@Param		id		path		string	true	"deployment id"
//	@Param		limit	query		int		false	"page size"
//	@Param		offset	query		int		false	"offset"
//	@Success	200		{object}	model.Page[model.DeploymentVersion]
//	@Failure	404		{object}	model.Error
//	@Router		/namespaces/{ns}/deployments/{id}/versions [get]
func (h *handlers) listDeploymentVersions(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	page := q.page()
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.ListDeploymentVersions(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), page)
	respond(w, http.StatusOK, result, err)
}

// getDeploymentVersion godoc
//
//	@Summary	get a version of a deployment with BPMN and SVG
//	@Tags		deployments
//	@Security	Bearer
//	@Produce	json
//	@Param		ns		path		string	true	"namespace"
//	@Param		id		path		string	true	"deployment id"
//	@Param		version	path		int		true	"version"
//	@Success	200		{object}	model.DeploymentVersion
//	@Failure	404		{object}	model.Error
//	@Router		/namespaces/{ns}/deployments/{id}/versions/{version} [get]
func (h *handlers) getDeploymentVersion(w http.ResponseWriter, r *http.Request) {
	version, err := pathInt(r, "version")
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := h.c.GetDeploymentVersion(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), version)
	respond(w, http.StatusOK, result, err)
}

// getDeploymentSource godoc
//
//	@Summary		the model version a version of a deployment was created from, as saved
//	@Description	BPMN and SVG before the conversion for the engine, e.g. in the format of the old designer. Reading the deployment is enough. 404 if the version names no model or the model version is gone.
//	@Tags			deployments
//	@Security		Bearer
//	@Produce		json
//	@Param			ns		path		string	true	"namespace"
//	@Param			id		path		string	true	"deployment id"
//	@Param			version	path		int		true	"version"
//	@Success		200		{object}	model.ModelVersion
//	@Failure		404		{object}	model.Error
//	@Router			/namespaces/{ns}/deployments/{id}/versions/{version}/source [get]
func (h *handlers) getDeploymentSource(w http.ResponseWriter, r *http.Request) {
	version, err := pathInt(r, "version")
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := h.c.GetDeploymentSource(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), version)
	respond(w, http.StatusOK, result, err)
}

// getDeploymentsUsable godoc
//
//	@Summary		whether every start parameter of each deployment has an option for the caller
//	@Description	The usable flag of release lists (SMS-08): per id, false without the execute right, for an unknown deployment, or when a required IoT parameter offers nothing to select. Computed flags are kept for five minutes per user and version; an id whose flag was not computed before the request ended is missing from the answer.
//	@Tags			deployments
//	@Security		Bearer
//	@Produce		json
//	@Param			ns	path		string	true	"namespace"
//	@Param			ids	query		string	true	"comma separated deployment ids"
//	@Success		200	{object}	map[string]bool
//	@Failure		400	{object}	model.Error
//	@Router			/namespaces/{ns}/deployments-usable [get]
func (h *handlers) getDeploymentsUsable(w http.ResponseWriter, r *http.Request) {
	ids := newQuery(r).list("ids")
	if len(ids) == 0 {
		writeError(w, model.BadRequest("ids is required"))
		return
	}
	result, err := h.c.DeploymentsUsable(r.Context(), token(r), r.PathValue("ns"), ids)
	respond(w, http.StatusOK, result, err)
}

// getStartParameters godoc
//
//	@Summary	start parameters of the current version, without fields marked ignore_on_start
//	@Tags		deployments
//	@Security	Bearer
//	@Produce	json
//	@Param		ns	path		string	true	"namespace"
//	@Param		id	path		string	true	"deployment id"
//	@Success	200	{array}		model.StartParameter
//	@Failure	404	{object}	model.Error
//	@Router		/namespaces/{ns}/deployments/{id}/start-parameters [get]
func (h *handlers) getStartParameters(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.GetStartParameters(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"))
	respond(w, http.StatusOK, result, err)
}

// listInstances godoc
//
//	@Summary	list running and finished instances
//	@Tags		instances
//	@Security	Bearer
//	@Produce	json
//	@Param		ns				path		string	true	"namespace"
//	@Param		limit			query		int		false	"page size"
//	@Param		offset			query		int		false	"offset"
//	@Param		state			query		string	false	"running, finished, completed, terminated or incident"
//	@Param		deployment_id	query		string	false	"deployment id"
//	@Param		deployment_name	query		string	false	"substring of the deployment name"
//	@Param		model_id		query		string	false	"model id"
//	@Param		ids				query		string	false	"comma separated instance ids"
//	@Param		owner			query		string	false	"owner"
//	@Param		sort			query		string	false	"started_at, ended_at, created_at, deployment_name or state, with .asc or .desc"
//	@Param		network_id		query		string	false	"cloud for instances of the cloud, a network id for those of a gateway"
//	@Success	200				{object}	model.Page[model.Instance]
//	@Failure	400				{object}	model.Error
//	@Router		/namespaces/{ns}/instances [get]
func (h *handlers) listInstances(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	options := model.InstanceListOptions{
		PageOptions: q.page(), State: q.str("state"), DeploymentId: q.str("deployment_id"), DeploymentName: q.str("deployment_name"),
		ModelId: q.str("model_id"), Ids: q.list("ids"), Owner: q.str("owner"), Sort: q.str("sort"), NetworkId: q.str("network_id"),
	}
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.ListInstances(r.Context(), token(r), r.PathValue("ns"), options)
	respond(w, http.StatusOK, result, err)
}

// startInstance godoc
//
//	@Summary	start an instance with a generated id
//	@Tags		instances
//	@Security	Bearer
//	@Accept		json
//	@Produce	json
//	@Param		ns		path		string						true	"namespace"
//	@Param		body	body		model.StartInstanceInput	true	"start"
//	@Success	201		{object}	model.Instance
//	@Failure	400,403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances [post]
func (h *handlers) startInstance(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.StartInstanceInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.StartInstance(r.Context(), token(r), r.PathValue("ns"), input)
	respond(w, http.StatusCreated, result, err)
}

// putInstance godoc
//
//	@Summary		start an instance with this id, idempotently
//	@Description	The same start again returns the existing instance; a start with different content is a conflict.
//	@Tags			instances
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string						true	"namespace"
//	@Param			id		path		string						true	"instance id"
//	@Param			body	body		model.StartInstanceInput	true	"start"
//	@Success		200		{object}	model.Instance
//	@Failure		400,403,404,409	{object}	model.Error
//	@Router			/namespaces/{ns}/instances/{id} [put]
func (h *handlers) putInstance(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.StartInstanceInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.PutInstance(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), input)
	respond(w, http.StatusOK, result, err)
}

// updateInstanceInfo godoc
//
//	@Summary	change name and description of an instance
//	@Tags		instances
//	@Security	Bearer
//	@Accept		json
//	@Produce	json
//	@Param		ns		path		string					true	"namespace"
//	@Param		id		path		string					true	"instance id"
//	@Param		body	body		model.InstanceInfoInput	true	"name and description"
//	@Success	200		{object}	model.Instance
//	@Failure	404		{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id}/info [put]
func (h *handlers) updateInstanceInfo(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.InstanceInfoInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.UpdateInstanceInfo(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), input)
	respond(w, http.StatusOK, result, err)
}

// setDeploymentDisabled godoc
//
//	@Summary		switch a deployment off or on
//	@Description	Off stops the running instances; while off, starts are refused (409) and schedules, timer and message starts are skipped. Updates keep the state. Not for deployments of gateways.
//	@Tags			deployments
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			ns		path		string				true	"namespace"
//	@Param			id		path		string				true	"deployment id"
//	@Param			body	body		model.DisabledInput	true	"state"
//	@Success		200		{object}	model.Deployment
//	@Failure		400,403,404	{object}	model.Error
//	@Router			/namespaces/{ns}/deployments/{id}/disabled [put]
func (h *handlers) setDeploymentDisabled(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.DisabledInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.SetDeploymentDisabled(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), input)
	respond(w, http.StatusOK, result, err)
}

// deploymentInstanceCount godoc
//
//	@Summary	count the instances of all users on a version of a deployment
//	@Tags		deployments
//	@Security	Bearer
//	@Produce	json
//	@Param		ns		path		string	true	"namespace"
//	@Param		id		path		string	true	"deployment id"
//	@Param		version	query		int		false	"version, default the current"
//	@Success	200		{object}	model.Count
//	@Failure	403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/deployments/{id}/instance-count [get]
func (h *handlers) deploymentInstanceCount(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	version := q.int("version")
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.DeploymentInstanceCount(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), version)
	respond(w, http.StatusOK, result, err)
}

// getDeploymentDependencies godoc
//
//	@Summary		what a version of a deployment depends on
//	@Description	The entries come from the selection of each element (source selection), the model (model) and the ids module tasks name literally (task); the devices of a device group that the owner may use are its members. A direct entry with defect is not usable: device or device group deleted, a device group without a device the owner may use, a resource of a module task gone. While the current version has one, the deployment is defective (defective_since, defects): starts are refused (409), schedules, timer and message starts are skipped. The running instances of a version end with an incident when an entry of it becomes defective. A repaired entry lifts the mark; ended instances stay ended. A deployment of a gateway shows the mark, but the gateway does not know it. Needs the right to read the deployment.
//	@Tags			deployments
//	@Security		Bearer
//	@Produce		json
//	@Param			ns		path		string	true	"namespace"
//	@Param			id		path		string	true	"deployment id"
//	@Param			version	query		int		false	"version, default the current"
//	@Success		200		{object}	model.DependencyTree
//	@Failure		400,404	{object}	model.Error
//	@Router			/namespaces/{ns}/deployments/{id}/dependencies [get]
func (h *handlers) getDeploymentDependencies(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	version := q.int("version")
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.GetDeploymentDependencies(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), version)
	respond(w, http.StatusOK, result, err)
}

// resourceUsage godoc
//
//	@Summary		who uses a process model, flow or import type
//	@Description	Counts, over all users, the deployment versions whose module tasks name the resource and that are current or still have instances, and their instances; lists those the caller may read. Repositories ask before deleting a resource.
//	@Tags			deployments
//	@Security		Bearer
//	@Produce		json
//	@Param			ns		path		string	true	"namespace"
//	@Param			kind	path		string	true	"process-models, flows or import-types"
//	@Param			id		path		string	true	"resource id"
//	@Success		200		{object}	model.ResourceUsage
//	@Failure		400		{object}	model.Error
//	@Router			/namespaces/{ns}/resource-usage/{kind}/{id} [get]
func (h *handlers) resourceUsage(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.ResourceUsage(r.Context(), token(r), r.PathValue("ns"), r.PathValue("kind"), r.PathValue("id"))
	respond(w, http.StatusOK, result, err)
}

// getInstance godoc
//
//	@Summary	get an instance
//	@Tags		instances
//	@Security	Bearer
//	@Produce	json
//	@Param		ns	path		string	true	"namespace"
//	@Param		id	path		string	true	"instance id"
//	@Success	200	{object}	model.Instance
//	@Failure	404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id} [get]
func (h *handlers) getInstance(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.GetInstance(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"))
	respond(w, http.StatusOK, result, err)
}

// deleteInstance godoc
//
//	@Summary	delete an instance with its history
//	@Tags		instances
//	@Security	Bearer
//	@Param		ns	path	string	true	"namespace"
//	@Param		id	path	string	true	"instance id"
//	@Success	204
//	@Failure	403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id} [delete]
func (h *handlers) deleteInstance(w http.ResponseWriter, r *http.Request) {
	respondEmpty(w, h.c.DeleteInstances(r.Context(), token(r), r.PathValue("ns"), []string{r.PathValue("id")}))
}

// deleteInstances godoc
//
//	@Summary	delete several instances with their history
//	@Tags		instances
//	@Security	Bearer
//	@Param		ns	path	string	true	"namespace"
//	@Param		ids	query	string	true	"comma separated instance ids"
//	@Success	204
//	@Failure	400,403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances [delete]
func (h *handlers) deleteInstances(w http.ResponseWriter, r *http.Request) {
	respondEmpty(w, h.c.DeleteInstances(r.Context(), token(r), r.PathValue("ns"), newQuery(r).list("ids")))
}

// stopInstances godoc
//
//	@Summary	stop several instances
//	@Tags		instances
//	@Security	Bearer
//	@Accept		json
//	@Param		ns		path	string			true	"namespace"
//	@Param		body	body	model.IdsInput	true	"instance ids"
//	@Success	204
//	@Failure	400,403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/stop [post]
func (h *handlers) stopInstances(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.IdsInput](w, r)
	if !ok {
		return
	}
	respondEmpty(w, h.c.StopInstances(r.Context(), token(r), r.PathValue("ns"), input.Ids))
}

// stopInstance godoc
//
//	@Summary	stop an instance; its history stays
//	@Tags		instances
//	@Security	Bearer
//	@Param		ns	path	string	true	"namespace"
//	@Param		id	path	string	true	"instance id"
//	@Success	204
//	@Failure	403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id}/stop [post]
func (h *handlers) stopInstance(w http.ResponseWriter, r *http.Request) {
	respondEmpty(w, h.c.StopInstances(r.Context(), token(r), r.PathValue("ns"), []string{r.PathValue("id")}))
}

// restartInstance godoc
//
//	@Summary	start a new run of an instance with its start variables
//	@Tags		instances
//	@Security	Bearer
//	@Accept		json
//	@Produce	json
//	@Param		ns		path		string				true	"namespace"
//	@Param		id		path		string				true	"instance id"
//	@Param		body	body		model.RestartInput	false	"deployment version, 0 for the current"
//	@Success	200		{object}	model.Instance
//	@Failure	400,403,404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id}/restart [post]
func (h *handlers) restartInstance(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.RestartInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.RestartInstance(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), input)
	respond(w, http.StatusOK, result, err)
}

// listRuns godoc
//
//	@Summary	list the runs of an instance
//	@Tags		instances
//	@Security	Bearer
//	@Produce	json
//	@Param		ns	path		string	true	"namespace"
//	@Param		id	path		string	true	"instance id"
//	@Success	200	{array}		model.Run
//	@Failure	404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id}/runs [get]
func (h *handlers) listRuns(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.ListRuns(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"))
	respond(w, http.StatusOK, result, err)
}

// getVariables godoc
//
//	@Summary	variables of the current run
//	@Tags		instances
//	@Security	Bearer
//	@Produce	json
//	@Param		ns	path		string	true	"namespace"
//	@Param		id	path		string	true	"instance id"
//	@Success	200	{array}		model.Variable
//	@Failure	404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id}/variables [get]
func (h *handlers) getVariables(w http.ResponseWriter, r *http.Request) {
	result, err := h.c.GetVariables(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"))
	respond(w, http.StatusOK, result, err)
}

// setVariable godoc
//
//	@Summary	set a variable of a running instance
//	@Tags		instances
//	@Security	Bearer
//	@Accept		json
//	@Param		ns		path	string				true	"namespace"
//	@Param		id		path	string				true	"instance id"
//	@Param		name	path	string				true	"variable name"
//	@Param		body	body	model.VariableInput	true	"value"
//	@Success	204
//	@Failure	400,403,404,409	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id}/variables/{name} [put]
func (h *handlers) setVariable(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.VariableInput](w, r)
	if !ok {
		return
	}
	respondEmpty(w, h.c.SetVariable(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), r.PathValue("name"), input.Value))
}

// triggerWait godoc
//
//	@Summary		trigger a waiting event or timer at once
//	@Description	For the debugger (DBG-17): the message or device event the element waits for is correlated without its condition, a timer fires before it is due. With several tokens waiting at the element the one waiting longest. The history marks the entry with manual. Instances on a gateway are refused.
//	@Tags			debugging
//	@Security		Bearer
//	@Accept			json
//	@Param			ns			path	string				true	"namespace"
//	@Param			id			path	string				true	"instance id"
//	@Param			element_id	path	string				true	"BPMN element id of the waiting event"
//	@Param			body		body	model.TriggerInput	false	"local variables of the element"
//	@Success		204
//	@Failure		400,403,404,409	{object}	model.Error
//	@Router			/namespaces/{ns}/instances/{id}/waits/{element_id}/trigger [post]
func (h *handlers) triggerWait(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.TriggerInput](w, r)
	if !ok {
		return
	}
	respondEmpty(w, h.c.TriggerWait(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), r.PathValue("element_id"), input))
}

// listActivities godoc
//
//	@Summary	activity log of an instance in sequence order
//	@Tags		instances
//	@Security	Bearer
//	@Produce	json
//	@Param		ns			path		string	true	"namespace"
//	@Param		id			path		string	true	"instance id"
//	@Param		run			query		int		false	"run, 0 for all"
//	@Param		after_seq	query		int		false	"entries after this sequence number"
//	@Param		limit		query		int		false	"max entries, default and max 1000"
//	@Param		kind		query		string	false	"activity kind"
//	@Param		element_id	query		string	false	"BPMN element id"
//	@Param		variable	query		string	false	"search: entries that set or delete this variable (DBG-16)"
//	@Param		value		query		string	false	"search: entries that set a variable to a value containing this text, ignoring case; text values as they are, others as compact JSON (DBG-16)"
//	@Success	200			{object}	model.ActivityPage
//	@Failure	404			{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id}/activities [get]
func (h *handlers) listActivities(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	options := model.ActivityListOptions{
		Run: q.int("run"), AfterSeq: q.int64("after_seq"), Limit: q.int("limit"), Kind: q.str("kind"), ElementId: q.str("element_id"),
		Variable: q.str("variable"), Value: q.str("value"),
	}
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.ListActivities(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), options)
	respond(w, http.StatusOK, result, err)
}

// listElementStats godoc
//
//	@Summary	pass counters and last errors per element and taken sequence flow
//	@Tags		instances
//	@Security	Bearer
//	@Produce	json
//	@Param		ns	path		string	true	"namespace"
//	@Param		id	path		string	true	"instance id"
//	@Param		run	query		int		false	"run, 0 for all"
//	@Success	200	{array}		model.ElementStats
//	@Failure	404	{object}	model.Error
//	@Router		/namespaces/{ns}/instances/{id}/element-stats [get]
func (h *handlers) listElementStats(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	run := q.int("run")
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.ListElementStats(r.Context(), token(r), r.PathValue("ns"), r.PathValue("id"), run)
	respond(w, http.StatusOK, result, err)
}

// listIncidents godoc
//
//	@Summary	list incidents
//	@Tags		incidents
//	@Security	Bearer
//	@Produce	json
//	@Param		ns				path		string	true	"namespace"
//	@Param		limit			query		int		false	"page size"
//	@Param		offset			query		int		false	"offset"
//	@Param		instance_id		query		string	false	"instance id"
//	@Param		run				query		int		false	"run"
//	@Param		deployment_id	query		string	false	"deployment id"
//	@Param		element_id		query		string	false	"BPMN element id"
//	@Param		sort			query		string	false	"time, deployment_id or element_id, with .asc or .desc"
//	@Success	200				{object}	model.Page[model.Incident]
//	@Failure	400				{object}	model.Error
//	@Router		/namespaces/{ns}/incidents [get]
func (h *handlers) listIncidents(w http.ResponseWriter, r *http.Request) {
	q := newQuery(r)
	options := model.IncidentListOptions{
		PageOptions: q.page(), InstanceId: q.str("instance_id"), Run: q.int("run"), DeploymentId: q.str("deployment_id"),
		ElementId: q.str("element_id"), Sort: q.str("sort"),
	}
	if q.err != nil {
		writeError(w, q.err)
		return
	}
	result, err := h.c.ListIncidents(r.Context(), token(r), r.PathValue("ns"), options)
	respond(w, http.StatusOK, result, err)
}

// correlate godoc
//
//	@Summary		correlate a message
//	@Description	Delivers a message to waiting catch events and message start events. A message without target is not an error.
//	@Tags			messages
//	@Security		Bearer
//	@Accept			json
//	@Produce		json
//	@Param			body	body		model.MessageInput	true	"message"
//	@Success		200		{object}	model.CorrelationResult
//	@Failure		400,403,409	{object}	model.Error
//	@Router			/messages [post]
func (h *handlers) correlate(w http.ResponseWriter, r *http.Request) {
	input, ok := decode[model.MessageInput](w, r)
	if !ok {
		return
	}
	result, err := h.c.CorrelateMessage(r.Context(), token(r), input)
	respond(w, http.StatusOK, result, err)
}
