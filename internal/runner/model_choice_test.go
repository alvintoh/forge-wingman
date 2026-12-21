package runner

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestChoiceModelsAreTheDefaultProvidersRatedModels(t *testing.T) {
	want := []string{"opencode-go/claude-haiku-5-5", "opencode-go/deepseek-v4.1-flash", "opencode-go/muse-ember-1.1"}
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

func TestWithPhaseSetsOnePhase(t *testing.T) {
	got, err := ModelChoice{}.WithPhase(PhaseReview, "opencode-go/claude-haiku-5-5")
	if err != nil || got != (ModelChoice{Review: "opencode-go/claude-haiku-5-5"}) {
		t.Fatalf("WithPhase = %+v, %v", got, err)
	}
	for phase, want := range map[Phase]ModelChoice{
		PhasePlan:  {Plan: "opencode-go/claude-haiku-5-5"},
		PhaseBuild: {Build: "opencode-go/claude-haiku-5-5"},
	} {
		if got, err := (ModelChoice{}).WithPhase(phase, "opencode-go/claude-haiku-5-5"); err != nil || got != want {
			t.Errorf("%s: WithPhase = %+v, %v, want %+v", phase, got, err, want)
		}
	}
}

func TestWithPhaseRefusesAnUnknownPhaseAnEmptyModelAndAConflict(t *testing.T) {
	for name, tc := range map[string]struct {
		phase Phase
		model string
	}{
		"unknown phase": {PhaseFix, "opencode-go/claude-haiku-5-5"},
		"empty phase":   {"", "opencode-go/claude-haiku-5-5"},
		"empty model":   {PhaseBuild, ""},
		"conflict":      {PhaseBuild, "opencode-go/muse-ember-1.1"},
		"not offered":   {PhasePlan, "opencode-go/other"},
	} {
		if _, err := (ModelChoice{}).WithPhase(tc.phase, tc.model); !errors.Is(err, ErrModelChoice) {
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
