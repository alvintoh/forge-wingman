package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// settingsFixture is a surface over two listed projects: octo/widget, paused and
// with auto-merge on, and octo/gadget, with neither setting saved.
type settingsFixture struct {
	projects  *stubProjects
	autoMerge *stubAutoMerge
	markers   *stubMarkers
}

func newSettingsFixture() *settingsFixture {
	at := projectsAt.Add(-time.Hour)
	return &settingsFixture{
		projects: &stubProjects{listed: []dispatcher.PhaseProject{
			{Repository: "Octo/Widget", LinearProject: "Roadmap", AddedAt: at, Paused: true, StartPhase: "P1", ClearBlockers: false},
			{Repository: "octo/gadget", LinearProject: "Gadget", AddedAt: at, ClearBlockers: true},
		}},
		autoMerge: &stubAutoMerge{
			escaped:      dispatcher.MergeEscape{Repo: "octo/gadget", PR: 7, Reason: dispatcher.EscapeReverted},
			repositories: map[string]bool{"octo/widget": true},
		},
		markers: &stubMarkers{},
	}
}

func (f *settingsFixture) mux() *http.ServeMux {
	s := f.projects
	return newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), AutoMerge: f.autoMerge, ModelMarkers: f.markers, Projects: ProjectStores{
		Projects: s, Snapshots: s, Reaches: s, Blockers: s, Loads: s, Activity: s, Starts: s, Pauses: s, Adds: s, Removes: s, Names: s,
	}})
}

const settingsPath = "/api/projects/settings"

// listedSettings is each listed project's two settings as the list's JSON carries them.
func listedSettings(t *testing.T, mux http.Handler) map[string]string {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/projects", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Projects []map[string]json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range body.Projects {
		out[string(p["repository"])] = fmt.Sprintf("%s %s", p["auto_merge"], p["clear_blockers"])
	}
	return out
}

func TestProjectsListCarriesEachProjectsSettings(t *testing.T) {
	f := newSettingsFixture()
	want := map[string]string{`"Octo/Widget"`: "true false", `"octo/gadget"`: "false true"}
	if got := listedSettings(t, f.mux()); !maps.Equal(got, want) {
		t.Errorf("auto_merge and clear_blockers = %v, want %v", got, want)
	}
}

func TestProjectsListServesNullAutoMergeWhenTheChoicesCannotBeRead(t *testing.T) {
	f := newSettingsFixture()
	f.autoMerge.readErr = errors.New("down")
	want := map[string]string{`"Octo/Widget"`: "null false", `"octo/gadget"`: "null true"}
	if got := listedSettings(t, f.mux()); !maps.Equal(got, want) {
		t.Errorf("auto_merge and clear_blockers = %v, want %v", got, want)
	}
}

func TestProjectSettingsSaveOnlyWhatIsNamed(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		answer   string
		choices  []string
		blockers []string
	}{
		{"auto-merge alone", `{"repository":"octo/widget","auto_merge":false}`,
			`{"repository":"Octo/Widget","auto_merge":false,"clear_blockers":false}`, []string{"Octo/Widget:false"}, nil},
		{"clear blockers alone", `{"repository":"octo/widget","clear_blockers":true}`,
			`{"repository":"Octo/Widget","auto_merge":true,"clear_blockers":true}`, nil, []string{"Octo/Widget:true"}},
		{"both", `{"repository":"OCTO/gadget","auto_merge":true,"clear_blockers":false}`,
			`{"repository":"octo/gadget","auto_merge":true,"clear_blockers":false}`, []string{"octo/gadget:true"}, []string{"octo/gadget:false"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSettingsFixture()
			escaped := f.autoMerge.escaped
			rec := post(f.mux(), settingsPath, tt.body)
			if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != tt.answer {
				t.Fatalf("answered %d %s, want 200 %s", rec.Code, rec.Body.String(), tt.answer)
			}
			if !slices.Equal(f.autoMerge.choices, tt.choices) || !slices.Equal(f.projects.blockers, tt.blockers) {
				t.Errorf("saved auto-merge %v and clear blockers %v, want %v and %v", f.autoMerge.choices, f.projects.blockers, tt.choices, tt.blockers)
			}
			if f.autoMerge.enabled || !f.autoMerge.setAt.IsZero() || f.autoMerge.escaped != escaped {
				t.Errorf("the main switch or the escape was written: %+v", f.autoMerge)
			}
			if len(f.projects.pauses) != 0 || len(f.projects.requested) != 0 {
				t.Errorf("a save also paused %v or started %v", f.projects.pauses, f.projects.requested)
			}
			if len(f.markers.cleared) != 1 {
				t.Errorf("cleared the price_changed marks %d times, want once", len(f.markers.cleared))
			}
		})
	}
}

func TestProjectSettingsSaveClearBlockersWhenTheAutoMergeChoicesCannotBeRead(t *testing.T) {
	f := newSettingsFixture()
	f.autoMerge.readErr = errors.New("down")
	rec := post(f.mux(), settingsPath, `{"repository":"octo/widget","clear_blockers":true}`)
	const want = `{"repository":"Octo/Widget","auto_merge":null,"clear_blockers":true}`
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("answered %d %s, want 200 %s", rec.Code, rec.Body.String(), want)
	}
	if want := []string{"Octo/Widget:true"}; !slices.Equal(f.projects.blockers, want) {
		t.Errorf("saved %v, want %v", f.projects.blockers, want)
	}
}

func TestProjectSettingsRefusalsSaveNothing(t *testing.T) {
	const valid = `{"repository":"octo/widget","auto_merge":true,"clear_blockers":true}`
	tests := []struct {
		name        string
		contentType string
		body        string
		want        int
	}{
		{"not a JSON content type", "text/plain", valid, http.StatusUnsupportedMediaType},
		{"not JSON", "application/json", `nope`, http.StatusBadRequest},
		{"more than one object", "application/json", valid + valid, http.StatusBadRequest},
		{"an unknown field", "application/json", `{"repository":"octo/widget","auto_merge":true,"paused":true}`, http.StatusBadRequest},
		{"neither setting", "application/json", `{"repository":"octo/widget"}`, http.StatusBadRequest},
		{"a null auto-merge beside a valid setting", "application/json", `{"repository":"octo/widget","auto_merge":null,"clear_blockers":true}`, http.StatusBadRequest},
		{"a null clear blockers beside a valid setting", "application/json", `{"repository":"octo/widget","auto_merge":true,"clear_blockers":null}`, http.StatusBadRequest},
		{"an auto-merge that is not a boolean", "application/json", `{"repository":"octo/widget","auto_merge":"true","clear_blockers":true}`, http.StatusBadRequest},
		{"a clear blockers that is not a boolean", "application/json", `{"repository":"octo/widget","auto_merge":true,"clear_blockers":1}`, http.StatusBadRequest},
		{"no repository", "application/json", `{"auto_merge":true}`, http.StatusBadRequest},
		{"a repository not owner/name", "application/json", `{"repository":"widget","auto_merge":true}`, http.StatusBadRequest},
		{"a repository over the bound", "application/json", `{"repository":"octo/` + strings.Repeat("r", maxRepository) + `","auto_merge":true}`, http.StatusBadRequest},
		{"an unlisted repository", "application/json", `{"repository":"octo/other","auto_merge":true,"clear_blockers":true}`, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSettingsFixture()
			req := httptest.NewRequest(http.MethodPost, settingsPath, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", tt.contentType)
			rec := httptest.NewRecorder()
			f.mux().ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.want, rec.Body.String())
			}
			if len(f.autoMerge.choices) != 0 || len(f.projects.blockers) != 0 {
				t.Errorf("a refused request saved auto-merge %v and clear blockers %v", f.autoMerge.choices, f.projects.blockers)
			}
		})
	}
}

func TestProjectSettingsAnswerAStoreFailure(t *testing.T) {
	const both = `{"repository":"octo/widget","auto_merge":false,"clear_blockers":true}`
	tests := []struct {
		name   string
		change func(*settingsFixture)
		want   int
	}{
		{"the listed projects cannot be read", func(f *settingsFixture) { f.projects.listedErr = errors.New("down") }, http.StatusInternalServerError},
		{"clear blockers is not saved", func(f *settingsFixture) { f.projects.blockersErr = errors.New("down") }, http.StatusInternalServerError},
		{"auto-merge is not saved", func(f *settingsFixture) { f.autoMerge.choiceErr = errors.New("down") }, http.StatusInternalServerError},
		{"the project is removed before the save", func(f *settingsFixture) {
			f.projects.blockersErr = fmt.Errorf("%w: octo/widget", store.ErrRepositoryNotListed)
		}, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSettingsFixture()
			tt.change(f)
			if rec := post(f.mux(), settingsPath, both); rec.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.want, rec.Body.String())
			}
			if len(f.autoMerge.choices) != 0 {
				t.Errorf("saved auto-merge %v after a failure", f.autoMerge.choices)
			}
		})
	}
}

func TestProjectSettingsAreUnavailableWithoutAStore(t *testing.T) {
	const body = `{"repository":"octo/widget","auto_merge":true}`
	f := newSettingsFixture()
	s := f.projects
	stores := ProjectStores{
		Projects: s, Snapshots: s, Reaches: s, Blockers: s, Loads: s, Activity: s, Starts: s, Pauses: s, Adds: s, Removes: s, Names: s,
	}
	withoutBlockers := stores
	withoutBlockers.Blockers = nil
	for name, deps := range map[string]Deps{
		"the clear-blockers store": {SPA: fstest.MapFS{}, Logger: discardLogger(), AutoMerge: f.autoMerge, Projects: withoutBlockers},
		"the auto-merge store":     {SPA: fstest.MapFS{}, Logger: discardLogger(), Projects: stores},
	} {
		if rec := post(newMux(deps), settingsPath, body); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("without %s = %d, want %d", name, rec.Code, http.StatusServiceUnavailable)
		}
	}
}
