package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// stubModelChoice holds the choice it is set to, refusing as the store does.
type stubModelChoice struct {
	saved   runner.ModelChoice
	invalid []runner.Phase
	readErr error
	setErr  error
	setAt   time.Time
}

func (s *stubModelChoice) Value(context.Context) (runner.ModelChoice, []runner.Phase, error) {
	if s.readErr != nil {
		return runner.ModelChoice{}, nil, s.readErr
	}
	return s.saved.WithDefaults(), s.invalid, nil
}

func (s *stubModelChoice) Set(_ context.Context, models map[runner.Phase]string, at time.Time) error {
	if s.setErr != nil {
		return s.setErr
	}
	valid, _ := s.saved.Valid()
	c, err := valid.With(models)
	if err != nil {
		return err
	}
	for phase := range models {
		*s.saved.Slot(phase) = *c.Slot(phase)
	}
	s.setAt = at
	return nil
}

func modelChoiceMux(store ModelChoiceStore) *http.ServeMux {
	return newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), ModelChoice: store})
}

func getModelChoice(store ModelChoiceStore) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	modelChoiceMux(store).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/model-choice", nil))
	return rec
}

func postModelChoice(mux *http.ServeMux, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/model-choice", strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func decodeModelChoice(t *testing.T, rec *httptest.ResponseRecorder) modelChoiceResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var got modelChoiceResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

var wantOptions = []string{"opencode-go/claude-haiku-5-5", "opencode-go/deepseek-v4.1-flash", "opencode-go/glm-5.3", "opencode-go/muse-ember-1.1"}

func TestModelChoiceServesTheDefaultsAndTheOptions(t *testing.T) {
	got := decodeModelChoice(t, getModelChoice(&stubModelChoice{}))
	if got.Plan != "opencode-go/deepseek-v4.1-flash" || got.Build != "opencode-go/deepseek-v4.1-flash" || got.Review != "opencode-go/muse-ember-1.1" {
		t.Fatalf("choice = %+v, want the defaults", got)
	}
	if fmt.Sprint(got.Options) != fmt.Sprint(wantOptions) {
		t.Fatalf("options = %v, want %v", got.Options, wantOptions)
	}
}

func TestModelChoiceServesEachSavedPhase(t *testing.T) {
	for phase, want := range map[runner.Phase]modelChoiceResponse{
		runner.PhasePlan:   {Plan: "opencode-go/claude-haiku-5-5", Build: "opencode-go/deepseek-v4.1-flash", Review: "opencode-go/muse-ember-1.1"},
		runner.PhaseBuild:  {Plan: "opencode-go/deepseek-v4.1-flash", Build: "opencode-go/claude-haiku-5-5", Review: "opencode-go/muse-ember-1.1"},
		runner.PhaseReview: {Plan: "opencode-go/deepseek-v4.1-flash", Build: "opencode-go/deepseek-v4.1-flash", Review: "opencode-go/claude-haiku-5-5"},
	} {
		saved, err := runner.ModelChoice{}.With(map[runner.Phase]string{phase: "opencode-go/claude-haiku-5-5"})
		if err != nil {
			t.Fatal(err)
		}
		got := decodeModelChoice(t, getModelChoice(&stubModelChoice{saved: saved}))
		want.Options = wantOptions
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: choice = %+v, want %+v", phase, got, want)
		}
	}
}

func TestModelChoiceNeedsAStore(t *testing.T) {
	if rec := getModelChoice(nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET status = %d, want 503", rec.Code)
	}
	rec := postModelChoice(modelChoiceMux(nil), "application/json", `{"models":{"plan":"opencode-go/claude-haiku-5-5"}}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST status = %d, want 503", rec.Code)
	}
}

func TestModelChoiceReportsReadAndSetFailures(t *testing.T) {
	if rec := getModelChoice(&stubModelChoice{readErr: errors.New("no document")}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET status = %d, want 500", rec.Code)
	}
	mux := modelChoiceMux(&stubModelChoice{setErr: errors.New("write failed")})
	if rec := postModelChoice(mux, "application/json", `{"models":{"plan":"opencode-go/claude-haiku-5-5"}}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("set failure status = %d, want 500", rec.Code)
	}
	failing := &readAfterSet{}
	if rec := postModelChoice(modelChoiceMux(failing), "application/json", `{"models":{"plan":"opencode-go/claude-haiku-5-5"}}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("read-back failure status = %d, want 500", rec.Code)
	}
}

// readAfterSet saves, then fails the read that answers the save.
type readAfterSet struct{ stubModelChoice }

func (s *readAfterSet) Value(context.Context) (runner.ModelChoice, []runner.Phase, error) {
	return runner.ModelChoice{}, nil, errors.New("no document")
}

func TestSetModelChoiceSavesEachPhaseAndAnswersWithTheChoice(t *testing.T) {
	for phase, field := range map[string]func(modelChoiceResponse) string{
		"plan":   func(r modelChoiceResponse) string { return r.Plan },
		"build":  func(r modelChoiceResponse) string { return r.Build },
		"review": func(r modelChoiceResponse) string { return r.Review },
	} {
		store := &stubModelChoice{}
		rec := postModelChoice(modelChoiceMux(store), "application/json",
			fmt.Sprintf(`{"models":{%q:"opencode-go/claude-haiku-5-5"}}`, phase))
		if got := field(decodeModelChoice(t, rec)); got != "opencode-go/claude-haiku-5-5" {
			t.Errorf("%s: answered %q, want the saved model", phase, got)
		}
		if store.setAt.IsZero() {
			t.Errorf("%s: the save recorded no time", phase)
		}
	}
}

func TestSetModelChoiceRefusesWithTheReasonAndSavesNothing(t *testing.T) {
	for name, tc := range map[string]struct{ body, reason string }{
		"not opencode-go":     {`{"models":{"plan":"openrouter/deepseek-v4.1-flash"}}`, "plan model"},
		"typo":                {`{"models":{"build":"opencode-go/deepseek-v4.1-flsh"}}`, "build model"},
		"empty model":         {`{"models":{"review":""}}`, "review model is empty"},
		"unknown phase":       {`{"models":{"fix":"opencode-go/claude-haiku-5-5"}}`, `phase "fix"`},
		"review is the build": {`{"models":{"review":"opencode-go/deepseek-v4.1-flash"}}`, "build model"},
		"build is the review": {`{"models":{"build":"opencode-go/muse-ember-1.1"}}`, "build model"},
		"valid beside bad":    {`{"models":{"plan":"opencode-go/claude-haiku-5-5","build":"opencode-go/muse-ember-1.1"}}`, "build model"},
		"non-string value":    {`{"models":{"plan":5}}`, ""},
		"null value":          {`{"models":{"plan":null}}`, "not a string"},
	} {
		store := &stubModelChoice{}
		rec := postModelChoice(modelChoiceMux(store), "application/json", tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.reason) {
			t.Errorf("%s: %d %q, want 400 naming %q", name, rec.Code, rec.Body.String(), tc.reason)
		}
		if (store.saved != runner.ModelChoice{}) {
			t.Errorf("%s: saved %+v after a refusal", name, store.saved)
		}
	}
}

func TestSetModelChoiceSavesSeveralPhasesAndSwapsBuildWithReview(t *testing.T) {
	const haiku, muse = "opencode-go/claude-haiku-5-5", "opencode-go/muse-ember-1.1"
	store := &stubModelChoice{saved: runner.ModelChoice{Build: haiku, Review: muse}}
	rec := postModelChoice(modelChoiceMux(store), "application/json",
		`{"models":{"build":"`+muse+`","review":"`+haiku+`","plan":"`+haiku+`"}}`)
	got := decodeModelChoice(t, rec)
	if got.Plan != haiku || got.Build != muse || got.Review != haiku {
		t.Fatalf("answered %+v, want plan and review haiku, build muse", got)
	}
}

func TestSetModelChoiceIgnoresAStalePhaseThatIsNotPosted(t *testing.T) {
	const haiku = "opencode-go/claude-haiku-5-5"
	store := &stubModelChoice{saved: runner.ModelChoice{Plan: "opencode-go/retired"}, invalid: []runner.Phase{runner.PhasePlan}}
	rec := postModelChoice(modelChoiceMux(store), "application/json", `{"models":{"build":"`+haiku+`"}}`)
	got := decodeModelChoice(t, rec)
	if got.Build != haiku || got.Plan != "opencode-go/retired" {
		t.Fatalf("answered %+v, want the build saved and the stale plan untouched", got)
	}
	rec = postModelChoice(modelChoiceMux(store), "application/json", `{"models":{"plan":"`+haiku+`"}}`)
	if got := decodeModelChoice(t, rec); got.Plan != haiku {
		t.Fatalf("posted plan answered %q, want it overwritten", got.Plan)
	}
}

func TestSetModelChoiceNeedsAJSONBodyWithModels(t *testing.T) {
	mux := modelChoiceMux(&stubModelChoice{})
	if rec := postModelChoice(mux, "text/plain", `{"models":{"plan":"opencode-go/claude-haiku-5-5"}}`); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain status = %d, want 415", rec.Code)
	}
	if rec := postModelChoice(mux, "", `{"models":{"plan":"opencode-go/claude-haiku-5-5"}}`); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("no content type status = %d, want 415", rec.Code)
	}
	for name, body := range map[string]string{
		"not json": "plan", "no models": `{"plan":"opencode-go/claude-haiku-5-5"}`, "empty models": `{"models":{}}`, "empty": `{}`, "old form": `{"phase":"plan","model":"opencode-go/claude-haiku-5-5"}`,
	} {
		if rec := postModelChoice(mux, "application/json", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}
}

func TestModelChoiceNamesTheInvalidPhasesBesideTheirStoredValues(t *testing.T) {
	store := &stubModelChoice{saved: runner.ModelChoice{Plan: "opencode-go/retired"}, invalid: []runner.Phase{runner.PhasePlan}}
	got := decodeModelChoice(t, getModelChoice(store))
	if got.Plan != "opencode-go/retired" || fmt.Sprint(got.Invalid) != "[plan]" {
		t.Fatalf("choice = %+v, want the stored plan and invalid [plan]", got)
	}
	// An empty list is an empty array on the wire, never null.
	rec := getModelChoice(&stubModelChoice{})
	if !strings.Contains(rec.Body.String(), `"invalid":[]`) {
		t.Fatalf("body = %s, want an empty invalid array", rec.Body.String())
	}
}

func TestSetModelChoiceAnswersWithTheInvalidPhasesStillStored(t *testing.T) {
	store := &stubModelChoice{invalid: []runner.Phase{runner.PhaseReview}}
	rec := postModelChoice(modelChoiceMux(store), "application/json", `{"models":{"plan":"opencode-go/claude-haiku-5-5"}}`)
	if got := decodeModelChoice(t, rec); fmt.Sprint(got.Invalid) != "[review]" {
		t.Fatalf("invalid = %v, want [review]", got.Invalid)
	}
}
