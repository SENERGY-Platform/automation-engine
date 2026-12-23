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
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

// Dependency is a stored entry of the dependency list of a deployment version (DEP-13); a
// member of a device group names the entry of the group as parent. Members of the embedded
// entry are not stored with it, they are entries of their own.
type Dependency struct {
	model.Dependency
	DeploymentId string
	Version      int
	ParentId     string
	// the last successful read of the device group of the entry, nil for none yet
	ObservedAt *time.Time
	// a defect that a change caused, waiting for a second read before it ends instances
	Unconfirmed bool
}

const dependencyColumns = "id, deployment_id, version, parent_id, kind, resource_id, name, element_ids, source, defect, defect_since, updated_at, observed_at, unconfirmed"

func scanDependency(row interface{ Scan(...any) error }) (d Dependency, err error) {
	var elements string
	var since, updated, observed int64
	var unconfirmed int
	err = row.Scan(&d.Id, &d.DeploymentId, &d.Version, &d.ParentId, &d.Kind, &d.ResourceId, &d.Name, &elements, &d.Source, &d.Defect, &since, &updated, &observed, &unconfirmed)
	d.ElementIds = fromJson[[]string](elements)
	if observed > 0 {
		at := fromMillis(observed)
		d.ObservedAt = &at
	}
	d.Unconfirmed = unconfirmed == 1
	if since > 0 {
		at := fromMillis(since)
		d.DefectSince = &at
	}
	d.UpdatedAt = fromMillis(updated)
	return d, err
}

func (this *Tx) insertDependency(d Dependency) error {
	elements := d.ElementIds
	if elements == nil {
		elements = []string{}
	}
	var since int64
	if d.DefectSince != nil {
		since = millis(*d.DefectSince)
	}
	var observed int64
	if d.ObservedAt != nil {
		observed = millis(*d.ObservedAt)
	}
	_, err := this.exec("INSERT INTO dependencies ("+dependencyColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		d.Id, d.DeploymentId, d.Version, d.ParentId, d.Kind, d.ResourceId, d.Name, toJson(elements), d.Source, d.Defect, since, millis(d.UpdatedAt), observed, boolInt(d.Unconfirmed))
	return err
}

func (this *Tx) scanDependencies(query string, args ...any) (result []Dependency, err error) {
	rows, err := this.query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		d, err := scanDependency(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, d)
	}
	return result, rows.Err()
}

// ReplaceDependencies sets the dependency list of a deployment version, direct entries and
// members alike.
func (this *Tx) ReplaceDependencies(deploymentId string, version int, entries []Dependency) error {
	if _, err := this.exec("DELETE FROM dependencies WHERE deployment_id = ? AND version = ?", deploymentId, version); err != nil {
		return err
	}
	for _, d := range entries {
		d.DeploymentId, d.Version = deploymentId, version
		if err := this.insertDependency(d); err != nil {
			return err
		}
	}
	return nil
}

// Dependencies reads the dependency list of a deployment version, direct entries first, each
// part ordered by kind and resource id.
func (this *Tx) Dependencies(deploymentId string, version int) ([]Dependency, error) {
	return this.scanDependencies("SELECT "+dependencyColumns+" FROM dependencies WHERE deployment_id = ? AND version = ? ORDER BY parent_id, kind, resource_id, source, id", deploymentId, version)
}

// HasDependencies reports whether a deployment version has a dependency list with entries.
func (this *Tx) HasDependencies(deploymentId string, version int) (bool, error) {
	n, err := this.count("SELECT COUNT(*) FROM dependencies WHERE deployment_id = ? AND version = ?", deploymentId, version)
	return n > 0, err
}

// DependenciesOn lists the entries of all deployment versions that name a resource, the direct
// ones or the members of device groups, ordered by deployment and version.
func (this *Tx) DependenciesOn(kind string, resourceId string, direct bool) ([]Dependency, error) {
	parent := "parent_id <> ''"
	if direct {
		parent = "parent_id = ''"
	}
	return this.scanDependencies("SELECT "+dependencyColumns+" FROM dependencies WHERE kind = ? AND resource_id = ? AND "+parent+" ORDER BY deployment_id, version, id", kind, resourceId)
}

// GetDependency reads one entry; ErrNotFound if it is gone, e.g. with its version.
func (this *Tx) GetDependency(id string) (Dependency, error) {
	d, err := scanDependency(this.queryRow("SELECT "+dependencyColumns+" FROM dependencies WHERE id = ?", id))
	return d, notFound(err, "dependency %v not found", id)
}

// UpdateDependency writes name, defect and its time, the last successful read, whether the defect
// waits for confirmation and the update time of an entry.
func (this *Tx) UpdateDependency(d Dependency) error {
	var since, observed int64
	if d.DefectSince != nil {
		since = millis(*d.DefectSince)
	}
	if d.ObservedAt != nil {
		observed = millis(*d.ObservedAt)
	}
	_, err := this.exec("UPDATE dependencies SET name = ?, defect = ?, defect_since = ?, updated_at = ?, observed_at = ?, unconfirmed = ? WHERE id = ?",
		d.Name, d.Defect, since, millis(d.UpdatedAt), observed, boolInt(d.Unconfirmed), d.Id)
	return err
}

// SyncDeploymentDefect sets defective_since of a deployment to the earliest defect of a direct
// entry of its current version, 0 without one (DEP-14). It returns the mark before and after.
func (this *Tx) SyncDeploymentDefect(deploymentId string) (before *time.Time, after *time.Time, err error) {
	var previous int64
	var earliest sql.NullInt64
	err = this.queryRow("SELECT d.defective_since, (SELECT MIN(e.defect_since) FROM dependencies e WHERE e.deployment_id = d.id AND e.version = d.version AND e.parent_id = '' AND e.defect <> '') "+
		"FROM deployments d WHERE d.id = ?", deploymentId).Scan(&previous, &earliest)
	if err != nil {
		return nil, nil, notFound(err, "deployment %v not found", deploymentId)
	}
	if previous > 0 {
		at := fromMillis(previous)
		before = &at
	}
	if earliest.Valid && earliest.Int64 > 0 {
		at := fromMillis(earliest.Int64)
		after = &at
	}
	if earliest.Int64 == previous {
		return before, after, nil
	}
	_, err = this.exec("UPDATE deployments SET defective_since = ? WHERE id = ?", earliest.Int64, deploymentId)
	return before, after, err
}

// DeploymentDefects reads the defective direct entries of the current versions of the given
// deployments, by deployment id, ordered by kind and resource id (DEP-14).
func (this *Tx) DeploymentDefects(deploymentIds []string) (map[string][]model.Defect, error) {
	result := map[string][]model.Defect{}
	for _, chunk := range chunks(deploymentIds) {
		w := &where{}
		w.in("e.deployment_id", chunk)
		w.add("e.version = d.version")
		w.add("e.parent_id = ''")
		w.add("e.defect <> ''")
		entries, err := this.scanDependencies("SELECT e."+strings.ReplaceAll(dependencyColumns, ", ", ", e.")+" FROM dependencies e JOIN deployments d ON d.id = e.deployment_id"+w.String()+" ORDER BY e.deployment_id, e.kind, e.resource_id, e.id", w.args...)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			defect := model.Defect{Kind: e.Kind, Id: e.ResourceId, Name: e.Name, ElementIds: e.ElementIds, Reason: e.Defect}
			if e.DefectSince != nil {
				defect.Since = *e.DefectSince
			}
			result[e.DeploymentId] = append(result[e.DeploymentId], defect)
		}
	}
	return result, nil
}

// DefectiveDeploymentsOf lists the deployments of an owner whose current version has a defective
// direct entry, ordered by name and id (SNRGY-3936).
func (this *Tx) DefectiveDeploymentsOf(owner string) (result []model.Deployment, err error) {
	rows, err := this.query("SELECT "+deploymentColumns+" FROM deployments WHERE owner = ? AND defective_since > 0 ORDER BY name, id", owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, d)
	}
	return result, rows.Err()
}

// DefectEnding records the running instances of a deployment version a defective entry ended,
// for the next notification of the owner (SNRGY-3936).
type DefectEnding struct {
	Id           string
	Owner        string
	DeploymentId string
	Name         string
	Namespace    string
	Version      int
	Kind         string
	ResourceId   string
	ResourceName string
	Reason       string
	Instances    int
	EndedAt      time.Time
}

// InsertDefectEnding records instances a defect ended.
func (this *Tx) InsertDefectEnding(e DefectEnding) error {
	_, err := this.exec("INSERT INTO defect_endings (id, owner, deployment_id, name, namespace, version, kind, resource_id, resource_name, reason, instances, ended_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		e.Id, e.Owner, e.DeploymentId, e.Name, e.Namespace, e.Version, e.Kind, e.ResourceId, e.ResourceName, e.Reason, e.Instances, millis(e.EndedAt))
	return err
}

// TakeDefectEndings reads and removes the endings of an owner, in the order they happened.
func (this *Tx) TakeDefectEndings(owner string) (result []DefectEnding, err error) {
	rows, err := this.query("SELECT id, owner, deployment_id, name, namespace, version, kind, resource_id, resource_name, reason, instances, ended_at FROM defect_endings WHERE owner = ? ORDER BY ended_at, id", owner)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e DefectEnding
		var at int64
		if err = rows.Scan(&e.Id, &e.Owner, &e.DeploymentId, &e.Name, &e.Namespace, &e.Version, &e.Kind, &e.ResourceId, &e.ResourceName, &e.Reason, &e.Instances, &at); err != nil {
			rows.Close()
			return nil, err
		}
		e.EndedAt = fromMillis(at)
		result = append(result, e)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, e := range result {
		if _, err = this.exec("DELETE FROM defect_endings WHERE id = ?", e.Id); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// RunningInstancesOfVersion lists the running instances of one version of a deployment.
func (this *Tx) RunningInstancesOfVersion(deploymentId string, version int) (result []string, err error) {
	rows, err := this.query("SELECT id FROM instances WHERE deployment_id = ? AND deployment_version = ? AND state = ? ORDER BY id", deploymentId, version, string(model.StateRunning))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}
