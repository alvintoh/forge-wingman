package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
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
			frontEnd:     map[string]bool{"octo/widget": false, "octo/gadget": true},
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

// listedSettings is each listed project's settings as the list's JSON carries them.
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
		out[string(p["repository"])] = fmt.Sprintf("%s %s %s", p["auto_merge"], p["front_end"], p["clear_blockers"])
	}
	return out
}

func TestProjectsListCarriesEachProjectsSettings(t *testing.T) {
	f := newSettingsFixture()
	want := map[string]string{`"Octo/Widget"`: "true false false", `"octo/gadget"`: "false true true"}
	if got := listedSettings(t, f.mux()); !maps.Equal(got, want) {
		t.Errorf("auto_merge, front_end and clear_blockers = %v, want %v", got, want)
	}
}

func TestProjectsListShowsAProjectWithNoSavedFrontEndChoiceOff(t *testing.T) {
	f := newSettingsFixture()
	f.autoMerge.frontEnd = map[string]bool{"octo/widget": true}
	want := map[string]string{`"Octo/Widget"`: "true true false", `"octo/gadget"`: "false false true"}
	if got := listedSettings(t, f.mux()); !maps.Equal(got, want) {
		t.Errorf("auto_merge, front_end and clear_blockers = %v, want %v", got, want)
	}
}

type fakeListedProjects struct {
	listed []dispatcher.PhaseProject
	err    error
}

func (f fakeListedProjects) Listed(context.Context) ([]dispatcher.PhaseProject, error) {
	return f.listed, f.err
}

type fakeFrontEndSeeder struct {
	listed, off []string
	calls       int
	bounded     bool
	err         error
}

func (f *fakeFrontEndSeeder) SeedFrontEndChoices(ctx context.Context, listed, off []string) error {
	f.calls++
	f.listed, f.off = listed, off
	_, f.bounded = ctx.Deadline()
	return f.err
}

func TestTheSeedNamesTheListedProjectsAndTheOnesThatStartOff(t *testing.T) {
	var logs strings.Builder
	seeder := &fakeFrontEndSeeder{}
	seedFrontEndChoices(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)),
		fakeListedProjects{listed: []dispatcher.PhaseProject{{Repository: "octo/widget"}}}, seeder)
	if !slices.Equal(seeder.listed, []string{"octo/widget"}) || !slices.Equal(seeder.off, []string{"alvintoh/forge-wingman"}) || !seeder.bounded {
		t.Errorf("seeded %+v, want the listed project, this repository off and a deadline", seeder)
	}
	if logs.Len() != 0 {
		t.Errorf("logs = %q, want none", logs.String())
	}
}

// A first seed that failed runs again at a later start, when projects may have been
// listed since, and those start off.
func TestTheSeedLeavesOutAProjectListedSinceItShipped(t *testing.T) {
	seeder := &fakeFrontEndSeeder{}
	seedFrontEndChoices(context.Background(), discardLogger(), fakeListedProjects{listed: []dispatcher.PhaseProject{
		{Repository: "octo/before", AddedAt: time.Date(2026, 12, 28, 23, 59, 59, 0, time.UTC)},
		{Repository: "octo/at", AddedAt: time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)},
		{Repository: "octo/after", AddedAt: time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)},
		{Repository: "octo/no-time"},
	}}, seeder)
	if want := []string{"octo/before", "octo/no-time"}; !slices.Equal(seeder.listed, want) {
		t.Errorf("seeded %v, want %v", seeder.listed, want)
	}
}

// TestTheSurfaceSeedsTheFrontEndChoicesAsItStarts runs the command itself, so
// dropping the seed from it fails here. The port cannot be listened on, which ends the
// run once everything before serving is done.
func TestTheSurfaceSeedsTheFrontEndChoicesAsItStarts(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	const project = "forge-wingman-surface-seed"
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	settings := client.Collection("settings").Doc("auto-merge")
	projects := store.NewProjects(client)
	forget := func() {
		_, _ = settings.Delete(context.Background())
		_, _ = projects.Remove(context.Background(), "octo/widget")
	}
	forget()
	t.Cleanup(func() { forget(); _ = client.Close() })
	if err := projects.Add(ctx, "Widget", "octo/widget", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"GOOGLE_CLOUD_PROJECT": project, "STORAGE_EMULATOR_HOST": "localhost:1",
		"WINGMAN_LOCAL_DEV": "1", "DISPATCHER_RUN_URI": "", "WINGMAN_MERGE_TOKEN": "", "PORT": "not-a-port"} {
		t.Setenv(name, value)
	}
	if err := run(discardLogger()); err == nil {
		t.Fatal("run served on a port that does not exist")
	}
	setting, err := store.NewAutoMergeSwitches(client).Read(ctx)
	if err != nil || !setting.FrontEndOn("octo/widget") {
		t.Fatalf("Read = %+v, %v, want the listed project's front-end choice stored on", setting, err)
	}
}

func TestASeedThatFailsIsLogged(t *testing.T) {
	down := errors.New("down")
	for name, tt := range map[string]struct {
		projects fakeListedProjects
		seeder   *fakeFrontEndSeeder
		calls    int
	}{
		"the projects cannot be read":  {fakeListedProjects{err: down}, &fakeFrontEndSeeder{}, 0},
		"the choices cannot be stored": {fakeListedProjects{}, &fakeFrontEndSeeder{err: down}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var logs strings.Builder
			seedFrontEndChoices(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), tt.projects, tt.seeder)
			if !strings.Contains(logs.String(), "msg=frontEndChoicesNotSeeded") || tt.seeder.calls != tt.calls {
				t.Errorf("logs = %q after %d seeds, want the failure and %d", logs.String(), tt.seeder.calls, tt.calls)
			}
		})
	}
}

func TestProjectsListServesNullAutoMergeWhenTheChoicesCannotBeRead(t *testing.T) {
	f := newSettingsFixture()
	f.autoMerge.readErr = errors.New("down")
	want := map[string]string{`"Octo/Widget"`: "null null false", `"octo/gadget"`: "null null true"}
	if got := listedSettings(t, f.mux()); !maps.Equal(got, want) {
		t.Errorf("auto_merge, front_end and clear_blockers = %v, want %v", got, want)
	}
}

func TestProjectSettingsSaveOnlyWhatIsNamed(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		answer    string
		choices   []string
		frontEnds []string
		blockers  []string
	}{
		{"auto-merge alone", `{"repository":"octo/widget","auto_merge":false}`,
			`{"repository":"Octo/Widget","auto_merge":false,"front_end":false,"clear_blockers":false}`, []string{"Octo/Widget:false"}, nil, nil},
		{"front-end alone", `{"repository":"octo/widget","front_end":true}`,
			`{"repository":"Octo/Widget","auto_merge":true,"front_end":true,"clear_blockers":false}`, nil, []string{"Octo/Widget:true"}, nil},
		{"clear blockers alone", `{"repository":"octo/widget","clear_blockers":true}`,
			`{"repository":"Octo/Widget","auto_merge":true,"front_end":false,"clear_blockers":true}`, nil, nil, []string{"Octo/Widget:true"}},
		{"both", `{"repository":"OCTO/gadget","auto_merge":true,"clear_blockers":false}`,
			`{"repository":"octo/gadget","auto_merge":true,"front_end":true,"clear_blockers":false}`, []string{"octo/gadget:true"}, nil, []string{"octo/gadget:false"}},
		{"all three", `{"repository":"octo/widget","auto_merge":false,"front_end":true,"clear_blockers":true}`,
			`{"repository":"Octo/Widget","auto_merge":false,"front_end":true,"clear_blockers":true}`, []string{"Octo/Widget:false"}, []string{"Octo/Widget:true"}, []string{"Octo/Widget:true"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSettingsFixture()
			escaped := f.autoMerge.escaped
			rec := post(f.mux(), settingsPath, tt.body)
			if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != tt.answer {
				t.Fatalf("answered %d %s, want 200 %s", rec.Code, rec.Body.String(), tt.answer)
			}
			if !slices.Equal(f.autoMerge.choices, tt.choices) || !slices.Equal(f.autoMerge.frontEnds, tt.frontEnds) || !slices.Equal(f.projects.blockers, tt.blockers) {
				t.Errorf("saved auto-merge %v, front end %v and clear blockers %v, want %v, %v and %v",
					f.autoMerge.choices, f.autoMerge.frontEnds, f.projects.blockers, tt.choices, tt.frontEnds, tt.blockers)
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
	const want = `{"repository":"Octo/Widget","auto_merge":null,"front_end":null,"clear_blockers":true}`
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
		{"a null front-end beside a valid setting", "application/json", `{"repository":"octo/widget","front_end":null,"clear_blockers":true}`, http.StatusBadRequest},
		{"a null clear blockers beside a valid setting", "application/json", `{"repository":"octo/widget","auto_merge":true,"clear_blockers":null}`, http.StatusBadRequest},
		{"an auto-merge that is not a boolean", "application/json", `{"repository":"octo/widget","auto_merge":"true","clear_blockers":true}`, http.StatusBadRequest},
		{"a front-end that is not a boolean", "application/json", `{"repository":"octo/widget","front_end":1,"clear_blockers":true}`, http.StatusBadRequest},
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
			if len(f.autoMerge.choices) != 0 || len(f.autoMerge.frontEnds) != 0 || len(f.projects.blockers) != 0 {
				t.Errorf("a refused request saved auto-merge %v, front end %v and clear blockers %v",
					f.autoMerge.choices, f.autoMerge.frontEnds, f.projects.blockers)
			}
		})
	}
}

func TestProjectSettingsAnswerAStoreFailure(t *testing.T) {
	const both = `{"repository":"octo/widget","auto_merge":false,"front_end":true,"clear_blockers":true}`
	tests := []struct {
		name      string
		body      string
		change    func(*settingsFixture)
		want      int
		choices   []string
		frontEnds []string
	}{
		{"the listed projects cannot be read", both, func(f *settingsFixture) { f.projects.listedErr = errors.New("down") }, http.StatusInternalServerError, nil, nil},
		{"clear blockers is not saved", both, func(f *settingsFixture) { f.projects.blockersErr = errors.New("down") }, http.StatusInternalServerError, nil, nil},
		{"auto-merge is not saved", both, func(f *settingsFixture) { f.autoMerge.choiceErr = errors.New("down") }, http.StatusInternalServerError, nil, nil},
		{"front-end is not saved after auto-merge", both, func(f *settingsFixture) { f.autoMerge.frontEndErr = errors.New("down") }, http.StatusInternalServerError, []string{"Octo/Widget:false"}, nil},
		{"front-end alone is not saved", `{"repository":"octo/widget","front_end":true}`, func(f *settingsFixture) { f.autoMerge.frontEndErr = errors.New("down") }, http.StatusInternalServerError, nil, nil},
		{"the project is removed before the save", both, func(f *settingsFixture) {
			f.projects.blockersErr = fmt.Errorf("%w: octo/widget", store.ErrRepositoryNotListed)
		}, http.StatusNotFound, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSettingsFixture()
			tt.change(f)
			if rec := post(f.mux(), settingsPath, tt.body); rec.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.want, rec.Body.String())
			}
			if !slices.Equal(f.autoMerge.choices, tt.choices) || !slices.Equal(f.autoMerge.frontEnds, tt.frontEnds) {
				t.Errorf("saved auto-merge %v and front end %v after a failure, want %v and %v",
					f.autoMerge.choices, f.autoMerge.frontEnds, tt.choices, tt.frontEnds)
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
