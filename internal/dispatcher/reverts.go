package dispatcher

import (
	"fmt"
	"regexp"
	"strings"
)

// These read a revert a person wrote as well as one GitHub's button made. They
// are wider than the measurements' own (revertBody, revertTitle), since here a
// revert missed closes a ticket and one read too many only leaves it open.
var (
	// revertLine matches a line opening with "Reverts #N" or "Reverts owner/repo#N",
	// behind any list, quote or emphasis marks.
	revertLine = regexp.MustCompile(`(?im)^(?:[ \t>*+_"'-]|\d{1,9}[.)]|\[[ x]\])*reverts:?[ \t]+(?:[\w.-]+/[\w.-]+)?#\d.*$`)
	pullRef    = regexp.MustCompile(`([\w.-]+/[\w.-]+)?#(\d+)`)
	// revertCommit matches the line git writes into a revert's message.
	revertCommit = regexp.MustCompile(`(?i)\bthis reverts commit ([0-9a-f]{7,40})\b`)
	// quotedRevert matches a title that quotes the one it takes back.
	quotedRevert = regexp.MustCompile(`(?i)^[^"“]*\brevert:?[ \t]*["“](.+)["”]`)
	titleNumber  = regexp.MustCompile(`\(#(\d+)\)$`)
	// revertsByTitle matches a title that is itself a revert, behind at most a
	// conventional prefix.
	revertsByTitle = regexp.MustCompile(`(?i)^(?:[a-z]+(?:\([^)]*\))?!?:[ \t]*)?revert\b`)
)

// standingMerges is the merged pull requests of closed that no merged revert
// takes back. A number is read in the repository it names, else the revert's own,
// and a commit or a quoted title in the revert's own, where a title several pull
// requests share takes back all of them.
func standingMerges(closed []repoClosed) []ClosedPR {
	key := func(repo string, number any) string { return strings.ToLower(fmt.Sprintf("%s#%v", repo, number)) }
	reverted := map[string]bool{}
	for _, r := range closed {
		for _, pr := range r.prs {
			if pr.MergedAt.IsZero() {
				continue
			}
			for _, line := range revertLine.FindAllString(pr.Body, -1) {
				for _, ref := range pullRef.FindAllStringSubmatch(line, -1) {
					repo := r.repo
					if ref[1] != "" {
						repo = ref[1]
					}
					reverted[key(repo, ref[2])] = true
				}
			}
			for _, m := range revertCommit.FindAllStringSubmatch(pr.Body, -1) {
				for _, other := range r.prs {
					if strings.HasPrefix(strings.ToLower(other.MergeCommit), strings.ToLower(m[1])) {
						reverted[key(r.repo, other.Number)] = true
					}
				}
			}
			quoted := quotedRevert.FindStringSubmatch(pr.Title)
			if quoted == nil {
				continue
			}
			if m := titleNumber.FindStringSubmatch(quoted[1]); m != nil {
				reverted[key(r.repo, m[1])] = true
			}
			for _, other := range r.prs {
				if other.Title == quoted[1] {
					reverted[key(r.repo, other.Number)] = true
				}
			}
		}
	}
	var out []ClosedPR
	for _, r := range closed {
		for _, pr := range r.prs {
			if !pr.MergedAt.IsZero() && !reverted[key(r.repo, pr.Number)] {
				out = append(out, pr)
			}
		}
	}
	return out
}
