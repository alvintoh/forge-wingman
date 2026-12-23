package dispatcher

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// SavedModels is the owner's chosen model for each phase, the unchosen and the
// invalid ones empty, and the phases whose stored model is invalid.
type SavedModels interface {
	Saved(ctx context.Context) (runner.ModelChoice, []runner.Phase, error)
}

// ModelChoiceReader reads the owner's saved models once and serves that answer
// to every dispatch of a poll, logging a failed read once.
type ModelChoiceReader struct {
	src     SavedModels
	logger  *slog.Logger
	once    sync.Once
	saved   runner.ModelChoice
	invalid []runner.Phase
	err     error
}

// NewModelChoiceReader returns a reader over src.
func NewModelChoiceReader(src SavedModels, logger *slog.Logger) *ModelChoiceReader {
	return &ModelChoiceReader{src: src, logger: logger}
}

// Saved returns the saved models, read on the first call, logging each invalid phase once.
func (r *ModelChoiceReader) Saved(ctx context.Context) (runner.ModelChoice, []runner.Phase, error) {
	r.once.Do(func() {
		if r.saved, r.invalid, r.err = r.src.Saved(ctx); r.err != nil {
			r.logger.Warn("modelChoiceNotRead", "err", r.err.Error())
		}
		for _, p := range r.invalid {
			r.logger.Warn("modelChoiceInvalid", "phase", string(p))
		}
	})
	return r.saved, r.invalid, r.err
}

// modelInputs are the run workflow's model inputs for the phases the owner chose;
// a phase not chosen sends none, so the workflow's own default stands. The review
// list is the chosen model, then the default review models the build may not run.
func modelInputs(c runner.ModelChoice) map[string]string {
	in := map[string]string{}
	if c.Build != "" {
		in["model"] = c.Build
	}
	if c.Plan != "" {
		in["plan_models"] = c.Plan
	}
	if c.Review != "" {
		in["review_models"] = strings.Join(savedReviewModels(c), ",")
	}
	return in
}

// savedReviewModels is the review list a dispatch sends for the review c chose.
func savedReviewModels(c runner.ModelChoice) []string {
	build := c.WithDefaults().Build
	list := []string{c.Review}
	for _, m := range runner.DefaultReviewModels() {
		if m != c.Review && runner.ValidateReviewModels([]string{m}, build) == nil {
			list = append(list, m)
		}
	}
	return list
}
