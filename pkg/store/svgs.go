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

// VersionWithoutSvg is a model or deployment version stored without an SVG.
type VersionWithoutSvg struct {
	Id      string
	Version int
	Xml     string
}

// SvgTable names a table of versions with an SVG column.
type SvgTable struct {
	name     string
	idColumn string
}

var (
	ModelVersionSvgs      = SvgTable{name: "model_versions", idColumn: "model_id"}
	DeploymentVersionSvgs = SvgTable{name: "deployment_versions", idColumn: "deployment_id"}
)

func (this SvgTable) String() string { return this.name }

// VersionsWithoutSvg pages through the versions of a table whose SVG is empty, after the
// version (afterId, afterVersion) in the order of id and version.
func (this *Tx) VersionsWithoutSvg(table SvgTable, afterId string, afterVersion int, limit int) (result []VersionWithoutSvg, err error) {
	rows, err := this.query("SELECT "+table.idColumn+", version, xml FROM "+table.name+" WHERE TRIM(svg) = '' AND ("+
		table.idColumn+" > ? OR ("+table.idColumn+" = ? AND version > ?)) ORDER BY "+table.idColumn+", version LIMIT ?",
		afterId, afterId, afterVersion, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v VersionWithoutSvg
		if err = rows.Scan(&v.Id, &v.Version, &v.Xml); err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}

// FillSvg stores the SVG of a version that still has none; a version that got one meanwhile
// keeps it. It reports whether the version changed.
func (this *Tx) FillSvg(table SvgTable, id string, version int, svg string) (bool, error) {
	result, err := this.exec("UPDATE "+table.name+" SET svg = ? WHERE "+table.idColumn+" = ? AND version = ? AND TRIM(svg) = ''",
		svg, id, version)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}
