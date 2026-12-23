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
	"errors"
	"slices"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/google/uuid"
)

// OwnerNotifications is the kind of the rows that queue the notification of an owner about
// defective deployments, by user id (SNRGY-3936)
const OwnerNotifications = "owners"

// DependencyRefresh is a device group or device whose entries in dependency lists are read again,
// with what earlier reads learned about it (DEP-13, DEP-14).
type DependencyRefresh struct {
	Kind       string
	ResourceId string
	// nil: no read is due, the row only keeps state
	DueAt        *time.Time
	ClaimedUntil time.Time
	// grows with every enqueue; a read is written only while it is unchanged
	Generation int64
	Attempts   int
	// no message asked for the read
	Quiet bool
	// the first 404 of the reads since the last successful one
	MissingSince *time.Time
	// confirmed deleted, by a DELETE message or a second 404 after the recheck interval
	DeletedAt *time.Time
}

const dependencyRefreshColumns = "kind, resource_id, due_at, claimed_until, generation, attempts, quiet, missing_since, deleted_at"

func scanDependencyRefresh(row interface{ Scan(...any) error }) (r DependencyRefresh, err error) {
	var due sql.NullInt64
	var claimed, missing, deleted int64
	var quiet int
	err = row.Scan(&r.Kind, &r.ResourceId, &due, &claimed, &r.Generation, &r.Attempts, &quiet, &missing, &deleted)
	r.DueAt = fromNullMillis(due)
	r.ClaimedUntil = fromMillis(claimed)
	r.Quiet = quiet == 1
	if missing > 0 {
		at := fromMillis(missing)
		r.MissingSince = &at
	}
	if deleted > 0 {
		at := fromMillis(deleted)
		r.DeletedAt = &at
	}
	return r, err
}

// EnqueueDependencyRefresh makes a read of a device group or device due at due, or earlier if it
// is due earlier already; many messages for the same resource become one read. A read that a
// message asks for is not quiet, and an enqueue during a running read makes that read discard
// what it learned, so that the last read wins.
func (this *Tx) EnqueueDependencyRefresh(kind string, resourceId string, due time.Time, quiet bool) error {
	_, err := this.exec("INSERT INTO dependency_refreshes (kind, resource_id, due_at, generation, quiet) VALUES (?, ?, ?, 1, ?) "+
		"ON CONFLICT (kind, resource_id) DO UPDATE SET "+
		"due_at = CASE WHEN dependency_refreshes.due_at IS NULL OR dependency_refreshes.due_at > excluded.due_at THEN excluded.due_at ELSE dependency_refreshes.due_at END, "+
		"generation = dependency_refreshes.generation + 1, "+
		"quiet = CASE WHEN excluded.quiet < dependency_refreshes.quiet THEN excluded.quiet ELSE dependency_refreshes.quiet END",
		kind, resourceId, millis(due), boolInt(quiet))
	return err
}

// GetDependencyRefresh reads the state of a device group or device; found is false without one.
func (this *Tx) GetDependencyRefresh(kind string, resourceId string) (r DependencyRefresh, found bool, err error) {
	return this.getDependencyRefresh(kind, resourceId, false)
}

// getDependencyRefresh is GetDependencyRefresh; lock holds the row until the transaction ends
func (this *Tx) getDependencyRefresh(kind string, resourceId string, lock bool) (r DependencyRefresh, found bool, err error) {
	r, err = scanDependencyRefresh(this.queryRow("SELECT "+dependencyRefreshColumns+" FROM dependency_refreshes WHERE kind = ? AND resource_id = ?"+this.forUpdate(lock), kind, resourceId))
	if errors.Is(err, sql.ErrNoRows) {
		return DependencyRefresh{Kind: kind, ResourceId: resourceId}, false, nil
	}
	return r, err == nil, err
}

// ClaimDependencyRefreshes takes due reads until until: another replica skips them, and an
// enqueue meanwhile does not make them due before the claim ends. A claim raises the generation,
// so that a replica whose claim ran out writes nothing once another one claimed the read. Reads a
// message asked for come before quiet ones, e.g. the periodic reads of defective entries.
func (this *Tx) ClaimDependencyRefreshes(now time.Time, until time.Time, limit int) (result []DependencyRefresh, err error) {
	rows, err := this.query("UPDATE dependency_refreshes SET claimed_until = ?, generation = generation + 1 WHERE (kind, resource_id) IN "+
		"(SELECT kind, resource_id FROM dependency_refreshes WHERE due_at IS NOT NULL AND due_at <= ? AND claimed_until <= ? ORDER BY quiet, due_at LIMIT ?"+this.skipLocked()+") "+
		"RETURNING "+dependencyRefreshColumns, millis(until), millis(now), millis(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanDependencyRefresh(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	slices.SortFunc(result, func(a, b DependencyRefresh) int {
		if a.Quiet != b.Quiet {
			return boolInt(a.Quiet) - boolInt(b.Quiet)
		}
		return a.DueAt.Compare(*b.DueAt)
	})
	return result, rows.Err()
}

// FinishDependencyRefresh ends the claim of claimed. next is when to read again, nil for not
// again unless enqueued meanwhile; a newer enqueue keeps its due time. A row without due read and
// without state goes. The row is locked from the read of its generation on, so that an enqueue
// that commits meanwhile is not overwritten (Postgres read committed); SQLite transactions are
// exclusive.
func (this *Tx) FinishDependencyRefresh(claimed DependencyRefresh, next *time.Time, attempts int) error {
	current, found, err := this.getDependencyRefresh(claimed.Kind, claimed.ResourceId, true)
	if err != nil || !found {
		return err
	}
	due, quiet := current.DueAt, current.Quiet
	switch {
	case current.Generation == claimed.Generation:
		due = next
		if next == nil {
			quiet = true
		}
	case next != nil && (due == nil || due.After(*next)):
		due = next
	}
	if _, err = this.exec("UPDATE dependency_refreshes SET claimed_until = 0, attempts = ?, due_at = ?, quiet = ? WHERE kind = ? AND resource_id = ?",
		attempts, nullMillis(due), boolInt(quiet), claimed.Kind, claimed.ResourceId); err != nil {
		return err
	}
	return this.removeEmptyDependencyRefresh(claimed.Kind, claimed.ResourceId)
}

func (this *Tx) removeEmptyDependencyRefresh(kind string, resourceId string) error {
	_, err := this.exec("DELETE FROM dependency_refreshes WHERE kind = ? AND resource_id = ? AND due_at IS NULL AND claimed_until = 0 AND missing_since = 0 AND deleted_at = 0", kind, resourceId)
	return err
}

// SetDependencyResourceState records what reads learned: the first 404 since the last
// successful read and the confirmed deletion, nil for none.
func (this *Tx) SetDependencyResourceState(kind string, resourceId string, missingSince *time.Time, deletedAt *time.Time) error {
	var missing, deleted int64
	if missingSince != nil {
		missing = millis(*missingSince)
	}
	if deletedAt != nil {
		deleted = millis(*deletedAt)
	}
	_, err := this.exec("INSERT INTO dependency_refreshes (kind, resource_id, missing_since, deleted_at) VALUES (?, ?, ?, ?) "+
		"ON CONFLICT (kind, resource_id) DO UPDATE SET missing_since = excluded.missing_since, deleted_at = excluded.deleted_at", kind, resourceId, missing, deleted)
	if err != nil {
		return err
	}
	return this.removeEmptyDependencyRefresh(kind, resourceId)
}

// DeletedResources names those of ids of a kind whose deletion is confirmed.
func (this *Tx) DeletedResources(kind string, ids []string) (map[string]bool, error) {
	result := map[string]bool{}
	for _, chunk := range chunks(ids) {
		w := &where{}
		w.add("kind = ?", kind)
		w.in("resource_id", chunk)
		w.add("deleted_at > 0")
		rows, err := this.query("SELECT resource_id FROM dependency_refreshes"+w.String(), w.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			result[id] = true
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// DefectiveResources lists the device groups and devices that a direct entry of any version
// names as defective, and the device groups with a defective member, ordered by kind and id.
func (this *Tx) DefectiveResources() (result []model.SelectedResource, err error) {
	rows, err := this.query("SELECT kind, resource_id FROM dependencies WHERE parent_id = '' AND defect <> '' AND kind IN (?, ?) "+
		"UNION SELECT p.kind, p.resource_id FROM dependencies m JOIN dependencies p ON p.id = m.parent_id WHERE m.defect <> '' ORDER BY 1, 2",
		model.ResourceKindDeviceGroups, model.ResourceKindDevices)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r model.SelectedResource
		if err = rows.Scan(&r.Kind, &r.Id); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

// UnobservedSelectedDevices lists the devices that a direct entry of a selection names whose
// right has never been read, e.g. in a list an engine before SNRGY-3936 wrote, ordered by id.
func (this *Tx) UnobservedSelectedDevices() (result []string, err error) {
	rows, err := this.query("SELECT DISTINCT resource_id FROM dependencies WHERE parent_id = '' AND kind = ? AND source = ? AND observed_at = 0 ORDER BY 1",
		model.ResourceKindDevices, model.DependencySelection)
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

// HasDependenciesOn reports whether an entry names the resource; with direct only a direct one,
// otherwise also a member of a group.
func (this *Tx) HasDependenciesOn(kind string, resourceId string, direct bool) (bool, error) {
	query := "SELECT COUNT(*) FROM dependencies WHERE kind = ? AND resource_id = ?"
	if direct {
		query += " AND parent_id = ''"
	}
	n, err := this.count(query, kind, resourceId)
	return n > 0, err
}

// ClaimDependencyRecheck reports whether this replica queues the periodic read of defective
// entries now: once per interval for all replicas together.
func (this *Tx) ClaimDependencyRecheck(now time.Time, interval time.Duration) (bool, error) {
	return this.claimCounter("dependency_recheck", now, interval)
}

// ClaimDependencyAccessCheck reports whether this replica runs an occurrence of the schedule of
// the read of every device and device group of the lists: the counter keeps the last occurrence
// run, so that of the replicas exactly one runs each, and none an earlier one (SNRGY-3936).
func (this *Tx) ClaimDependencyAccessCheck(occurrence time.Time) (bool, error) {
	result, err := this.exec("UPDATE counters SET value = ? WHERE name = 'dependency_access_check' AND value < ?", millis(occurrence), millis(occurrence))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (this *Tx) claimCounter(name string, now time.Time, interval time.Duration) (bool, error) {
	result, err := this.exec("UPDATE counters SET value = ? WHERE name = ? AND value <= ?", millis(now), name, millis(now.Add(-interval)))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// DirectResources lists the device groups and devices that a direct entry of any version names,
// ordered by kind and id (SNRGY-3936).
func (this *Tx) DirectResources() (result []model.SelectedResource, err error) {
	rows, err := this.query("SELECT DISTINCT kind, resource_id FROM dependencies WHERE parent_id = '' AND kind IN (?, ?) ORDER BY 1, 2",
		model.ResourceKindDeviceGroups, model.ResourceKindDevices)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r model.SelectedResource
		if err = rows.Scan(&r.Kind, &r.Id); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

// RemoveUnlistedDependencyRefreshes removes the state of resources that no entry names any more
// and whose read is not due.
func (this *Tx) RemoveUnlistedDependencyRefreshes() error {
	_, err := this.exec("DELETE FROM dependency_refreshes WHERE due_at IS NULL AND claimed_until = 0 AND NOT EXISTS " +
		"(SELECT 1 FROM dependencies e WHERE e.kind = dependency_refreshes.kind AND e.resource_id = dependency_refreshes.resource_id)")
	return err
}

// Member is a device of a device group with its defect, empty while the owner may use it.
type Member struct {
	DeviceId string
	Defect   string
}

// SyncMembers sets the members of the entry of a device group: members that stay are kept, only
// those that come or go and changed defects are written; a defect keeps its time while it stays.
// It reports whether anything changed.
func (this *Tx) SyncMembers(parent Dependency, members []Member, now time.Time) (bool, error) {
	current, err := this.scanDependencies("SELECT "+dependencyColumns+" FROM dependencies WHERE deployment_id = ? AND version = ? AND parent_id = ?", parent.DeploymentId, parent.Version, parent.Id)
	if err != nil {
		return false, err
	}
	changed := false
	for _, m := range current {
		if !slices.ContainsFunc(members, func(n Member) bool { return n.DeviceId == m.ResourceId }) {
			if _, err = this.exec("DELETE FROM dependencies WHERE id = ?", m.Id); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	for _, n := range members {
		i := slices.IndexFunc(current, func(m Dependency) bool { return m.ResourceId == n.DeviceId })
		if i >= 0 {
			m := current[i]
			if m.Defect == n.Defect {
				continue
			}
			m.Defect, m.DefectSince, m.UpdatedAt = n.Defect, nil, now
			if n.Defect != "" {
				since := now
				m.DefectSince = &since
			}
			if err = this.UpdateDependency(m); err != nil {
				return changed, err
			}
			changed = true
			continue
		}
		m := Dependency{DeploymentId: parent.DeploymentId, Version: parent.Version, ParentId: parent.Id,
			Dependency: model.Dependency{Id: uuid.NewString(), Kind: model.ResourceKindDevices, ResourceId: n.DeviceId, Source: parent.Source, Defect: n.Defect, UpdatedAt: now}}
		if n.Defect != "" {
			since := now
			m.DefectSince = &since
		}
		if err = this.insertDependency(m); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// PreviousDependencies reads the list a rebuild of a version takes over what it does not learn
// itself: that of the version, or, while it has none, that of the newest older version with one.
func (this *Tx) PreviousDependencies(deploymentId string, version int) ([]Dependency, error) {
	var latest sql.NullInt64
	err := this.queryRow("SELECT MAX(version) FROM dependencies WHERE deployment_id = ? AND version <= ?", deploymentId, version).Scan(&latest)
	if err != nil || !latest.Valid {
		return nil, err
	}
	return this.Dependencies(deploymentId, int(latest.Int64))
}
