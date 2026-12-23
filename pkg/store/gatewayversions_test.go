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
	"fmt"
	"slices"
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/store/storetest"
)

// The cloud knows the instances of a gateway only from its change stream. While the cloud has not
// taken all of it, e.g. right after an import that asked the gateway for everything again
// (SNRGY-5066), an older version of a deployment of the gateway without instance in the cloud
// may still have instances there and stays; once the stream is taken, it goes (DEP-04).
func TestAnOlderVersionOfAGatewayStaysUntilItsInstancesAreKnown(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		versions := func(tx *store.Tx) ([]int, error) {
			page, err := tx.ListDeploymentVersions("d", model.PageOptions{})
			result := []int{}
			for _, v := range page.Items {
				result = append(result, v.Version)
			}
			slices.Sort(result)
			return result, err
		}
		tx(t, s, func(tx *store.Tx) error {
			if err := tx.InsertDeployment(model.Deployment{Id: "d", Namespace: "processes", Name: "d", Owner: "alice", Version: 3, NetworkId: "hub", CreatedAt: t0, UpdatedAt: t0}); err != nil {
				return err
			}
			for version := 1; version <= 3; version++ {
				if err := tx.InsertDeploymentVersion(model.DeploymentVersion{DeploymentId: "d", Version: version, Xml: "<x/>", CreatedAt: t0}); err != nil {
					return err
				}
			}
			for _, state := range []struct {
				exists        bool
				latest, acked int64
				keepsVersions bool
				description   string
			}{
				{false, 0, 0, true, "a gateway that never reported"},
				{true, 0, 0, true, "a gateway without change stream yet"},
				{true, 7, 0, true, "a gateway asked for everything again"},
				{true, 7, 5, true, "a gateway whose stream is not taken"},
			} {
				if state.exists {
					n, err := tx.LockNetwork("hub", t0)
					if err != nil {
						return err
					}
					n.Latest, n.Acked = state.latest, state.acked
					if err = tx.UpdateNetwork(n); err != nil {
						return err
					}
				}
				if err := tx.RemoveUnusedVersions("", nil, t0); err != nil {
					return err
				}
				if got, err := versions(tx); err != nil || !slices.Equal(got, []int{1, 2, 3}) {
					return fmt.Errorf("%v keeps its versions: %v %v", state.description, got, err)
				}
			}
			n, err := tx.LockNetwork("hub", t0)
			if err != nil {
				return err
			}
			n.Latest, n.Acked = 7, 7
			if err = tx.UpdateNetwork(n); err != nil {
				return err
			}
			if err = tx.RemoveUnusedVersions("", nil, t0); err != nil {
				return err
			}
			if got, err := versions(tx); err != nil || !slices.Equal(got, []int{3}) {
				return fmt.Errorf("once the stream is taken, unused versions go: %v %v", got, err)
			}
			return nil
		})
	})
}
