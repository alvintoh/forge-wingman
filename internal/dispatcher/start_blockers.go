package dispatcher

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/linear"
)

const (
	// startBlockersTimeout bounds the whole step, which the claims' dispatch waits on.
	startBlockersTimeout = 30 * time.Second
	// startSettleTimeout bounds settling one hand-over, which outlives the poll's
	// own deadline.
	startSettleTimeout = 10 * time.Second
)

// BlockerStart is the record of who handed a ticket over: the owner, or the poll
// by itself because another ticket waits on it.
type BlockerStart struct {
	// Owner is whether the ticket is the owner's: the owner or a start handed it
	// over, or the owner took it back. The poll never hands over the owner's
	// ticket, and only the owner's ticket has its blockers started.
	Owner bool
	// From is the ticket's last change as read before the poll handed it over.
	From time.Time
	// Confirmed is whether Linear confirmed the poll's delegation.
	Confirmed bool
}

// BlockerStarts keeps one BlockerStart per ticket.
type BlockerStarts interface {
	// BlockerStarts reads the named tickets' records; a ticket with none is absent.
	BlockerStarts(ctx context.Context, tickets []string) (map[string]BlockerStart, error)
	// RecordOwner records that the ticket is the owner's, over any record it has.
	RecordOwner(ctx context.Context, ticket string, at time.Time) error
	// BeginBlockerStart records that a ticket last changed at from is about to be
	// handed over. It reports false when it was already, unless that hand-over was
	// begun from the same time and never confirmed.
	BeginBlockerStart(ctx context.Context, ticket string, from, at time.Time) (bool, error)
	// ConfirmBlockerStart records that Linear confirmed the delegation of a ticket
	// last changed at from.
	ConfirmBlockerStart(ctx context.Context, ticket string, from, at time.Time) error
	// DropBlockerStart takes back the hand-over begun at begun, which Linear
	// refused. A record that was confirmed, begun again or made the owner's since
	// is kept.
	DropBlockerStart(ctx context.Context, ticket string, begun time.Time) error
}

// blockerMarks is what one poll read before it may hand over a blocker: the
// lower-cased Linear projects the rule runs in, and the records of their open
// tickets that are delegated or block another. The zero value starts nothing.
type blockerMarks struct {
	projects map[string]bool
	starts   map[string]BlockerStart
}

// starting reports whether the rule runs in the Linear project named project.
func (m blockerMarks) starting(project string) bool { return m.projects[strings.ToLower(project)] }

// allows reports whether the record of issue, which has no delegate, leaves the
// rule free to hand it over: there is none, or the hand-over it records never
// landed. One that may have landed was read as taken back.
func (m blockerMarks) allows(issue Issue) bool {
	start, ok := m.starts[issue.ID]
	return !ok || !start.Owner && !start.Confirmed
}

// ownerHandedOver reports whether issue's delegate was set by the owner or a
// start, and not by the rule.
func (m blockerMarks) ownerHandedOver(issue Issue) bool {
	return issue.DelegatedTo != "" && m.starts[issue.ID].Owner
}

// readBlockerMarks reads those records for every Linear project whose
// clear-blockers setting is on. It records as the owner's each delegated ticket
// that has none, since the rule writes its own before it delegates, and each
// ticket the rule handed over whose delegate has gone since. A failed read starts
// nothing this poll.
func readBlockerMarks(ctx context.Context, d Deps, projects []PhaseProject, issues []Issue) blockerMarks {
	starts := d.ProjectPhases.Starts
	if starts == nil {
		return blockerMarks{}
	}
	m := blockerMarks{projects: map[string]bool{}}
	for _, p := range projects {
		if clearsProject(projects, p.LinearProject) {
			m.projects[strings.ToLower(p.LinearProject)] = true
		}
	}
	var open []Issue
	blocks := map[string]bool{}
	for _, issue := range issues {
		if ticketOpen(issue.StateType) && m.starting(issue.Project) {
			open = append(open, issue)
			for _, id := range issue.BlockedByOpen {
				blocks[id] = true
			}
		}
	}
	open = slices.DeleteFunc(open, func(i Issue) bool { return i.DelegatedTo == "" && !blocks[i.ID] })
	if len(open) == 0 {
		return m
	}
	ids := make([]string, 0, len(open))
	for _, issue := range open {
		ids = append(ids, issue.ID)
	}
	var err error
	if m.starts, err = starts.BlockerStarts(ctx, ids); err != nil {
		d.Logger.Warn("blockerStartsUnread", "tickets", len(ids), "err", err.Error())
		return blockerMarks{}
	}
	for _, issue := range open {
		start, recorded := m.starts[issue.ID]
		handedOver := !recorded && issue.DelegatedTo != ""
		// A read no later than the hand-over cannot show its delegate gone.
		takenBack := recorded && issue.DelegatedTo == "" && issue.UpdatedAt.After(start.From)
		if start.Owner || !handedOver && !takenBack {
			continue
		}
		start.Owner = true
		m.starts[issue.ID] = start
		if err := starts.RecordOwner(ctx, issue.ID, d.Now()); err != nil {
			d.Logger.Warn("ticketOwnerNotRecorded", "ticket", issue.ID, "takenBack", takenBack, "err", err.Error())
			continue
		}
		if takenBack {
			d.Logger.Info("blockerTakenBack", "ticket", issue.ID)
		}
	}
	return m
}

// startBlockers hands over the open blockers, direct and indirect, of each
// waiting ticket the owner or a start handed over, in every project that is
// running and has its clear-blockers setting on. tried is what a start carried out
// this poll covers. A hand-over that fails is logged and tried again by the next
// poll, and no failure here fails this one.
func startBlockers(ctx context.Context, d Deps, projects []PhaseProject, views []phaseView, reads map[string]RepoReach, marks blockerMarks, tried map[string]bool) {
	ctx, cancel := context.WithTimeout(ctx, startBlockersTimeout)
	defer cancel()
	for i, p := range projects {
		if p.Paused {
			continue
		}
		v := views[i]
		for _, blocker := range openBlockers(v.issues, waitingTickets(p, v, marks)) {
			repo := blockerRepository(projects, p, blocker, v.runs, marks)
			if repo == "" || tried[blocker.ID] {
				continue
			}
			tried[blocker.ID] = true
			if !reads[strings.ToLower(repo)].Reachable {
				d.Logger.Info("blockerNotStarted", "ticket", blocker.ID, "repo", repo, "reason", StartRefusedUnreachable)
				continue
			}
			if ctx.Err() != nil {
				d.Logger.Warn("blockersNotAllStarted", "err", ctx.Err().Error())
				return
			}
			startBlocker(ctx, d, repo, blocker)
		}
	}
}

// waitingTickets is the ids of p's open tickets, in any phase, that the owner or a
// start handed over and whose run waits for a claim.
func waitingTickets(p PhaseProject, v phaseView, marks blockerMarks) []string {
	var ids []string
	for _, issue := range v.issues {
		if _, reason, _ := repository(issue.Labels, []string{p.Repository}); reason != "" {
			continue
		}
		if ticketOpen(issue.StateType) && marks.ownerHandedOver(issue) && v.runs[issue.ID].Queued {
			ids = append(ids, issue.ID)
		}
	}
	return ids
}

// blockerRepository is the listed repository issue would be handed over for while
// p runs, or empty when it may not be: it has to pass the test a phase's ticket
// passes, under a project of p's Linear project that is p or is not stopped. A
// ticket with any run row was handed over before, and is not again: a run waiting
// for a decision reads as neither ended nor waiting.
func blockerRepository(projects []PhaseProject, p PhaseProject, issue Issue, runs map[string]TicketRun, marks blockerMarks) string {
	run, handedOver := runs[issue.ID]
	if handedOver || !marks.starting(p.LinearProject) || !marks.allows(issue) {
		return ""
	}
	for _, o := range projects {
		if strings.EqualFold(o.LinearProject, p.LinearProject) && (!o.Paused || o.Repository == p.Repository) &&
			phaseEligible(issue, o.Repository, run) {
			return o.Repository
		}
	}
	return ""
}

// startBlocker hands one blocker over. The hand-over is recorded as begun before
// it is made, and dropped again only when Linear is known to have refused it; one
// whose outcome was never learned stays begun, for a later poll to try again only
// while the ticket is unchanged since.
func startBlocker(ctx context.Context, d Deps, repo string, blocker Issue) {
	deps := d.ProjectPhases
	at := d.Now()
	begun, err := deps.Starts.BeginBlockerStart(ctx, blocker.ID, blocker.UpdatedAt, at)
	if err != nil {
		d.Logger.Warn("blockerStartFailed", "ticket", blocker.ID, "repo", repo, "err", err.Error())
		return
	}
	if !begun {
		return
	}
	startErr := deps.Issues.DelegateIssue(ctx, blocker.UUID)
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startSettleTimeout)
	defer cancel()
	delegated, refused := startErr == nil, false
	if startErr != nil {
		d.Logger.Warn("blockerStartFailed", "ticket", blocker.ID, "repo", repo, "err", startErr.Error())
		states, readErr := d.TicketStates.TicketStateTypes(settleCtx, []string{blocker.ID})
		state := states[blocker.ID]
		delegated = readErr == nil && state.Delegated
		refused = readErr == nil && state.StateType != "" && !state.Delegated &&
			!unanswered(startErr) && !errors.Is(startErr, linear.ErrServer)
	}
	switch {
	case delegated:
		d.Logger.Info("blockerStarted", "ticket", blocker.ID, "repo", repo)
		err = deps.Starts.ConfirmBlockerStart(settleCtx, blocker.ID, blocker.UpdatedAt, d.Now())
	case refused:
		err = deps.Starts.DropBlockerStart(settleCtx, blocker.ID, at)
	}
	if err != nil {
		d.Logger.Warn("blockerStartNotSettled", "ticket", blocker.ID, "delegated", delegated, "err", err.Error())
	}
}

// openBlockers is every open ticket of issues that a ticket named in from waits
// on, directly or through another, once each and in number order. A blocker that
// is not one of issues is not followed, and a ticket carrying the hold label passes
// nothing on.
func openBlockers(issues []Issue, from []string) []Issue {
	byID := make(map[string]Issue, len(issues))
	for _, issue := range issues {
		byID[issue.ID] = issue
	}
	reached := map[string]bool{}
	var out []Issue
	for next := slices.Clone(from); len(next) > 0; next = next[1:] {
		if carriesHoldLabel(byID[next[0]].Labels) {
			continue
		}
		for _, id := range byID[next[0]].BlockedByOpen {
			blocker, known := byID[id]
			if !known || reached[id] || !ticketOpen(blocker.StateType) {
				continue
			}
			reached[id] = true
			out = append(out, blocker)
			next = append(next, id)
		}
	}
	slices.SortFunc(out, func(a, b Issue) int { return compareTicketNumbers(a.ID, b.ID) })
	return out
}

// withBlockers is ids with the blocked tickets of issues that carry a delegate, and
// the open blockers of all of them, each once.
func withBlockers(issues []Issue, ids []string) []string {
	for _, issue := range issues {
		if issue.DelegatedTo != "" && len(issue.BlockedByOpen) > 0 && !slices.Contains(ids, issue.ID) {
			ids = append(ids, issue.ID)
		}
	}
	for _, blocker := range openBlockers(issues, ids) {
		if !slices.Contains(ids, blocker.ID) {
			ids = append(ids, blocker.ID)
		}
	}
	return ids
}

// compareTicketNumbers orders ticket ids by the number after their team prefix,
// then by the id itself. An id with no number reads as zero.
func compareTicketNumbers(a, b string) int {
	return cmp.Or(cmp.Compare(ticketNumber(a), ticketNumber(b)), strings.Compare(a, b))
}

func ticketNumber(id string) int {
	n, err := strconv.Atoi(id[strings.LastIndex(id, "-")+1:])
	if err != nil {
		return 0
	}
	return n
}
