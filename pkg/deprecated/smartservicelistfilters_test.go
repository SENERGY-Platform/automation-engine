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

package deprecated_test

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/client"
	"github.com/SENERGY-Platform/automation-engine/pkg/deprecated"
)

func listReleases(t *testing.T, e *env, token string, path string) ([]deprecated.SmartServiceRelease, int, string) {
	t.Helper()
	var list []deprecated.SmartServiceRelease
	status, header := e.call(token, http.MethodGet, path, nil, &list)
	return list, status, header.Get("X-Total-Count")
}

func listInstances(t *testing.T, e *env, token string, query string) ([]deprecated.SmartServiceInstance, int, string) {
	t.Helper()
	var list []deprecated.SmartServiceInstance
	status, header := e.call(token, http.MethodGet, "/smart-services/instances"+query, nil, &list)
	return list, status, header.Get("X-Total-Count")
}

// own, design-id and exclude-design-id narrow the release list before paging; the total counts
// what is left, and without them nothing changes.
func TestReleaseListFiltersByCreatorAndDesign(t *testing.T) {
	e := newEnv(t)
	d1 := e.createDesign(alice, "one", smartServiceDesign("widget"))
	d2 := e.createDesign(alice, "two", smartServiceDesign("widget"))
	d3 := e.createDesign(bob, "three", smartServiceDesign("widget"))
	r1 := e.createRelease(alice, d1.Id, "r1")
	r1b := e.createRelease(alice, d1.Id, "r1b")
	r2 := e.createRelease(alice, d2.Id, "r2")
	r3 := e.createRelease(bob, d3.Id, "r3")
	if r1b.Id != r1.Id {
		t.Fatalf("the second release of a design is a version of the first: %v %v", r1.Id, r1b.Id)
	}
	for _, path := range []string{"/smart-services/releases", "/smart-services/extended-releases"} {
		for _, check := range []struct {
			name, token, query string
			expected           []string
			total              string
		}{
			{"no param", alice, "?sort=name.asc", []string{r1.Id, r1.Id + ":v1", r2.Id}, "3"},
			{"own", alice, "?own=true&sort=name.asc", []string{r1.Id, r1.Id + ":v1", r2.Id}, "3"},
			{"own of bob", bob, "?own=true", []string{r3.Id}, "1"},
			{"own=false", alice, "?own=false&sort=name.asc", []string{r1.Id, r1.Id + ":v1", r2.Id}, "3"},
			{"design", alice, "?design-id=" + d1.Id + "&sort=name.asc", []string{r1.Id, r1.Id + ":v1"}, "2"},
			{"unknown design", alice, "?design-id=unknown", []string{}, "0"},
			{"exclude", alice, "?exclude-design-id=" + d1.Id, []string{r2.Id}, "1"},
			{"exclude unknown", alice, "?exclude-design-id=unknown&sort=name.asc", []string{r1.Id, r1.Id + ":v1", r2.Id}, "3"},
			{"design and exclude of the same design", alice, "?design-id=" + d1.Id + "&exclude-design-id=" + d1.Id, []string{}, "0"},
			{"design and exclude of another", alice, "?design-id=" + d1.Id + "&exclude-design-id=" + d2.Id + "&sort=name.asc", []string{r1.Id, r1.Id + ":v1"}, "2"},
			{"filters before the page", alice, "?exclude-design-id=" + d2.Id + "&limit=1&offset=1&sort=name.asc", []string{r1.Id + ":v1"}, "2"},
			{"filters before the page, past the end", alice, "?exclude-design-id=" + d2.Id + "&limit=1&offset=2", []string{}, "2"},
			{"latest with exclude", alice, "?latest=true&exclude-design-id=" + d1.Id, []string{r2.Id}, "1"},
			{"latest with own and design", alice, "?latest=true&own=true&design-id=" + d1.Id, []string{r1.Id}, "1"},
			{"latest, paged", alice, "?latest=true&exclude-design-id=" + d3.Id + "&limit=1&offset=1&sort=name.asc", []string{r2.Id}, "2"},
			{"ids with design", alice, "?ids=" + r1.Id + "," + r2.Id + "&design-id=" + d2.Id, []string{r2.Id}, "1"},
			{"search with exclude", alice, "?search=r&exclude-design-id=" + d1.Id, []string{r2.Id}, "1"},
		} {
			if path == "/smart-services/extended-releases" {
				var list []deprecated.SmartServiceReleaseExtended
				status, header := e.call(check.token, http.MethodGet, path+check.query, nil, &list)
				ids := []string{}
				for _, r := range list {
					ids = append(ids, r.Id)
				}
				if status != http.StatusOK || !slices.Equal(ids, check.expected) || header.Get("X-Total-Count") != check.total {
					t.Errorf("extended %v: %v %v total %v, want %v total %v", check.name, status, ids, header.Get("X-Total-Count"), check.expected, check.total)
				}
				continue
			}
			list, status, total := listReleases(t, e, check.token, path+check.query)
			if status != http.StatusOK || !slices.Equal(releaseIds(list), check.expected) || total != check.total {
				t.Errorf("%v: %v %v total %v, want %v total %v", check.name, status, releaseIds(list), total, check.expected, check.total)
			}
		}
	}
}

// own needs a bool and a user id in the token.
func TestReleaseListOwnIsValidated(t *testing.T) {
	e := newEnv(t)
	e.createRelease(alice, e.createDesign(alice, "one", smartServiceDesign("widget")).Id, "r1")
	for _, path := range []string{"/smart-services/releases", "/smart-services/extended-releases"} {
		if _, status, _ := listReleases(t, e, alice, path+"?own=maybe"); status != http.StatusBadRequest {
			t.Errorf("%v invalid bool: %v", path, status)
		}
		if _, status, _ := listReleases(t, e, client.TestToken(""), path+"?own=true"); status != http.StatusUnauthorized {
			t.Errorf("%v token without user id: %v", path, status)
		}
	}
}

// A filtered release list holds nothing the caller may not read and does not count it; the
// existing search, latest and sort still work together with the new filters.
func TestReleaseListFiltersRespectReadRights(t *testing.T) {
	e, deps := newEnvWith(t, nil)
	shared := e.createRelease(alice, e.createDesign(alice, "shared", smartServiceDesign("widget")).Id, "shared release")
	other := e.createDesign(alice, "private", smartServiceDesign("widget"))
	private := e.createRelease(alice, other.Id, "private release")
	shareWithBob(t, e, deps, "smart-services_deployments", shared.Id)
	for _, query := range []string{"", "?latest=true", "?search=release", "?rights=r&latest=true&search=release", "?exclude-design-id=unknown", "?design-id=" + other.Id, "?own=false"} {
		list, status, total := listReleases(t, e, bob, "/smart-services/releases"+query)
		expected := []string{shared.Id}
		if query == "?design-id="+other.Id {
			expected = []string{}
		}
		if status != http.StatusOK || !slices.Equal(releaseIds(list), expected) || total != strconv.Itoa(len(expected)) {
			t.Errorf("%q: %v %v total %v, want %v", query, status, releaseIds(list), total, expected)
		}
		if slices.Contains(releaseIds(list), private.Id) {
			t.Errorf("%q holds what bob may not read", query)
		}
	}
	// what bob may read but did not create is not his own
	if list, status, total := listReleases(t, e, bob, "/smart-services/releases?own=true"); status != http.StatusOK || len(list) != 0 || total != "0" {
		t.Errorf("own: %v %v total %v", status, releaseIds(list), total)
	}
	// the old parameters of the web-ui
	list, status, total := listReleases(t, e, alice, "/smart-services/releases?rights=w&latest=true&search=private")
	if status != http.StatusOK || !slices.Equal(releaseIds(list), []string{private.Id}) || total != "1" {
		t.Errorf("rights=w&latest&search: %v %v total %v", status, releaseIds(list), total)
	}
}

// search matches a part of the instance name, ignoring case and taking % and _ literally;
// release-name matches the name of the release exactly, with every version of it.
func TestInstanceListFilters(t *testing.T) {
	e := newEnv(t)
	d1 := e.createDesign(alice, "design one", infoDesign("widget"))
	d2 := e.createDesign(alice, "design two", infoDesign("widget"))
	same := e.createRelease(alice, d1.Id, "Same Name")
	e.createRelease(alice, d1.Id, "Same Name") // v2 of the same deployment
	sameToo := e.createRelease(alice, d2.Id, "Same Name")
	other := e.createRelease(alice, e.createDesign(alice, "design three", infoDesign("widget")).Id, "Other Name")
	// an instance stays on the old version while the release has a newer one
	e.createInstance(alice, same.Id+":v1", "Alpha")
	e.createInstance(alice, same.Id, "alpha 2")
	e.createInstance(alice, sameToo.Id, "ALPHA 3")
	e.createInstance(alice, other.Id, "100% sure")
	e.createInstance(alice, other.Id, "100 sure")
	e.createInstance(alice, other.Id, "a_c")
	e.createInstance(alice, other.Id, "abc")
	e.createInstance(alice, other.Id, "back\\slash")
	names := func(query string) ([]string, int, string) {
		list, status, total := listInstances(t, e, alice, query)
		return instanceNames(list), status, total
	}
	for _, check := range []struct {
		name, query string
		expected    []string
		total       string
	}{
		{"no param", "", []string{"100 sure", "100% sure", "a_c", "abc", "Alpha", "alpha 2", "ALPHA 3", "back\\slash"}, "8"},
		{"search is case-insensitive", "?search=aLPha", []string{"Alpha", "alpha 2", "ALPHA 3"}, "3"},
		{"search is a substring", "?search=lph", []string{"Alpha", "alpha 2", "ALPHA 3"}, "3"},
		{"search takes % literally", "?search=" + url.QueryEscape("%"), []string{"100% sure"}, "1"},
		{"search takes _ literally", "?search=" + url.QueryEscape("a_c"), []string{"a_c"}, "1"},
		{"search takes a backslash literally", "?search=" + url.QueryEscape("\\"), []string{"back\\slash"}, "1"},
		{"search takes regex characters literally", "?search=" + url.QueryEscape(".*"), []string{}, "0"},
		{"search without match", "?search=zzz", []string{}, "0"},
		{"empty search", "?search=", []string{"100 sure", "100% sure", "a_c", "abc", "Alpha", "alpha 2", "ALPHA 3", "back\\slash"}, "8"},
		{"release-name, all versions and all releases of the name", "?release-name=" + url.QueryEscape("Same Name"), []string{"Alpha", "alpha 2", "ALPHA 3"}, "3"},
		{"release-name is exact", "?release-name=same+name", []string{}, "0"},
		{"release-name is no substring", "?release-name=Same", []string{}, "0"},
		{"unknown release-name", "?release-name=unknown", []string{}, "0"},
		{"release-name and release-id", "?release-name=" + url.QueryEscape("Same Name") + "&release-id=" + url.QueryEscape(same.Id), []string{"Alpha", "alpha 2"}, "2"},
		{"release-name and a release-id of another name", "?release-name=" + url.QueryEscape("Same Name") + "&release-id=" + url.QueryEscape(other.Id), []string{}, "0"},
		{"release-name and search", "?release-name=" + url.QueryEscape("Same Name") + "&search=3", []string{"ALPHA 3"}, "1"},
		{"release-name paged", "?release-name=" + url.QueryEscape("Same Name") + "&limit=2&offset=1", []string{"alpha 2", "ALPHA 3"}, "3"},
		{"release-name paged, sorted down", "?release-name=" + url.QueryEscape("Same Name") + "&sort=name.desc&limit=1&offset=1", []string{"alpha 2"}, "3"},
		{"search paged", "?search=alpha&limit=2&offset=2", []string{"ALPHA 3"}, "3"},
	} {
		got, status, total := names(check.query)
		if status != http.StatusOK || !slices.Equal(got, check.expected) || total != check.total {
			t.Errorf("%v: %v %v total %v, want %v total %v", check.name, status, got, total, check.expected, check.total)
		}
	}
}

// Paging over instances with equal names is stable: every page holds other instances.
func TestInstanceListPagesStablyOverEqualNames(t *testing.T) {
	e := newEnv(t)
	release := e.createRelease(alice, e.createDesign(alice, "design", infoDesign("widget")).Id, "release")
	want := map[string]bool{}
	for i := 0; i < 6; i++ {
		want[e.createInstance(alice, release.Id, "same").Id] = true
	}
	seen := map[string]bool{}
	for offset := 0; offset < 6; offset += 2 {
		list, status, total := listInstances(t, e, alice, "?search=SAME&limit=2&offset="+strconv.Itoa(offset))
		if status != http.StatusOK || len(list) != 2 || total != "6" {
			t.Fatalf("offset %v: %v %v total %v", offset, status, len(list), total)
		}
		for _, i := range list {
			seen[i.Id] = true
		}
	}
	if len(seen) != 6 {
		t.Errorf("the pages overlap or leave something out: %v of %v", len(seen), want)
	}
}

// A filtered instance list holds only the instances the caller may read and counts only those.
func TestInstanceListFiltersRespectReadRights(t *testing.T) {
	e, deps := newEnvWith(t, nil)
	release := e.createRelease(alice, e.createDesign(alice, "design", infoDesign("widget")).Id, "Shared Name")
	visible := e.createInstance(alice, release.Id, "visible one")
	e.createInstance(alice, release.Id, "visible two")
	shareWithBob(t, e, deps, "smart-services_deployments", release.Id)
	shareWithBob(t, e, deps, "smart-services_instances", visible.Id)
	for _, query := range []string{"", "?search=visible", "?release-name=" + url.QueryEscape("Shared Name"), "?search=one&release-name=" + url.QueryEscape("Shared Name")} {
		list, status, total := listInstances(t, e, bob, query)
		if status != http.StatusOK || !slices.Equal(instanceNames(list), []string{"visible one"}) || total != "1" {
			t.Errorf("%q: %v %v total %v", query, status, instanceNames(list), total)
		}
	}
	if list, status, total := listInstances(t, e, bob, "?search=two"); status != http.StatusOK || len(list) != 0 || total != "0" {
		t.Errorf("an instance bob may not read is not found: %v %v total %v", status, instanceNames(list), total)
	}
}
