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

package model

import "time"

// where the entry of a dependency list comes from (DEP-13)
const (
	// the selection of an element
	DependencySelection = "selection"
	// the model the deployment was made of
	DependencyModel = "model"
	// an id a module task names literally
	DependencyTask = "task"
)

// why an entry of a dependency list is not usable (DEP-14)
const (
	// the device, device group or resource was deleted
	DefectDeleted = "deleted"
	// the device group has members, and the owner of the deployment may use none of them
	DefectNoUsableMember = "no_usable_member"
	// the device group has no member at all (decided 2026-12-22)
	DefectEmpty = "empty"
	// the owner may not use the device or device group: for a member of a group a defect of the
	// member only, which makes the deployment defective only through no_usable_member of its
	// group; for a device or device group a selection names directly a defect of the deployment,
	// i.e. the owner lost the right the deploy requires (SNRGY-3936)
	DefectNoAccess = "no_access"
)

// Dependency is an entry of the dependency list of a deployment version (DEP-13): something the
// version fixes and needs to run. The devices of a device group are its members.
type Dependency struct {
	Id         string   `json:"id"`
	Kind       string   `json:"kind"`
	ResourceId string   `json:"resource_id"`
	Name       string   `json:"name,omitempty"`
	ElementIds []string `json:"element_ids,omitempty"`
	// selection, model or task
	Source string `json:"source"`
	// empty while the entry is usable; deleted, no_access, no_usable_member or empty for a direct
	// entry, no_access or deleted for a member of a device group, which alone makes no deployment
	// defective
	Defect      string       `json:"defect,omitempty"`
	DefectSince *time.Time   `json:"defect_since,omitempty"`
	UpdatedAt   time.Time    `json:"updated_at"`
	Members     []Dependency `json:"members,omitempty"`
}

// DependencyTree is the dependency list of a deployment version (DEP-15).
type DependencyTree struct {
	DeploymentId string       `json:"deployment_id"`
	Version      int          `json:"version"`
	Dependencies []Dependency `json:"dependencies"`
}

// Defect is a defective direct entry of the current version of a deployment (DEP-14).
type Defect struct {
	Kind       string   `json:"kind"`
	Id         string   `json:"id"`
	Name       string   `json:"name,omitempty"`
	ElementIds []string `json:"element_ids,omitempty"`
	// deleted, no_access, no_usable_member or empty
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}
