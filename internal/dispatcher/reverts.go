package dispatcher

import (
	"regexp"
	"strconv"
	"strings"
)

// revertReach is how far past a word for reverting, in bytes, a body names what
// it takes back.
const revertReach = 200

var (
	// revertWord matches the words people revert with. It is wider than the
	// measurements' own patterns (revertBody, revertTitle), since here a revert
	// missed closes a ticket and one read too many only leaves it open.
	revertWord = regexp.MustCompile(`(?i)\b(?:revert(?:s|ed|ing)?|back(?:s|ed|ing)?[ -]out|roll(?:s|ed|ing)?[ -]?back)\b`)
	pullRef    = regexp.MustCompile(`(?i)(?:([\w.-]+/[\w.-]+)#|([\w.-]+/[\w.-]+)/pull/|#)(\d+)\b`)
	commitRef  = regexp.MustCompile(`(?i)\b[0-9a-f]{7,40}\b`)
)

// takenBack reports whether a merged pull request other than ownPull, the one the
// ticket's run opened, says it takes back work on ticket id: it names the ticket,
// or a merged pull request naming it, by number, address or merge commit. That can
// be anywhere when its title has a word for reverting, else within revertReach of
// one in its body.
func takenBack(closed []repoClosed, id, ownPull string) bool {
	for _, r := range closed {
		for _, pr := range r.prs {
			if pr.MergedAt.IsZero() || strings.EqualFold(pr.URL, ownPull) {
				continue
			}
			if revertWord.MatchString(pr.Title) && namesWork(closed, id, r.repo, pr.Title+"\n"+pr.Body) {
				return true
			}
			for _, at := range revertWord.FindAllStringIndex(pr.Body, -1) {
				if namesWork(closed, id, r.repo, pr.Body[at[0]:min(at[1]+revertReach, len(pr.Body))]) {
					return true
				}
			}
		}
	}
	return false
}

// namesWork reports whether text, from a pull request of repo, names ticket id or
// a merged pull request whose title carries it. A bare number is repo's own.
func namesWork(closed []repoClosed, id, repo, text string) bool {
	if hasWord(text, id) {
		return true
	}
	refs, commits := pullRef.FindAllStringSubmatch(text, -1), commitRef.FindAllString(text, -1)
	if len(refs) == 0 && len(commits) == 0 {
		return false
	}
	for _, r := range closed {
		for _, pr := range r.prs {
			if pr.MergedAt.IsZero() || !hasWord(pr.Title, id) {
				continue
			}
			for _, ref := range refs {
				named := ref[1] + ref[2]
				if named == "" {
					named = repo
				}
				if strings.EqualFold(named, r.repo) && ref[3] == strconv.Itoa(pr.Number) {
					return true
				}
			}
			for _, sha := range commits {
				if strings.HasPrefix(strings.ToLower(pr.MergeCommit), strings.ToLower(sha)) {
					return true
				}
			}
		}
	}
	return false
}
