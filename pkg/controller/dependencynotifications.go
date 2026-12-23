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
	"fmt"
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/engine"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/google/uuid"
)

// The owner of a deployment that became defective, or whose running instances a defect ended,
// gets one notification listing every defective deployment of the owner with its defects
// (SNRGY-3936, NOTIFY_OWNER_ON_LOST_ACCESS). It is a state: its tag makes a later one replace it,
// queued or shown. The instances a defect ended since are events, which such a replacement would
// hide; they go in a second notification without tag, built at the same time, once. A change only queues it in dependency_refreshes, due
// a short time after the first change; it is built when it is due. So the changes until then,
// made in several deployments and transactions, possibly by several replicas, become one
// notification with what is defective at that time, and a repair meanwhile is left out. Building
// it in the transaction of each change instead would let two transactions that change two
// deployments of the same owner at the same time each list only its own one.

// kindOwners queues the notification of an owner in dependency_refreshes, by user id
const kindOwners = store.OwnerNotifications

// ownerNotificationDelay is how long after the first change the notification of an owner is
// built, so that a change and the instances its confirmation ends a few seconds later are one
const ownerNotificationDelay = time.Minute

// ownerNotificationTag lets the notifier replace the previous notification of the owner about
// defective deployments, and the queue keep only the newest
const ownerNotificationTag = "automation-engine-defective-deployments"

// notifyOwner queues the notification of owner, unless it is switched off; a notification already
// queued keeps its earlier due time
func (this *Controller) notifyOwner(tx *store.Tx, owner string, now time.Time) error {
	if !this.dependencies.settings.NotifyOwners || owner == "" {
		return nil
	}
	return tx.EnqueueDependencyRefresh(kindOwners, owner, now.Add(ownerNotificationDelay), false)
}

// notifyEnding records the instances of a version that a defective entry ended and queues the
// notification of the owner, which names them also when the current version of the deployment is
// usable, e.g. for instances that drained on an older version (DEP-17)
func (this *Controller) notifyEnding(tx *store.Tx, d model.Deployment, version int, e store.Dependency, ended int, now time.Time) error {
	if !this.dependencies.settings.NotifyOwners || d.Owner == "" {
		return nil
	}
	err := tx.InsertDefectEnding(store.DefectEnding{Id: uuid.NewString(), Owner: d.Owner, DeploymentId: d.Id, Name: d.Name, Namespace: d.Namespace, Version: version,
		Kind: e.Kind, ResourceId: e.ResourceId, ResourceName: e.Name, Reason: e.Defect, Instances: ended, EndedAt: now})
	if err != nil {
		return err
	}
	return this.notifyOwner(tx, d.Owner, now)
}

// sendOwnerNotification queues the notification of the owner claimed names with the deployments
// of the owner that are defective now, none if there is none, and one without tag with the
// instances defects ended since the last one, none if there is none. A change after the claim
// leaves both to the next run.
func (this *Controller) sendOwnerNotification(ctx context.Context, claimed store.DependencyRefresh, now time.Time) error {
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		if ok, err := current(tx, claimed); err != nil || !ok {
			if err != nil {
				return err
			}
			return tx.FinishDependencyRefresh(claimed, nil, 0)
		}
		deployments, err := tx.DefectiveDeploymentsOf(claimed.ResourceId)
		if err != nil {
			return err
		}
		endings, err := tx.TakeDefectEndings(claimed.ResourceId)
		if err != nil {
			return err
		}
		if len(deployments) > 0 {
			ids := make([]string, 0, len(deployments))
			for _, d := range deployments {
				ids = append(ids, d.Id)
			}
			defects, err := tx.DeploymentDefects(ids)
			if err != nil {
				return err
			}
			err = tx.InsertNotification(store.Notification{Id: uuid.NewString(), UserId: claimed.ResourceId, Title: "Deployments with missing dependencies",
				Message: defectsMessage(deployments, defects), Topic: engine.NotificationTopic, Tag: ownerNotificationTag, CreatedAt: now})
			if err != nil {
				return err
			}
		}
		if len(endings) > 0 {
			err = tx.InsertNotification(store.Notification{Id: uuid.NewString(), UserId: claimed.ResourceId, Title: "Instances ended by missing dependencies",
				Message: endingsMessage(endings), Topic: engine.NotificationTopic, CreatedAt: now})
			if err != nil {
				return err
			}
		}
		return tx.FinishDependencyRefresh(claimed, nil, 0)
	})
}

// defectsMessage lists the deployments with their defects, one line each
func defectsMessage(deployments []model.Deployment, defects map[string][]model.Defect) string {
	var b strings.Builder
	b.WriteString("These deployments miss something they depend on and start no new instance until it is usable again.\n")
	for _, d := range deployments {
		var parts []string
		for _, defect := range defects[d.Id] {
			name := defect.Id
			if defect.Name != "" {
				name = fmt.Sprintf("%v (%v)", defect.Name, defect.Id)
			}
			parts = append(parts, fmt.Sprintf("%v %v %v", kindText(defect.Kind), name, reasonText(defect.Reason)))
		}
		gateway := ""
		if d.NetworkId != "" {
			// a gateway does not know the mark (DEP-14)
			gateway = ", on a gateway, which still starts it"
		}
		fmt.Fprintf(&b, "\n%v (%v, %v%v): %v", d.Name, d.Namespace, d.Id, gateway, strings.Join(parts, "; "))
	}
	return b.String()
}

// endingsMessage lists the instances defects ended, one line per version and defect
func endingsMessage(endings []store.DefectEnding) string {
	var b strings.Builder
	b.WriteString("Running instances ended with an incident, because something they depend on is not usable any more.\n")
	for _, e := range endings {
		name := e.ResourceId
		if e.ResourceName != "" {
			name = fmt.Sprintf("%v (%v)", e.ResourceName, e.ResourceId)
		}
		fmt.Fprintf(&b, "\n%v (%v, %v), version %v: %v instances, %v %v %v", e.Name, e.Namespace, e.DeploymentId, e.Version, e.Instances, kindText(e.Kind), name, reasonText(e.Reason))
	}
	return b.String()
}

func kindText(kind string) string {
	switch kind {
	case model.ResourceKindDevices:
		return "device"
	case model.ResourceKindDeviceGroups:
		return "device group"
	}
	return kind
}

func reasonText(reason string) string {
	switch reason {
	case model.DefectDeleted:
		return "was deleted"
	case model.DefectNoAccess:
		return "may no longer be used by you"
	case model.DefectNoUsableMember:
		return "has no device you may use"
	case model.DefectEmpty:
		return "has no device"
	}
	return reason
}
