package runner

import (
	"testing"
)

// TestStateReadingsMatchesEachTicketFindingByItsText covers how a reply's block
// is read: only a ticket finding takes a reading, a line names a finding only
// when the separator follows its whole text, an empty reading is no reading,
// the last block wins and a reply with none keeps what the finding had.
func TestStateReadingsMatchesEachTicketFindingByItsText(t *testing.T) {
	const (
		short = "ticket: AC2"
		long  = "ticket: AC2 and AC3 contradict"
		diff  = "the retry is unbounded"
	)
	findings := func() []pendingFinding {
		out := lineFindings([]string{short, long, diff})
		out[0].reading = "kept"
		return out
	}
	for _, tt := range []struct {
		name  string
		reply string
		want  []string
	}{
		{"no block keeps the earlier reading", "no block here", []string{"kept", "", ""}},
		{"a longer finding is not the shorter one's line", readingsBlock(reading(long, "AC2 wins")), []string{"kept", "AC2 wins", ""}},
		{"an ordinary finding takes no reading", readingsBlock(reading(diff, "bounded")), []string{"kept", "", ""}},
		{"an empty reading is none", readingsBlock(short + " =>   "), []string{"kept", "", ""}},
		{"the last block wins", readingsBlock(reading(short, "first")) + "\n" + readingsBlock(reading(short, "second")), []string{"second", "", ""}},
		{"a graded line names the finding", readingsBlock("med: " + reading(long, "graded")), []string{"kept", "graded", ""}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := stateReadings(tt.reply, findings())
			for i, want := range tt.want {
				if got[i].reading != want {
					t.Fatalf("finding %q reading = %q, want %q", got[i].text, got[i].reading, want)
				}
			}
		})
	}
}

// TestStateReadingsGivesALineToTheLongestFindingItNames: when one finding's
// text begins another's, the line naming the longer goes to it alone.
func TestStateReadingsGivesALineToTheLongestFindingItNames(t *testing.T) {
	const (
		short = "ticket: AC2"
		long  = "ticket: AC2 => AC3 conflict"
	)
	got := stateReadings(readingsBlock(reading(long, "AC3 wins")), lineFindings([]string{short, long}))
	if got[0].reading != "" || got[1].reading != "AC3 wins" {
		t.Fatalf("readings = %q, %q; want only the longer finding's set", got[0].reading, got[1].reading)
	}
}
