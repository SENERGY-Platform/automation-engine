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

package fogsync_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/fogsync"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/mqtt"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
)

// held is a cloud with deployment d1 on hub-1 and instances of it, in contact with the gateway
type held struct {
	t          *testing.T
	cloud      *fogsync.Cloud
	store      *store.Store
	broker     *mqtt.Memory
	now        *time.Time
	deployment int64
}

func newHeld(t *testing.T) *held {
	c, s, broker, now := newCloud(t)
	h := &held{t: t, cloud: c, store: s, broker: broker, now: now}
	err := s.Tx(ctx, func(tx *store.Tx) (err error) {
		return tx.InsertDeployment(model.Deployment{Id: "d1", Namespace: "processes", Name: "d", Owner: "alice", Version: 1, NetworkId: "hub-1", CreatedAt: *now, UpdatedAt: *now})
	})
	if err != nil {
		t.Fatal(err)
	}
	h.handle(fogsync.KindStatus, fogsync.Status{Envelope: fogsync.Envelope{Protocol: fogsync.Version}, Faulty: []fogsync.FaultyDeployment{}})
	return h
}

func (this *held) handle(kind string, value any) {
	this.t.Helper()
	if err := this.cloud.Handle(ctx, "processes/hub-1/state/engine/v1/"+kind, message(this.t, value)); err != nil {
		this.t.Fatal(err)
	}
}

// desireDeployment desires a new version of d1 on the gateway
func (this *held) desireDeployment() {
	this.t.Helper()
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		this.deployment, err = tx.Desire("hub-1", fogsync.ResourceDeployment, "d1", false, fogsync.Resource{Deployment: &fogsync.DeploymentSpec{}}, *this.now)
		return err
	})
	if err != nil {
		this.t.Fatal(err)
	}
}

// instance creates an instance of d1 in a state and desires it started or stopped
func (this *held) instance(id string, state model.InstanceState, stopped bool) {
	this.t.Helper()
	err := this.store.Tx(ctx, func(tx *store.Tx) error {
		inst := model.Instance{Id: id, Namespace: "processes", Owner: "alice", DeploymentId: "d1", DeploymentVersion: 1, State: state, NetworkId: "hub-1", CreatedAt: *this.now, StartedAt: *this.now, LastActivityAt: *this.now}
		if err := tx.InsertInstance(store.Instance{Instance: inst, ActivityMinSeq: 1}); err != nil {
			return err
		}
		return this.cloud.Desire(tx, "hub-1", fogsync.Resource{Kind: fogsync.ResourceInstance, Id: id, Instance: &fogsync.InstanceSpec{DeploymentId: "d1", Owner: "alice", Stopped: stopped}})
	})
	if err != nil {
		this.t.Fatal(err)
	}
}

func (this *held) acknowledgeDeployment(error string) {
	this.t.Helper()
	this.handle(fogsync.KindDesiredAck, fogsync.Applied{Envelope: fogsync.Envelope{Protocol: fogsync.Version},
		Results: []fogsync.Result{{Kind: fogsync.ResourceDeployment, Id: "d1", Version: this.deployment, Error: error, At: *this.now}}})
}

// reconcile runs the reconciler and returns the resources it sent, as kind/id
func (this *held) reconcile() (sent []string) {
	this.t.Helper()
	before := len(this.broker.Published("processes/hub-1/cmd/engine/v1/" + fogsync.KindDesired))
	if err := this.cloud.Reconcile(ctx); err != nil {
		this.t.Fatal(err)
	}
	for _, p := range this.broker.Published("processes/hub-1/cmd/engine/v1/" + fogsync.KindDesired)[before:] {
		var desired fogsync.Desired
		if err := json.Unmarshal(p.Payload, &desired); err != nil {
			this.t.Fatal(err)
		}
		for _, r := range desired.Resources {
			sent = append(sent, r.Kind+"/"+r.Id)
		}
	}
	return sent
}

// SNRGY-5158: deployment and start go out in separate messages, possibly from different
// replicas over different connections, and a start that reached the gateway before its
// deployment failed there. The cloud sends the start only after the gateway acknowledged the
// deployment.
func TestAStartWaitsUntilTheGatewayAcknowledgedItsDeployment(t *testing.T) {
	h := newHeld(t)
	h.desireDeployment()
	h.instance("i1", model.StatePending, false)
	if sent := h.reconcile(); !slices.Equal(sent, []string{"deployment/d1"}) {
		t.Fatalf("only the deployment goes out, the start waits for it: %v", sent)
	}
	// the resend time of the deployment passes without an acknowledgement
	*h.now = h.now.Add(2 * time.Minute)
	if sent := h.reconcile(); !slices.Equal(sent, []string{"deployment/d1"}) {
		t.Fatalf("the start waits as long as the deployment is not acknowledged: %v", sent)
	}
	h.acknowledgeDeployment("")
	if sent := h.reconcile(); !slices.Equal(sent, []string{"instance/i1"}) {
		t.Fatalf("the start goes out once the gateway has the deployment: %v", sent)
	}
	var inst store.Instance
	err := h.store.Tx(ctx, func(tx *store.Tx) (err error) { inst, err = tx.GetInstance("i1", true); return err })
	if err != nil || inst.State != model.StatePending {
		t.Fatalf("the instance is pending while it waits, as for a gateway that is offline: %+v %v", inst.State, err)
	}
}

// An update of the deployment holds back the starts of new instances as well, so that they run
// the version the cloud started them with.
func TestAStartWaitsForAnUpdateOfItsDeployment(t *testing.T) {
	h := newHeld(t)
	h.desireDeployment()
	h.acknowledgeDeployment("")
	h.reconcile()
	h.desireDeployment()
	h.instance("i1", model.StatePending, false)
	if sent := h.reconcile(); !slices.Equal(sent, []string{"deployment/d1"}) {
		t.Fatalf("the start waits for the new version of the deployment: %v", sent)
	}
	h.acknowledgeDeployment("")
	if sent := h.reconcile(); !slices.Equal(sent, []string{"instance/i1"}) {
		t.Fatalf("%v", sent)
	}
}

// A deployment the gateway could not apply holds nothing back: the gateway refuses the start
// and the cloud ends the instance with an incident, see SNRGY-3689.
func TestAStartOfADeploymentTheGatewayRefusedIsSent(t *testing.T) {
	h := newHeld(t)
	h.desireDeployment()
	h.instance("i1", model.StatePending, false)
	h.reconcile()
	h.acknowledgeDeployment("namespace processes is not known on the gateway")
	if sent := h.reconcile(); !slices.Equal(sent, []string{"instance/i1"}) {
		t.Fatalf("the start goes out and the gateway decides: %v", sent)
	}
}

// Only instances that have not started on the gateway wait; the stop of a running instance
// and the deletion of an instance go out at once.
func TestOnlyStartsWaitForTheirDeployment(t *testing.T) {
	h := newHeld(t)
	h.desireDeployment()
	h.instance("running", model.StateRunning, true)
	h.instance("deleted", model.StateRunning, false)
	err := h.store.Tx(ctx, func(tx *store.Tx) error {
		return h.cloud.Desire(tx, "hub-1", fogsync.Resource{Kind: fogsync.ResourceInstance, Id: "deleted", Deleted: true})
	})
	if err != nil {
		t.Fatal(err)
	}
	sent := h.reconcile()
	slices.Sort(sent)
	if !slices.Equal(sent, []string{"deployment/d1", "instance/deleted", "instance/running"}) {
		t.Fatalf("%v", sent)
	}
}

// A start whose deployment the cloud does not desire on the gateway has nothing to wait for; the
// gateway refuses it, see SNRGY-3689.
func TestAStartWithoutItsDeploymentOnTheGatewayIsSent(t *testing.T) {
	h := newHeld(t)
	h.instance("i1", model.StatePending, false)
	if sent := h.reconcile(); !slices.Equal(sent, []string{"instance/i1"}) {
		t.Fatalf("%v", sent)
	}
}
