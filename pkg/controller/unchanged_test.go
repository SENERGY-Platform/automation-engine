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
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

// A deployment stored without SVG, before the housekeeping drew one, is unchanged by a repeated
// deploy without SVG, although the engine draws one for it; otherwise the update strategy would
// restart or stop its instances. An SVG the client sends counts.
func TestAnSvgTheEngineDrawsIsNoChangeOfItsOwn(t *testing.T) {
	d := model.Deployment{Name: "d"}
	stored := model.DeploymentVersion{Xml: "<bpmn/>"}
	resolved := resolvedDeployment{xml: "<bpmn/>", svg: withSvg("<bpmn/>", "<svg>drawn</svg>"), name: "d"}
	if !unchanged(d, stored, resolved, model.DeploymentInput{}, model.IncidentHandling{}) {
		t.Error("a drawn svg changed the deployment")
	}
	if unchanged(d, stored, resolved, model.DeploymentInput{Svg: "<svg>drawn</svg>"}, model.IncidentHandling{}) {
		t.Error("a sent svg that differs is a change")
	}
}
