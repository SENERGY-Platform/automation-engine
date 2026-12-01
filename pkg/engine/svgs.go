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
	"context"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
)

// the tables whose versions get a missing SVG drawn, in this order
var svgTables = []store.SvgTable{store.ModelVersionSvgs, store.DeploymentVersionSvgs}

const svgBatch = 50

// svgBackfill is the progress of drawing missing SVGs since the start of the engine
type svgBackfill struct {
	// index in svgTables; len(svgTables) when every table was gone through
	table   int
	id      string
	version int
	filled  int
	skipped int
}

// fillMissingSvgs draws the SVG of model and deployment versions stored without one, for a
// batch per housekeeping pass, until it went through every table once. Models and deployments
// stored since get their SVG when they are written; this covers what came before, imports of
// the migration and deployments a gateway received from an older cloud. A version that cannot
// be drawn (no BPMN or no diagram) is skipped, the next start of the engine tries it again.
// Replicas may draw the same version; only the first one stores it.
func (this *Engine) fillMissingSvgs(ctx context.Context) error {
	progress := &this.svgs
	if progress.table >= len(svgTables) {
		return nil
	}
	table := svgTables[progress.table]
	var versions []store.VersionWithoutSvg
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		versions, err = tx.VersionsWithoutSvg(table, progress.id, progress.version, svgBatch)
		return err
	})
	if err != nil {
		return err
	}
	svgs := make([]string, len(versions))
	for i, v := range versions {
		svgs[i], _ = bpmn.RenderSvg(v.Xml)
	}
	filled, skipped := 0, 0
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		filled, skipped = 0, 0
		for i, v := range versions {
			if svgs[i] == "" {
				skipped++
				continue
			}
			changed, err := tx.FillSvg(table, v.Id, v.Version, svgs[i])
			if err != nil {
				return err
			}
			if changed {
				filled++
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	progress.filled += filled
	progress.skipped += skipped
	if len(versions) > 0 {
		last := versions[len(versions)-1]
		progress.id, progress.version = last.Id, last.Version
	}
	if len(versions) < svgBatch {
		if progress.filled+progress.skipped > 0 {
			this.logger.Info("drew the missing svgs of stored versions", "table", table.String(), "filled", progress.filled,
				"skipped_without_diagram", progress.skipped, "svg_generator", bpmn.SvgGeneratorVersion)
		}
		*progress = svgBackfill{table: progress.table + 1}
	}
	return nil
}
