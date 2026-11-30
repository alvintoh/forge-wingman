package dispatcher

import (
	"context"
	"log/slog"
)

// ReviewWIPReader is the owner's saved Review WIP as a reader reads it: the
// value and whether one is saved.
type ReviewWIPReader interface {
	Saved(ctx context.Context) (int, bool, error)
}

// EnvironmentReviewWIP reads WINGMAN_REVIEW_WIP, the value admission holds
// while the owner has saved none: the saved value supersedes it, so a reader
// resolves that first and parses this only when nothing is saved. Unset is
// DefaultLimits.ReviewWIP, and one that is set must be a positive whole number.
func EnvironmentReviewWIP(getenv func(string) string) (int, error) {
	var n int
	if err := positiveInt(getenv, "WINGMAN_REVIEW_WIP", &n); err != nil {
		return 0, err
	}
	if n == 0 {
		n = DefaultLimits.ReviewWIP
	}
	return n, nil
}

// SavedReviewWIP returns the owner's saved Review WIP while one is saved and in
// range, and false otherwise. No reader, a value that cannot be read, and one
// outside MinReviewWIP to MaxReviewWIP are all false; a failed read and an
// out-of-range value are logged.
func SavedReviewWIP(ctx context.Context, logger *slog.Logger, reader ReviewWIPReader) (int, bool) {
	if reader == nil {
		return 0, false
	}
	n, saved, err := reader.Saved(ctx)
	if err != nil {
		logger.Warn("reviewWIPNotRead", "err", err.Error())
		return 0, false
	}
	if !saved {
		return 0, false
	}
	if n < MinReviewWIP || n > MaxReviewWIP {
		logger.Warn("reviewWIPOutOfRange", "review_wip", n)
		return 0, false
	}
	return n, true
}

// EffectiveReviewWIP is the Review WIP admission holds: the owner's saved value
// while one is saved and in range, or env otherwise. A failed read and an
// out-of-range value are logged.
func EffectiveReviewWIP(ctx context.Context, logger *slog.Logger, reader ReviewWIPReader, env int) int {
	if n, ok := SavedReviewWIP(ctx, logger, reader); ok {
		return n
	}
	return env
}
