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

package store

import (
	"database/sql"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

const modelColumns = "id, namespace, name, description, owner, version, published, publish_description, published_at, created_at, updated_at"

func scanModel(row interface{ Scan(...any) error }) (m model.Model, err error) {
	var published int
	var publishedAt sql.NullInt64
	var created, updated int64
	err = row.Scan(&m.Id, &m.Namespace, &m.Name, &m.Description, &m.Owner, &m.Version, &published, &m.PublishDescription, &publishedAt, &created, &updated)
	m.Published = published == 1
	m.PublishedAt = fromNullMillis(publishedAt)
	m.CreatedAt = fromMillis(created)
	m.UpdatedAt = fromMillis(updated)
	return m, err
}

func (this *Tx) InsertModel(m model.Model) error {
	_, err := this.exec("INSERT INTO models ("+modelColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		m.Id, m.Namespace, m.Name, m.Description, m.Owner, m.Version, boolInt(m.Published), m.PublishDescription, nullMillis(m.PublishedAt), millis(m.CreatedAt), millis(m.UpdatedAt))
	return err
}

func (this *Tx) UpdateModel(m model.Model) error {
	_, err := this.exec("UPDATE models SET name = ?, description = ?, owner = ?, version = ?, published = ?, publish_description = ?, published_at = ?, updated_at = ? WHERE id = ?",
		m.Name, m.Description, m.Owner, m.Version, boolInt(m.Published), m.PublishDescription, nullMillis(m.PublishedAt), millis(m.UpdatedAt), m.Id)
	return err
}

// DeploymentsOfOthers counts the deployments of owners other than owner that carry the id as
// their own or as the id of their model, e.g. the releases of a design (SNRGY-4993).
func (this *Tx) DeploymentsOfOthers(id string, owner string) (count int, err error) {
	err = this.queryRow("SELECT COUNT(*) FROM deployments WHERE (id = ? OR model_id = ?) AND owner <> ?", id, id, owner).Scan(&count)
	return count, err
}

func (this *Tx) GetModel(id string, lock bool) (model.Model, error) {
	m, err := scanModel(this.queryRow("SELECT "+modelColumns+" FROM models WHERE id = ?"+this.forUpdate(lock), id))
	return m, notFound(err, "model %v not found", id)
}

func (this *Tx) DeleteModel(id string) error {
	if _, err := this.exec("UPDATE deployments SET model_deleted = 1 WHERE model_id = ?", id); err != nil {
		return err
	}
	if err := this.queueRemovals("models", "id = ?", id); err != nil {
		return err
	}
	_, err := this.exec("DELETE FROM models WHERE id = ?", id)
	return err
}

func (this *Tx) ListModels(namespace string, options model.ModelListOptions, access Access) (result model.Page[model.Model], err error) {
	w := &where{}
	w.add("namespace = ?", namespace)
	w.access("", access)
	// name or description, as /v2/processes of process-model-repository (MOD-01)
	w.search(options.Search, "name", "description")
	if len(options.Ids) > 0 {
		w.in("id", options.Ids)
	}
	if options.Owner != "" {
		w.add("owner = ?", options.Owner)
	}
	if options.NotOwner != "" {
		w.add("owner <> ?", options.NotOwner)
	}
	order, err := orderBy(options.Sort, map[string]string{"name": "LOWER(name)", "created_at": "created_at", "updated_at": "updated_at"}, "LOWER(name) ASC, id ASC")
	if err != nil {
		return result, err
	}
	if result.Total, err = this.count("SELECT COUNT(*) FROM models"+w.String(), w.args...); err != nil {
		return result, err
	}
	limit, limitArgs := limitOffset(options.PageOptions)
	rows, err := this.query("SELECT "+modelColumns+" FROM models"+w.String()+order+limit, append(w.args, limitArgs...)...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	result.Items = []model.Model{}
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return result, err
		}
		result.Items = append(result.Items, m)
	}
	page := options.PageOptions.Normalized()
	result.Limit, result.Offset = page.Limit, page.Offset
	return result, rows.Err()
}

func (this *Tx) InsertModelVersion(v model.ModelVersion) error {
	_, err := this.exec("INSERT INTO model_versions (model_id, version, xml, svg, issues, created_at) VALUES (?, ?, ?, ?, ?, ?)",
		v.ModelId, v.Version, v.Xml, v.Svg, toJson(v.Issues), millis(v.CreatedAt))
	return err
}

func (this *Tx) GetModelVersion(modelId string, version int) (v model.ModelVersion, err error) {
	var issues string
	var created int64
	err = this.queryRow("SELECT model_id, version, xml, svg, issues, created_at FROM model_versions WHERE model_id = ? AND version = ?", modelId, version).
		Scan(&v.ModelId, &v.Version, &v.Xml, &v.Svg, &issues, &created)
	v.Issues = fromJson[[]model.Issue](issues)
	v.CreatedAt = fromMillis(created)
	return v, notFound(err, "version %v of model %v not found", version, modelId)
}

// CurrentModelVersions reads the current version of the models ids in the namespace that access
// allows, keyed by model id; a model that is missing, of another namespace or not allowed has no
// entry.
func (this *Tx) CurrentModelVersions(namespace string, ids []string, access Access) (map[string]model.ModelVersion, error) {
	result := map[string]model.ModelVersion{}
	for _, chunk := range chunks(ids) {
		w := &where{}
		w.add("m.namespace = ?", namespace)
		w.access("m.", access)
		w.in("m.id", chunk)
		rows, err := this.query("SELECT v.model_id, v.version, v.xml, v.svg, v.issues, v.created_at FROM model_versions v JOIN models m ON m.id = v.model_id AND m.version = v.version"+w.String(), w.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var v model.ModelVersion
			var issues string
			var created int64
			if err = rows.Scan(&v.ModelId, &v.Version, &v.Xml, &v.Svg, &issues, &created); err != nil {
				rows.Close()
				return nil, err
			}
			v.Issues = fromJson[[]model.Issue](issues)
			v.CreatedAt = fromMillis(created)
			result[v.ModelId] = v
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// ModelVersions reads the newest version number of the models ids, keyed by model id; a model
// that is missing has no entry. It answers the deployments of a list in one query instead of
// one per deployment (SNRGY-5180).
func (this *Tx) ModelVersions(ids []string) (map[string]int, error) {
	result := map[string]int{}
	for _, chunk := range chunks(ids) {
		w := &where{}
		w.in("id", chunk)
		rows, err := this.query("SELECT id, version FROM models"+w.String(), w.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var version int
			if err = rows.Scan(&id, &version); err != nil {
				rows.Close()
				return nil, err
			}
			result[id] = version
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// ListModelVersions returns versions without XML and SVG, newest first.
func (this *Tx) ListModelVersions(modelId string, page model.PageOptions) (result model.Page[model.ModelVersion], err error) {
	if result.Total, err = this.count("SELECT COUNT(*) FROM model_versions WHERE model_id = ?", modelId); err != nil {
		return result, err
	}
	limit, limitArgs := limitOffset(page)
	rows, err := this.query("SELECT model_id, version, issues, created_at FROM model_versions WHERE model_id = ? ORDER BY version DESC"+limit, append([]any{modelId}, limitArgs...)...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	result.Items = []model.ModelVersion{}
	for rows.Next() {
		var v model.ModelVersion
		var issues string
		var created int64
		if err = rows.Scan(&v.ModelId, &v.Version, &issues, &created); err != nil {
			return result, err
		}
		v.Issues = fromJson[[]model.Issue](issues)
		v.CreatedAt = fromMillis(created)
		result.Items = append(result.Items, v)
	}
	page = page.Normalized()
	result.Limit, result.Offset = page.Limit, page.Offset
	return result, rows.Err()
}
