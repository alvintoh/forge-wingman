package runner

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

func TestChoiceModelsAreTheDefaultProvidersRatedModels(t *testing.T) {
	want := []string{"opencode-go/claude-haiku-5-5", "opencode-go/deepseek-v4.1-flash", "opencode-go/glm-5.3", "opencode-go/muse-ember-1.1"}
	if got := ChoiceModels(); !slices.Equal(got, want) {
		t.Fatalf("ChoiceModels = %v, want %v", got, want)
	}
}

func TestWithDefaultsFillsOnlyTheUnchosenPhases(t *testing.T) {
	got := ModelChoice{Build: "opencode-go/claude-haiku-5-5"}.WithDefaults()
	want := ModelChoice{
		Plan: "opencode-go/deepseek-v4.1-flash", Build: "opencode-go/claude-haiku-5-5", Review: "opencode-go/muse-ember-1.1",
	}
	if got != want {
		t.Fatalf("WithDefaults = %+v, want %+v", got, want)
	}
}

func TestValidateModelChoiceRefusesWhatIsNotOffered(t *testing.T) {
	cases := map[string]ModelChoice{
		"plan typo":        {Plan: "opencode-go/deepseek-v4.1-flsh"},
		"build wrong host": {Build: "openrouter/deepseek-v4.1-flash"},
		"review bare name": {Review: "muse-ember-1.1"},
	}
	for name, c := range cases {
		err := ValidateModelChoice(c)
		if !errors.Is(err, ErrModelChoice) {
			t.Errorf("%s: err = %v, want ErrModelChoice", name, err)
		}
	}
	err := ValidateModelChoice(ModelChoice{Plan: "opencode-go/nope"})
	if err == nil || !strings.Contains(err.Error(), "plan model") {
		t.Fatalf("err = %v, want it to name the plan model", err)
	}
}

func TestValidateModelChoiceKeepsTheReviewOffTheBuilder(t *testing.T) {
	cases := map[string]ModelChoice{
		"review equals build":             {Build: "opencode-go/claude-haiku-5-5", Review: "opencode-go/claude-haiku-5-5"},
		"build equals the default review": {Build: "opencode-go/muse-ember-1.1"},
		"review equals the default build": {Review: "opencode-go/deepseek-v4.1-flash"},
	}
	for name, c := range cases {
		if err := ValidateModelChoice(c); !errors.Is(err, ErrModelChoice) {
			t.Errorf("%s: err = %v, want ErrModelChoice", name, err)
		}
	}
	for name, c := range map[string]ModelChoice{
		"nothing chosen": {},
		"all distinct":   {Plan: "opencode-go/claude-haiku-5-5", Build: "opencode-go/claude-haiku-5-5", Review: "opencode-go/muse-ember-1.1"},
	} {
		if err := ValidateModelChoice(c); err != nil {
			t.Errorf("%s: err = %v, want none", name, err)
		}
	}
}

func TestWithOverlaysOnlyThePostedPhases(t *testing.T) {
	const haiku, muse = "opencode-go/claude-haiku-5-5", "opencode-go/muse-ember-1.1"
	got, err := ModelChoice{Plan: haiku}.With(map[Phase]string{PhaseReview: haiku})
	if err != nil || got != (ModelChoice{Plan: haiku, Review: haiku}) {
		t.Fatalf("With = %+v, %v", got, err)
	}
	// Build and review swap in one request: neither half is valid against the old other half.
	got, err = ModelChoice{Build: haiku, Review: muse}.With(map[Phase]string{PhaseBuild: muse, PhaseReview: haiku})
	if err != nil || got != (ModelChoice{Build: muse, Review: haiku}) {
		t.Fatalf("swap = %+v, %v", got, err)
	}
}

func TestWithNamesTheSameFirstProblemWhateverTheMapOrder(t *testing.T) {
	models := map[Phase]string{PhasePlan: "", PhaseBuild: "", PhaseReview: ""}
	for range 50 {
		_, err := ModelChoice{}.With(models)
		if err == nil || !strings.Contains(err.Error(), "the build model is empty") {
			t.Fatalf("err = %v, want the build model named first", err)
		}
	}
}

func TestWithRefusesAnUnknownPhaseAnEmptyModelAnEmptySetAndAConflict(t *testing.T) {
	for name, models := range map[string]map[Phase]string{
		"unknown phase": {PhaseFix: "opencode-go/claude-haiku-5-5"},
		"empty phase":   {"": "opencode-go/claude-haiku-5-5"},
		"empty model":   {PhaseBuild: ""},
		"no phases":     {},
		"nil":           nil,
		"conflict":      {PhaseBuild: "opencode-go/muse-ember-1.1"},
		"not offered":   {PhasePlan: "opencode-go/other"},
	} {
		if _, err := (ModelChoice{}).With(models); !errors.Is(err, ErrModelChoice) {
			t.Errorf("%s: err = %v, want ErrModelChoice", name, err)
		}
	}
}

func TestValidDropsOnlyThePhasesThatAreNotValid(t *testing.T) {
	const haiku, retired = "opencode-go/claude-haiku-5-5", "opencode-go/retired"
	cases := map[string]struct {
		in      ModelChoice
		want    ModelChoice
		invalid []Phase
	}{
		"all valid":               {ModelChoice{Plan: haiku, Build: haiku}, ModelChoice{Plan: haiku, Build: haiku}, nil},
		"stale plan only":         {ModelChoice{Plan: retired, Build: haiku}, ModelChoice{Build: haiku}, []Phase{PhasePlan}},
		"stale build only":        {ModelChoice{Plan: haiku, Build: retired}, ModelChoice{Plan: haiku}, []Phase{PhaseBuild}},
		"stale review only":       {ModelChoice{Build: haiku, Review: retired}, ModelChoice{Build: haiku}, []Phase{PhaseReview}},
		"every phase stale":       {ModelChoice{Plan: retired, Build: retired, Review: retired}, ModelChoice{}, []Phase{PhasePlan, PhaseBuild, PhaseReview}},
		"build equals review":     {ModelChoice{Build: haiku, Review: haiku}, ModelChoice{Build: haiku}, []Phase{PhaseReview}},
		"build is default review": {ModelChoice{Plan: haiku, Build: "opencode-go/muse-ember-1.1"}, ModelChoice{Plan: haiku}, []Phase{PhaseBuild}},
		"review is default build": {ModelChoice{Review: "opencode-go/deepseek-v4.1-flash"}, ModelChoice{}, []Phase{PhaseReview}},
	}
	for name, tc := range cases {
		got, invalid := tc.in.Valid()
		if got != tc.want || !slices.Equal(invalid, tc.invalid) {
			t.Errorf("%s: Valid = %+v %v, want %+v %v", name, got, invalid, tc.want, tc.invalid)
		}
	}
}

func TestChoiceModelsListAModelOnlyTheCatalogueHolds(t *testing.T) {
	rates := map[string]providers.Rates{}
	for _, plan := range providers.Plans() {
		for _, model := range providers.RatedModels(plan) {
			rates[model], _ = providers.RatesFor(model)
		}
	}
	file := providers.NewCatalogue(rates)
	t.Cleanup(func() { providers.SetCatalogue(file) })
	extra := maps.Clone(rates)
	extra["opencode-go/new-model-9"] = rates["opencode-go/glm-5.3"]
	providers.SetCatalogue(providers.NewCatalogue(extra))
	if got := ChoiceModels(); !slices.Contains(got, "opencode-go/new-model-9") {
		t.Fatalf("ChoiceModels = %v, want the model the catalogue added", got)
	}
}
