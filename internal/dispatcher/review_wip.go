package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
)

// reviewWIPEnvKey is the variable EnvironmentReviewWIP reads.
const reviewWIPEnvKey = "WINGMAN_REVIEW_WIP"

// ReviewWIPReader is the owner's saved Review WIP as a reader reads it: the
// value and whether one is saved.
type ReviewWIPReader interface {
	Saved(ctx context.Context) (int, bool, error)
}

// EnvironmentReviewWIP reads WINGMAN_REVIEW_WIP, the value admission holds
// while the owner has saved none. The dispatcher parses it unconditionally at
// startup, so an unusable one stops the job even when a saved Review WIP would
// supersede it; a reader that resolves the save first parses it only when
// nothing is saved. Unset is DefaultLimits.ReviewWIP, and one that is set must
// be a whole number from MinReviewWIP to MaxReviewWIP.
func EnvironmentReviewWIP(getenv func(string) string) (int, error) {
	raw := strings.TrimSpace(getenv(reviewWIPEnvKey))
	if aboveIntRange(raw) {
		return 0, fmt.Errorf("%s = %q is above the maximum %d", reviewWIPEnvKey, raw, MaxReviewWIP)
	}
	var n int
	if err := positiveInt(getenv, reviewWIPEnvKey, &n); err != nil {
		return 0, err
	}
	if n == 0 {
		n = DefaultLimits.ReviewWIP
	}
	if n > MaxReviewWIP {
		return 0, fmt.Errorf("%s = %q is above the maximum %d", reviewWIPEnvKey, raw, MaxReviewWIP)
	}
	return n, nil
}

// aboveIntRange reports whether raw is a whole number too large for int, which
// Atoi refuses as a range error rather than a value to compare with the
// maximum.
func aboveIntRange(raw string) bool {
	if _, err := strconv.Atoi(raw); !errors.Is(err, strconv.ErrRange) {
		return false
	}
	return !strings.HasPrefix(raw, "-")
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
