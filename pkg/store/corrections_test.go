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
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/store/storetest"
)

// Descriptions of an engine before senergy:corrections get the column with the default empty,
// which ignores corrections: the migration changes nothing for a process already deployed.
func TestMigrationOfCorrectionsKeepsExistingDescriptionsIgnoringThem(t *testing.T) {
	backends := []struct {
		name string
		open func(t *testing.T) (store.Dialect, string)
	}{
		{"sqlite", func(t *testing.T) (store.Dialect, string) { return store.SQLite, storetest.MemoryDsn() }},
		{"postgres", func(t *testing.T) (store.Dialect, string) {
			_, dsn := storetest.OpenPostgresDsn(t)
			return store.Postgres, dsn
		}},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			dialect, dsn := backend.open(t)
			open := func() *store.Store {
				s, err := store.Open(ctx, dialect, dsn)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				return s
			}
			// the first connection keeps the in-memory SQLite database alive
			older := open()
			tx(t, older, func(tx *store.Tx) error {
				if err := seedInstance(tx, "d1", "i1"); err != nil {
					return err
				}
				descriptions := []model.EventDescription{{Id: "e1", DeploymentId: "d1", Version: 1, ElementId: "a", Namespace: "processes", Owner: "alice", MessageName: "d1_a", DeviceId: "x", ServiceId: "s", Topic: "t1", Script: "true", ValueVariable: "v"}}
				if err := tx.ReplaceEventDescriptions("d1", 1, descriptions, nil, t0); err != nil {
					return err
				}
				// the state before the migration
				if err := store.ExecForTest(tx, "ALTER TABLE event_descriptions DROP COLUMN corrections"); err != nil {
					return err
				}
				return store.ExecForTest(tx, "DELETE FROM schema_migrations WHERE version = 29")
			})
			migrated := open()
			tx(t, migrated, func(tx *store.Tx) error {
				all, _, _, err := tx.EventDescriptionsSince(0)
				if err != nil || len(all) != 1 || all[0].Id != "e1" || all[0].Corrections != "" {
					return fmt.Errorf("an existing description ignores corrections: %+v %v", all, err)
				}
				return nil
			})
		})
	}
}
