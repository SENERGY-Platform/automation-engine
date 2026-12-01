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

package engine

import (
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
)

// Versions stored without SVG get one in the housekeeping, more than one batch of them; an SVG
// of the designer stays, a version that cannot be drawn is skipped without holding up the rest,
// and a second pass changes nothing.
func TestMissingSvgsAreDrawnInTheHousekeeping(t *testing.T) {
	run(t, func(t *testing.T, h *harness) {
		var deployments []string
		for range svgBatch + 3 {
			deployments = append(deployments, h.deploy(waitProcess()))
		}
		now := h.now()
		err := h.s.Tx(ctx, func(tx *store.Tx) error {
			for _, m := range []model.Model{{Id: "drawn", Version: 2}, {Id: "broken", Version: 1}} {
				m.Namespace, m.Name, m.Owner, m.CreatedAt, m.UpdatedAt = "processes", m.Id, "owner", now, now
				if err := tx.InsertModel(m); err != nil {
					return err
				}
			}
			for _, v := range []model.ModelVersion{
				{ModelId: "broken", Version: 1, Xml: "<not-bpmn/>"},
				{ModelId: "drawn", Version: 1, Xml: waitProcess(), Svg: " "},
				{ModelId: "drawn", Version: 2, Xml: waitProcess(), Svg: "<svg>designer</svg>"},
			} {
				v.CreatedAt = now
				if err := tx.InsertModelVersion(v); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		pass := func() {
			for range 10 {
				if err := h.e.fillMissingSvgs(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if h.e.svgs.table != len(svgTables) {
				t.Fatalf("not through all tables after 10 passes: %+v", h.e.svgs)
			}
		}
		pass()
		var drawn, designer, broken model.ModelVersion
		svgs := map[string]string{}
		err = h.s.Tx(ctx, func(tx *store.Tx) (err error) {
			if drawn, err = tx.GetModelVersion("drawn", 1); err != nil {
				return err
			}
			if designer, err = tx.GetModelVersion("drawn", 2); err != nil {
				return err
			}
			if broken, err = tx.GetModelVersion("broken", 1); err != nil {
				return err
			}
			for _, id := range deployments {
				v, err := tx.GetDeploymentVersion(id, 1)
				if err != nil {
					return err
				}
				svgs[id] = v.Svg
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if bpmn.GeneratedSvgVersion(drawn.Svg) != bpmn.SvgGeneratorVersion {
			t.Errorf("a model version with a blank svg gets one: %.200v", drawn.Svg)
		}
		if designer.Svg != "<svg>designer</svg>" || broken.Svg != "" {
			t.Errorf("an svg of the designer stays, a broken model gets none: %q %q", designer.Svg, broken.Svg)
		}
		for id, svg := range svgs {
			if bpmn.GeneratedSvgVersion(svg) != bpmn.SvgGeneratorVersion {
				t.Errorf("deployment %v without svg: %.100v", id, svg)
			}
		}

		// what a replica drew meanwhile is not overwritten
		err = h.s.Tx(ctx, func(tx *store.Tx) error {
			changed, err := tx.FillSvg(store.ModelVersionSvgs, "drawn", 2, "<svg>other</svg>")
			if err == nil && changed {
				t.Error("an svg is only filled where none is")
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}

		h.e.svgs = svgBackfill{}
		pass()
		var again model.ModelVersion
		if err = h.s.Tx(ctx, func(tx *store.Tx) (err error) { again, err = tx.GetModelVersion("drawn", 1); return err }); err != nil {
			t.Fatal(err)
		}
		if again.Svg != drawn.Svg {
			t.Error("a second pass changes a drawn svg")
		}
	})
}
