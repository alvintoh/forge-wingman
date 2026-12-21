package runner

import (
	"errors"
	"fmt"
	"slices"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// ErrModelChoice marks a choice the owner may not save, its message the reason.
var ErrModelChoice = errors.New("not a model choice")

// ModelChoice is a model for each phase; an empty one is not chosen.
type ModelChoice struct {
	Plan, Build, Review string
}

// ChoiceModels are the models the owner may choose: the rate-carded ones of the default model's provider.
func ChoiceModels() []string {
	return providers.RatedModels(Provider(embeddedModels.Default))
}

// Slot is the field holding phase's model, or nil for a phase that has none.
func (c *ModelChoice) Slot(phase Phase) *string {
	return map[Phase]*string{PhasePlan: &c.Plan, PhaseBuild: &c.Build, PhaseReview: &c.Review}[phase]
}

// WithDefaults is c with each phase that is not chosen set to its models.json default.
func (c ModelChoice) WithDefaults() ModelChoice {
	if c.Plan == "" {
		c.Plan = DefaultPlanModel()
	}
	if c.Build == "" {
		c.Build = DefaultModel()
	}
	if c.Review == "" {
		c.Review = DefaultReviewModels()[0]
	}
	return c
}

// ValidateModelChoice reports why c is not a choice the owner may save: a model that is
// not offered, or a review model the build model may also run.
func ValidateModelChoice(c ModelChoice) error {
	offered := ChoiceModels()
	for _, p := range []struct {
		phase Phase
		model string
	}{{PhasePlan, c.Plan}, {PhaseBuild, c.Build}, {PhaseReview, c.Review}} {
		if p.model != "" && !slices.Contains(offered, p.model) {
			return fmt.Errorf("%w: the %s model %q is not one of %v", ErrModelChoice, p.phase, p.model, offered)
		}
	}
	full := c.WithDefaults()
	if err := ValidateReviewModels([]string{full.Review}, full.Build); err != nil {
		return fmt.Errorf("%w: %w", ErrModelChoice, err)
	}
	return nil
}

// WithPhase is c with phase set to model, or the reason the result is not a valid choice.
func (c ModelChoice) WithPhase(phase Phase, model string) (ModelChoice, error) {
	slot := c.Slot(phase)
	if slot == nil {
		return c, fmt.Errorf("%w: the phase %q is not %s, %s or %s", ErrModelChoice, phase, PhasePlan, PhaseBuild, PhaseReview)
	}
	*slot = model
	if model == "" {
		return c, fmt.Errorf("%w: the %s model is empty", ErrModelChoice, phase)
	}
	return c, ValidateModelChoice(c)
}

// Valid is c without the phases that are not valid: a model that is not offered,
// and, when the review model and the build model clash, the review (or the build
// when only the build is chosen against the default review). The dropped phases
// are returned in plan, build, review order.
func (c ModelChoice) Valid() (ModelChoice, []Phase) {
	offered := ChoiceModels()
	var invalid []Phase
	if c.Plan != "" && !slices.Contains(offered, c.Plan) {
		c.Plan = ""
		invalid = append(invalid, PhasePlan)
	}
	dropBuild := c.Build != "" && !slices.Contains(offered, c.Build)
	dropReview := c.Review != "" && !slices.Contains(offered, c.Review)
	if dropBuild {
		c.Build = ""
	}
	if dropReview {
		c.Review = ""
	}
	if full := c.WithDefaults(); ValidateReviewModels([]string{full.Review}, full.Build) != nil {
		if c.Review != "" {
			dropReview = true
			c.Review = ""
		} else {
			dropBuild = true
			c.Build = ""
		}
	}
	if dropBuild {
		invalid = append(invalid, PhaseBuild)
	}
	if dropReview {
		invalid = append(invalid, PhaseReview)
	}
	return c, invalid
}
