package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// InboxStore lists the runs whose PR waits on the owner, newest first.
type InboxStore interface {
	Inbox(ctx context.Context, since time.Time, limit int) ([]store.InboxRun, error)
}

// PullLister reads title, draft, head and checks of many pull requests in one
// call, for the inbox to show.
type PullLister interface {
	PullSummaries(ctx context.Context, refs []dispatcher.PullRef) (map[dispatcher.PullRef]dispatcher.PullSummary, error)
}

// inbox serves GET /api/inbox, sharing one read among the requests inboxFlight
// holds in flight. A merged parameter naming a run answers for that run instead.
func (d Deps) inbox(inboxFlight *singleflight.Group) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if run := r.URL.Query().Get("merged"); run != "" {
			d.runMerged(w, r, run)
			return
		}
		if d.Inbox == nil {
			http.Error(w, "the inbox needs a run store", http.StatusServiceUnavailable)
			return
		}
		view, err, _ := inboxFlight.Do("inbox", func() (any, error) {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), inboxReadTimeout)
			defer cancel()
			return d.readInbox(ctx, time.Now())
		})
		if err != nil {
			d.Logger.Error("inboxNotRead", "err", err.Error())
			http.Error(w, "reading the inbox", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "private, max-age="+strconv.Itoa(inboxMaxAgeSeconds))
		writeJSON(w, http.StatusOK, view)
	}
}

// runMerged answers whether the run's PR is merged, which the list cannot say: it
// leaves out a merged run, a closed one and a cancelled one alike.
func (d Deps) runMerged(w http.ResponseWriter, r *http.Request, run string) {
	if d.Merger == nil || d.Runs == nil {
		http.Error(w, "reading a merge needs a run store and the merge token", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inboxReadTimeout)
	defer cancel()
	rec, err := d.Runs.GetRecord(ctx, run)
	if errors.Is(err, runner.ErrRecordNotFound) {
		http.Error(w, "no such run", http.StatusNotFound)
		return
	}
	if err != nil {
		d.Logger.Error("inboxMergedNotRead", "run", run, "err", err.Error())
		http.Error(w, "reading the run", http.StatusInternalServerError)
		return
	}
	merged := false
	if repo, number, err := dispatcher.ParsePullURL(rec.PRURL); err == nil {
		state, err := d.Merger.PullState(ctx, repo, number)
		if err != nil {
			d.Logger.Error("inboxMergedNotRead", "run", run, "err", err.Error())
			http.Error(w, "reading the pull request failed", http.StatusBadGateway)
			return
		}
		merged = state.Merged
	}
	writeJSON(w, http.StatusOK, mergedResponse{Merged: merged})
}

// mergedResponse is the inbox endpoint's answer to a merged parameter.
type mergedResponse struct {
	Merged bool `json:"merged"`
}

const (
	inboxLimit         = 100
	inboxMaxAgeSeconds = 30
	inboxReadTimeout   = 10 * time.Second
	// mergeTimeout bounds one merge request across its GitHub calls and its writes.
	mergeTimeout = 30 * time.Second
)

// inboxResponse is the inbox endpoint's wire shape. It carries no ticket body. A PR
// row's title is GitHub's; a stopped run, which has no PR to name it, carries the
// ticket's title and the reason it stopped for the page to word.
type inboxResponse struct {
	Runs []inboxRun `json:"runs"`
}

type inboxRun struct {
	Run    string `json:"run"`
	Ticket string `json:"ticket"`
	Repo   string `json:"repo"`
	Size   string `json:"size"`
	PRURL  string `json:"pr_url"`
	// WaitReason is why the PR waits for the owner, empty for a PR nothing but a
	// switch or a failed gate holds.
	WaitReason string `json:"wait_reason"`
	// WaitDetail names what holds auto-merge — its repository's choice, its settings
	// unread, or the escaped PR — absent when the reason needs none.
	WaitDetail string    `json:"wait_detail,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Attempt is the attempt the row is on, from 0, which a retry sends back to say
	// which it saw. Outcome and StopReason are how that attempt ended, Stopped says
	// it ended and waits for a retry whatever PR the row still names, and Retryable
	// whether the owner may retry it: a stopped run, or one whose PR is a draft.
	Attempt    int    `json:"attempt"`
	Outcome    string `json:"outcome,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	Stopped    bool   `json:"stopped,omitempty"`
	Retryable  bool   `json:"retryable"`
	// Title is GitHub's title for a PR row, absent where the read failed, and the
	// ticket's title for a stopped run.
	Title string `json:"title,omitempty"`
	// StopDetail is a stopped run's own words on why it stopped, free text the page shows as text.
	StopDetail string `json:"stop_detail,omitempty"`
	// The rest is GitHub's view of the PR as of the cached read, and is absent
	// where the read failed or the surface holds no merge token. The merge route
	// never trusts it: it reads the PR again.
	HeadSHA string       `json:"head_sha,omitempty"`
	Draft   *bool        `json:"draft,omitempty"`
	Checks  *inboxChecks `json:"checks,omitempty"`
}

// inboxChecks is how a PR's head checks stand: green, failing or pending, and
// the checks that say so.
type inboxChecks struct {
	State   string `json:"state"`
	Summary string `json:"summary"`
}

// readInbox lists the runs waiting on the owner. A run whose PR GitHub reports
// closed or merged is left out, since the run's record can lag a PR closed or
// merged outside the surface; one whose PR was not read stays. A PR whose checks
// are not green shows checks-not-green unless a draft or an unconfirmed decision,
// which block the merge first, names it; one marked for auto-merge whose
// repository's choice is off shows auto-merge-off instead. A run whose PR no
// reason holds shows auto-merge-off while the switch or its repository's choice is
// off, so a change to either shows without a new run. A PR marked for auto-merge
// that names no reason is left out only while the settings allow the merge and
// GitHub shows it requested, or the review that would request it still running;
// one whose request was declined or withdrawn, or that was not read, is listed,
// and so is a requested one a conflict or a failed go or web check stops.
func (d Deps) readInbox(ctx context.Context, now time.Time) (inboxResponse, error) {
	runs, err := d.Inbox.Inbox(ctx, now.Add(-runner.TrailingWindow), inboxLimit)
	if err != nil {
		return inboxResponse{}, err
	}
	// The switch and its repository's choice decide the fallback reason: a run with
	// no reason of its own shows auto-merge-off while either is off, so a change to
	// either shows without a new run. A settings read that fails leaves it off. The
	// escape latch is read live beside it, so every PR listed names the escape that
	// holds auto-merge off, however long ago its row was written.
	setting, settingsRead := store.AutoMergeSetting{}, false
	if d.AutoMerge != nil {
		if read, err := d.AutoMerge.Read(ctx); err == nil {
			setting, settingsRead = read, true
		}
	}
	switchOn := settingsRead && setting.Enabled
	pulls := d.pullSummaries(ctx, runs)
	out := inboxResponse{Runs: make([]inboxRun, 0, len(runs))}
	for _, r := range runs {
		reason := r.WaitReason
		repoOff := settingsRead && !setting.RepositoryOn(r.Repo)
		row := inboxRun{Run: r.Run, Ticket: r.Ticket, Repo: r.Repo, Size: r.Size,
			PRURL: r.PRURL, UpdatedAt: r.UpdatedAt, Attempt: r.Attempt, Outcome: r.Outcome, StopReason: r.StopReason}
		if r.Stopped {
			// A stopped run waits for a retry, not for a merge, so no switch or check holds it.
			row.Stopped, row.Retryable, row.Title, row.StopDetail = true, true, r.Title, r.StopDetail
			out.Runs = append(out.Runs, row)
			continue
		}
		// GitHub's reading decides whether the PR is still a draft; the row's reason
		// stands in for it where the read failed.
		row.Retryable = r.WaitReason == runner.WaitDraft
		if repo, number, err := dispatcher.ParsePullURL(r.PRURL); err == nil {
			if p, ok := pulls[dispatcher.PullRef{Repo: repo, Number: number}]; ok {
				if p.State == dispatcher.PullStateClosed || p.State == dispatcher.PullStateMerged {
					continue
				}
				if dispatcher.MergesItself(r.AutoMerged, setting.Allows(r.Repo), p) {
					continue
				}
				row.Title, row.HeadSHA, row.Draft = p.Title, p.HeadSHA, &p.Draft
				row.Retryable = p.Draft
				row.Checks = &inboxChecks{State: p.Checks, Summary: p.ChecksSummary}
				if p.Checks != dispatcher.CheckGreen && reason != runner.WaitUnconfirmedDecision && reason != runner.WaitDraft {
					reason = runner.WaitChecksNotGreen
				}
			}
		}
		if reason == "" {
			// The latch is named before the switch, as pr-meta names it.
			switch {
			case settingsRead && setting.Escaped.PR > 0:
				reason = runner.WaitEscapedPR
			case !switchOn || repoOff:
				reason = runner.WaitAutoMergeOff
			}
		}
		if r.AutoMerged && repoOff && reason == runner.WaitChecksNotGreen {
			reason = runner.WaitAutoMergeOff
		}
		row.WaitReason = string(reason)
		// The detail explains the reason the record named; a reason GitHub's
		// reading replaces it with carries no detail of its own.
		if reason == r.WaitReason {
			row.WaitDetail = r.WaitDetail
		} else if switchOn && repoOff && reason == runner.WaitAutoMergeOff {
			row.WaitDetail = dispatcher.RepositoryOffWords
		}
		// Every PR named while the latch holds says which PR escaped, whatever
		// its row recorded when it was written. Another repository's row must not
		// keep a stored detail that names the escaped PR.
		if settingsRead && setting.Escaped.PR > 0 {
			if !strings.EqualFold(setting.Escaped.Repo, r.Repo) && storedDetailNamesEscape(row.WaitDetail, setting.Escaped) {
				row.WaitDetail = ""
			}
			words := setting.Escaped.Words(r.Repo)
			if row.WaitDetail == "" {
				row.WaitDetail = words
			} else if !strings.Contains(row.WaitDetail, words) {
				row.WaitDetail += "; " + words
			}
		}
		out.Runs = append(out.Runs, row)
	}
	return out, nil
}

// storedDetailNamesEscape reports whether a stored wait detail names escape's
// repository or pull request, which another repository's row must not show.
func storedDetailNamesEscape(detail string, escape dispatcher.MergeEscape) bool {
	if detail == "" || escape.PR == 0 {
		return false
	}
	if escape.Repo != "" && strings.Contains(strings.ToLower(detail), strings.ToLower(escape.Repo)) {
		return true
	}
	return strings.Contains(detail, fmt.Sprintf("#%d", escape.PR))
}

// pullSummaries reads the listed PRs from GitHub in one request. A list the
// surface cannot enrich is still a list, so a failed read is logged and the
// rows go without GitHub's fields.
func (d Deps) pullSummaries(ctx context.Context, runs []store.InboxRun) map[dispatcher.PullRef]dispatcher.PullSummary {
	if d.Pulls == nil {
		return nil
	}
	var refs []dispatcher.PullRef
	for _, r := range runs {
		if r.Stopped {
			continue
		}
		if repo, number, err := dispatcher.ParsePullURL(r.PRURL); err == nil {
			refs = append(refs, dispatcher.PullRef{Repo: repo, Number: number})
		}
	}
	summaries, err := d.Pulls.PullSummaries(ctx, refs)
	if err != nil {
		d.Logger.Error("inboxPullsNotRead", "err", err.Error())
		return nil
	}
	return summaries
}
