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

package store_test

import (
	"slices"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/store/storetest"
)

// The start of a pending instance is due only once the gateway acknowledged the current version
// of its deployment, in both dialects (SNRGY-5158).
func TestDueDesiredHoldsStartsBackUntilTheirDeploymentIsApplied(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
		due := func() (result []string) {
			t.Helper()
			err := s.Tx(ctx, func(tx *store.Tx) error {
				list, err := tx.DueDesired(now.Add(-time.Minute), now.Add(-time.Hour), 500)
				for _, d := range list {
					result = append(result, d.Kind+"/"+d.Id)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		var deployment int64
		err := s.Tx(ctx, func(tx *store.Tx) (err error) {
			n, err := tx.LockNetwork("hub-1", now)
			if err != nil {
				return err
			}
			n.Compatible, n.LastContact = true, now
			if err = tx.UpdateNetwork(n); err != nil {
				return err
			}
			if err = tx.InsertDeployment(model.Deployment{Id: "d1", Namespace: "processes", Name: "d", Owner: "alice", Version: 1, NetworkId: "hub-1", CreatedAt: now, UpdatedAt: now}); err != nil {
				return err
			}
			for id, state := range map[string]model.InstanceState{"pending": model.StatePending, "running": model.StateRunning} {
				inst := model.Instance{Id: id, Namespace: "processes", Owner: "alice", DeploymentId: "d1", DeploymentVersion: 1, State: state, NetworkId: "hub-1", CreatedAt: now, StartedAt: now, LastActivityAt: now}
				if err = tx.InsertInstance(store.Instance{Instance: inst, ActivityMinSeq: 1}); err != nil {
					return err
				}
				if _, err = tx.Desire("hub-1", "instance", id, false, map[string]any{}, now); err != nil {
					return err
				}
			}
			deployment, err = tx.Desire("hub-1", "deployment", "d1", false, map[string]any{}, now)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := due(); !slices.Equal(got, []string{"deployment/d1", "instance/running"}) {
			t.Fatalf("the start of the pending instance waits for its deployment: %v", got)
		}
		err = s.Tx(ctx, func(tx *store.Tx) error {
			return tx.SetDesiredApplied("hub-1", "deployment", "d1", deployment, "", now)
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := due(); !slices.Equal(got, []string{"instance/pending", "instance/running"}) {
			t.Fatalf("once the deployment is applied, the start is due: %v", got)
		}
	})
}
