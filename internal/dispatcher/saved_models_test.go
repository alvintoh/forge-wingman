package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

type stubSavedModels struct {
	saved   runner.ModelChoice
	invalid []runner.Phase
	err     error
	reads   int
}

func (s *stubSavedModels) Saved(context.Context) (runner.ModelChoice, []runner.Phase, error) {
	s.reads++
	return s.saved, s.invalid, s.err
}

// dispatchInputs dispatches a claim through a fake server and returns the path
// and inputs the server received.
func dispatchInputs(t *testing.T, models SavedModels, c Claim) (string, map[string]string) {
	t.Helper()
	var path string
	var body struct {
		Inputs map[string]string `json:"inputs"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding the request: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if _, err := (GitHub{Endpoint: srv.URL, Token: "t", Workflow: "run.yml", Branch: "main",
		Client: srv.Client(), Models: models}).Dispatch(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	return path, body.Inputs
}

func TestDispatchSendsOnlyTheSavedPhasesModels(t *testing.T) {
	claim := Claim{RunID: "FRG-1", Repo: "octo/scratch", Attempt: 1}
	base := map[string]string{"run_id": "FRG-1", "attempt": "1"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{"run_id": "FRG-1", "attempt": "1"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	cases := map[string]struct {
		saved runner.ModelChoice
		want  map[string]string
	}{
		"nothing saved": {runner.ModelChoice{}, base},
		"plan only":     {runner.ModelChoice{Plan: "opencode-go/claude-haiku-5-5"}, with("plan_models", "opencode-go/claude-haiku-5-5")},
		"build only":    {runner.ModelChoice{Build: "opencode-go/claude-haiku-5-5"}, with("model", "opencode-go/claude-haiku-5-5")},
		"review only": {runner.ModelChoice{Review: "opencode-go/claude-haiku-5-5"},
			with("review_models", "opencode-go/claude-haiku-5-5,opencode-go/muse-ember-1.1")},
		"all three": {runner.ModelChoice{Plan: "opencode-go/muse-ember-1.1", Build: "opencode-go/claude-haiku-5-5", Review: "opencode-go/deepseek-v4.1-flash"},
			with("plan_models", "opencode-go/muse-ember-1.1", "model", "opencode-go/claude-haiku-5-5",
				"review_models", "opencode-go/deepseek-v4.1-flash,opencode-go/muse-ember-1.1")},
	}
	for name, tc := range cases {
		path, got := dispatchInputs(t, &stubSavedModels{saved: tc.saved}, claim)
		if path != "/repos/octo/scratch/actions/workflows/run.yml/dispatches" {
			t.Errorf("%s: path = %q", name, path)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: inputs = %v, want %v", name, got, tc.want)
		}
	}
}

func TestDispatchSendsNoModelsWhenTheReadFailsOrThereIsNoReader(t *testing.T) {
	claim := Claim{RunID: "FRG-1", Repo: "octo/scratch", Attempt: 1}
	want := map[string]string{"run_id": "FRG-1", "attempt": "1"}
	if _, got := dispatchInputs(t, &stubSavedModels{err: errors.New("no document")}, claim); !reflect.DeepEqual(got, want) {
		t.Errorf("failed read: inputs = %v, want %v", got, want)
	}
	if got := (GitHub{Models: &stubSavedModels{saved: runner.ModelChoice{Build: "p/b"}, err: errors.New("no document")}}).SavedChoice(context.Background()); got != (runner.ModelChoice{}) {
		t.Errorf("failed read: saved choice = %v, want none, as the dispatch sends", got)
	}
	if _, got := dispatchInputs(t, nil, claim); !reflect.DeepEqual(got, want) {
		t.Errorf("no reader: inputs = %v, want %v", got, want)
	}
}

func TestDispatchKeepsTheModelsBesideThePlanStage(t *testing.T) {
	claim := Claim{RunID: "FRG-1", Repo: "octo/scratch", Attempt: 1, Stage: StagePlan}
	_, got := dispatchInputs(t, &stubSavedModels{saved: runner.ModelChoice{Plan: "opencode-go/claude-haiku-5-5"}}, claim)
	want := map[string]string{"run_id": "FRG-1", "attempt": "1", "stage": "plan", "plan_models": "opencode-go/claude-haiku-5-5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inputs = %v, want %v", got, want)
	}
}

func TestModelInputsDropsDefaultReviewModelsTheBuildMayRun(t *testing.T) {
	if got := modelInputs(runner.ModelChoice{}); len(got) != 0 {
		t.Fatalf("nothing saved: inputs = %v, want none", got)
	}
	// The review is chosen, so the default review list follows it unless the
	// build model is in it.
	got := modelInputs(runner.ModelChoice{Build: "opencode-go/muse-ember-1.1", Review: "opencode-go/claude-haiku-5-5"})
	if want := "opencode-go/claude-haiku-5-5"; got["review_models"] != want {
		t.Fatalf("review_models = %q, want %q with the default review model being the build", got["review_models"], want)
	}
	// The chosen review is not listed twice.
	got = modelInputs(runner.ModelChoice{Review: "opencode-go/muse-ember-1.1"})
	if want := "opencode-go/muse-ember-1.1"; got["review_models"] != want {
		t.Fatalf("review_models = %q, want %q", got["review_models"], want)
	}
}

func TestModelChoiceReaderReadsOnceAndLogsAFailureOnce(t *testing.T) {
	var logs bytes.Buffer
	src := &stubSavedModels{err: errors.New("no document")}
	r := NewModelChoiceReader(src, slog.New(slog.NewTextHandler(&logs, nil)))
	for range 3 {
		if _, _, err := r.Saved(context.Background()); err == nil {
			t.Fatal("want the read's error")
		}
	}
	if src.reads != 1 {
		t.Fatalf("reads = %d, want 1", src.reads)
	}
	if n := strings.Count(logs.String(), "modelChoiceNotRead"); n != 1 {
		t.Fatalf("modelChoiceNotRead logged %d times, want 1: %s", n, logs.String())
	}
}

func TestModelChoiceReaderServesTheSavedChoiceWithoutLogging(t *testing.T) {
	var logs bytes.Buffer
	src := &stubSavedModels{saved: runner.ModelChoice{Build: "opencode-go/claude-haiku-5-5"}}
	r := NewModelChoiceReader(src, slog.New(slog.NewTextHandler(&logs, nil)))
	got, _, err := r.Saved(context.Background())
	if err != nil || got != src.saved {
		t.Fatalf("Saved = %+v, %v, want %+v", got, err, src.saved)
	}
	if logs.Len() != 0 {
		t.Fatalf("logged %q on a good read", logs.String())
	}
}

func TestModelChoiceReaderLogsEachInvalidPhaseOnce(t *testing.T) {
	var logs bytes.Buffer
	src := &stubSavedModels{saved: runner.ModelChoice{Build: "opencode-go/claude-haiku-5-5"}, invalid: []runner.Phase{runner.PhasePlan, runner.PhaseReview}}
	r := NewModelChoiceReader(src, slog.New(slog.NewTextHandler(&logs, nil)))
	for range 3 {
		got, invalid, err := r.Saved(context.Background())
		if err != nil || got != src.saved || len(invalid) != 2 {
			t.Fatalf("Saved = %+v %v %v", got, invalid, err)
		}
	}
	if n := strings.Count(logs.String(), "modelChoiceInvalid"); n != 2 {
		t.Fatalf("modelChoiceInvalid logged %d times, want 2: %s", n, logs.String())
	}
	for _, phase := range []string{"phase=plan", "phase=review"} {
		if !strings.Contains(logs.String(), phase) {
			t.Errorf("log lacks %s: %s", phase, logs.String())
		}
	}
}

func TestDispatchSendsTheValidSavedPhasesWhenAnotherIsInvalid(t *testing.T) {
	src := &stubSavedModels{saved: runner.ModelChoice{Build: "opencode-go/claude-haiku-5-5"}, invalid: []runner.Phase{runner.PhasePlan}}
	_, got := dispatchInputs(t, src, Claim{RunID: "FRG-1", Repo: "octo/scratch", Attempt: 1})
	want := map[string]string{"run_id": "FRG-1", "attempt": "1", "model": "opencode-go/claude-haiku-5-5"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inputs = %v, want %v", got, want)
	}
}
