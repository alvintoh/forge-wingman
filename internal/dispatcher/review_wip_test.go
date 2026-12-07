package dispatcher

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
)

// fakeReviewWIP is a ReviewWIPReader answering with the value it holds.
type fakeReviewWIP struct {
	value int
	saved bool
	err   error
}

func (f fakeReviewWIP) Saved(context.Context) (int, bool, error) { return f.value, f.saved, f.err }

// captureLogs returns a logger writing to the builder beside it.
func newLogCapture() (*slog.Logger, *strings.Builder) {
	var logs strings.Builder
	return slog.New(slog.NewTextHandler(&logs, nil)), &logs
}

func TestEnvironmentReviewWIPReadsTheVariable(t *testing.T) {
	n, err := EnvironmentReviewWIP(envOf(map[string]string{"WINGMAN_REVIEW_WIP": " 5 "}))
	if err != nil || n != 5 {
		t.Fatalf("review WIP = %d, %v, want the set 5", n, err)
	}
}

func TestEnvironmentReviewWIPIsTheDefaultWhenUnset(t *testing.T) {
	n, err := EnvironmentReviewWIP(envOf(nil))
	if err != nil || n != 3 {
		t.Fatalf("review WIP = %d, %v, want the default 3", n, err)
	}
}

func TestEnvironmentReviewWIPRefusesAnUnusableValue(t *testing.T) {
	for _, value := range []string{"0", "-1", "many", "1.5"} {
		n, err := EnvironmentReviewWIP(envOf(map[string]string{"WINGMAN_REVIEW_WIP": value}))
		if err == nil {
			t.Fatalf("%q = %d, want it refused", value, n)
		}
		if strings.Contains(err.Error(), "above the maximum") {
			t.Fatalf("%q: err = %q, want the not-positive refusal", value, err)
		}
	}
}

// TestEnvironmentReviewWIPRefusesAValueAboveTheMaximum names the key, the value
// and the maximum in its error, including for a value past int range.
func TestEnvironmentReviewWIPRefusesAValueAboveTheMaximum(t *testing.T) {
	for _, value := range []string{strconv.Itoa(MaxReviewWIP + 1), "99999999999999999999"} {
		n, err := EnvironmentReviewWIP(envOf(map[string]string{"WINGMAN_REVIEW_WIP": value}))
		if err == nil {
			t.Fatalf("%q = %d, want it refused", value, n)
		}
		for _, want := range []string{"WINGMAN_REVIEW_WIP", value, strconv.Itoa(MaxReviewWIP)} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%q: err = %q, want it to name %s", value, err, want)
			}
		}
	}
}

func TestEnvironmentReviewWIPAcceptsTheMaximum(t *testing.T) {
	n, err := EnvironmentReviewWIP(envOf(map[string]string{"WINGMAN_REVIEW_WIP": strconv.Itoa(MaxReviewWIP)}))
	if err != nil || n != MaxReviewWIP {
		t.Fatalf("review WIP = %d, %v, want the maximum %d", n, err, MaxReviewWIP)
	}
}

// TestEnvironmentReviewWIPRefusesANegativePastIntRangeAsNotPositive: a value
// below int range is refused as not positive, never as above the maximum.
func TestEnvironmentReviewWIPRefusesANegativePastIntRangeAsNotPositive(t *testing.T) {
	n, err := EnvironmentReviewWIP(envOf(map[string]string{"WINGMAN_REVIEW_WIP": "-99999999999999999999"}))
	if err == nil {
		t.Fatalf("review WIP = %d, want it refused", n)
	}
	if !strings.Contains(err.Error(), "is not a positive whole number") || strings.Contains(err.Error(), "above the maximum") {
		t.Fatalf("err = %q, want the not-positive refusal", err)
	}
}

func TestSavedReviewWIPReadsTheSavedValue(t *testing.T) {
	n, ok := SavedReviewWIP(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), fakeReviewWIP{value: 8, saved: true})
	if !ok || n != 8 {
		t.Fatalf("saved = %d, %v, want the saved 8", n, ok)
	}
}

func TestSavedReviewWIPReportsNoSave(t *testing.T) {
	for name, reader := range map[string]ReviewWIPReader{
		"no document":                 fakeReviewWIP{},
		"an in-range value with none": fakeReviewWIP{value: 8},
	} {
		t.Run(name, func(t *testing.T) {
			if n, ok := SavedReviewWIP(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), reader); ok {
				t.Fatalf("saved = %d, want none saved", n)
			}
		})
	}
}

func TestSavedReviewWIPReportsNoReader(t *testing.T) {
	if n, ok := SavedReviewWIP(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), nil); ok {
		t.Fatalf("saved = %d, want none saved", n)
	}
}

func TestSavedReviewWIPFallsBackWhenTheReadFails(t *testing.T) {
	logger, logs := newLogCapture()
	if n, ok := SavedReviewWIP(context.Background(), logger, fakeReviewWIP{err: context.DeadlineExceeded}); ok {
		t.Fatalf("saved = %d, want none saved", n)
	}
	if !strings.Contains(logs.String(), "reviewWIPNotRead") {
		t.Fatalf("no reviewWIPNotRead line in:\n%s", logs.String())
	}
}

func TestSavedReviewWIPFallsBackForAValueOutOfRange(t *testing.T) {
	for name, n := range map[string]int{"zero": 0, "below the range": -3, "above the range": MaxReviewWIP + 1} {
		t.Run(name, func(t *testing.T) {
			logger, logs := newLogCapture()
			if got, ok := SavedReviewWIP(context.Background(), logger, fakeReviewWIP{value: n, saved: true}); ok {
				t.Fatalf("saved = %d for a stored %d, want none saved", got, n)
			}
			if !strings.Contains(logs.String(), "reviewWIPOutOfRange") {
				t.Fatalf("no reviewWIPOutOfRange line in:\n%s", logs.String())
			}
		})
	}
}

func TestSavedReviewWIPLeavesAnInRangeValueAlone(t *testing.T) {
	for _, n := range []int{MinReviewWIP, MaxReviewWIP} {
		logger, logs := newLogCapture()
		if got, ok := SavedReviewWIP(context.Background(), logger, fakeReviewWIP{value: n, saved: true}); !ok || got != n || logs.Len() != 0 {
			t.Fatalf("saved = %d, %v for a stored %d, log %q, want it read silently", got, ok, n, logs.String())
		}
	}
}

func TestEffectiveReviewWIPUsesTheSavedValue(t *testing.T) {
	got := EffectiveReviewWIP(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), fakeReviewWIP{value: 8, saved: true}, 5)
	if got != 8 {
		t.Fatalf("review WIP = %d, want the saved 8", got)
	}
}

func TestEffectiveReviewWIPUsesEnvWhileNoneIsSaved(t *testing.T) {
	if got := EffectiveReviewWIP(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), fakeReviewWIP{}, 5); got != 5 {
		t.Fatalf("review WIP = %d, want the environment's 5", got)
	}
}

func TestEffectiveReviewWIPUsesEnvWhenTheReadFails(t *testing.T) {
	logger, logs := newLogCapture()
	if got := EffectiveReviewWIP(context.Background(), logger, fakeReviewWIP{err: io.ErrUnexpectedEOF}, 5); got != 5 {
		t.Fatalf("review WIP = %d, want the environment's 5", got)
	}
	if !strings.Contains(logs.String(), "reviewWIPNotRead") {
		t.Fatalf("no reviewWIPNotRead line in:\n%s", logs.String())
	}
}
