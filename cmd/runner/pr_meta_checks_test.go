package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func TestPRMetaHoldsThePRWhenTheBranchChangesTheChecksFile(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	raw := encodedSummary(t, "42-1", now, func(s *runner.Summary) { s.Ready = true })
	sum := buildSummary(logger, raw, "42-1", prRecord.Ticket(), now)
	changed := prCheck{Planned: true, Changed: []string{runner.ChecksConfigPath}}
	if autoMerge(true, prRecord.Ticket(), sum, "", changed, autoMergeHold{}) {
		t.Fatal("auto-merge enabled for a branch that changes the gates file")
	}
	if !autoMerge(true, prRecord.Ticket(), sum, "", prCheck{Planned: true, Changed: []string{"a.go"}}, autoMergeHold{}) {
		t.Fatal("auto-merge disabled for a branch that leaves the gates file alone")
	}
	out := prOutputs("feat: ABC-1 x", prRecord.Ticket(), sum, "", true, false, changed)
	if out["needs_owner"] != "true" {
		t.Fatalf("needs_owner = %q, want true for a branch that changes the gates file", out["needs_owner"])
	}
	if got := waitReason(sum, changed, ""); got != "" {
		t.Fatalf("wait reason = %q, want none: a checks file change adds no wait reason", got)
	}
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", changed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Gates file changed") || !strings.Contains(body, runner.ChecksConfigPath) {
		t.Fatalf("body = %s, want a note that the gates file changed", body)
	}
}
