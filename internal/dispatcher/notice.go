package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PollInterval is the default poll interval, 15 minutes, and the latest the next
// scheduled poll comes on the schedule in infra/dispatcher.tf, which also lets
// the owner save 10. noticeLease must outlast the job's 600s timeout, so a live
// poll's claim is never taken from it.
const (
	PollInterval      = DefaultPollMinutes * time.Minute
	noticeLease       = 15 * time.Minute
	deferralClass     = "deferral:"
	deferralNoticeKey = "deferral-"
)

// Notice is one systemic-failure notice: what failed, and the link that
// leads to it. ID names it in the store, so it is raised at most once, or, when
// Until is set, once until then.
type Notice struct {
	ID     string
	Class  string
	Detail string
	Link   string
	Until  time.Time
}

// Text is the notice as posted: its class, detail and link, never anything the
// run or its ticket wrote.
func (n Notice) Text() string {
	var parts []string
	for _, part := range []string{n.Class, n.Detail, n.Link} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " ")
}

// Notices keeps the notices waiting to be posted.
//
// Raise creates a notice unless one with its ID exists. One that carries an Until
// stands only until then, and takes the earlier of its own and the one raised
// over it. Claim takes every
// pending notice, and any claimed before staleBefore, in one transaction, so
// two polls never post the same one; Posted and Unclaim settle a claim. Clear
// removes a notice whose condition has lifted, so raising its ID again is a new
// notice; clearing one that does not exist is not an error.
type Notices interface {
	Raise(ctx context.Context, n Notice, at time.Time) error
	Claim(ctx context.Context, at, staleBefore time.Time) ([]Notice, error)
	Posted(ctx context.Context, id string, at time.Time) error
	Unclaim(ctx context.Context, id string) error
	Clear(ctx context.Context, id string) error
}

// Breaker reports whether a systemic stop has halted every dispatch, until an
// operator's runner reset-breaker clears it.
type Breaker interface {
	Tripped(ctx context.Context) (bool, error)
}

// Poster posts one notice.
type Poster interface {
	Post(ctx context.Context, n Notice) error
}

// Spender reads the spend FR-22's ceilings measure as it stands at a moment:
// what the ledger holds reserved, and the settled cost inside each of cfg's
// windows ending then, summed from the poll's own snapshot of the settled run
// history rather than from a scan of its own, so a poll reads that history once
// (AC1). A nil history reads it in this call's transaction instead.
type Spender interface {
	Spend(ctx context.Context, cfg BudgetConfig, model string, at time.Time, history HistoryLoader) (Totals, Settled, error)
}

// postNotices posts every notice it can claim, opening the poster only once
// one is claimed. A notice it could not post is unclaimed for the next poll.
func postNotices(ctx context.Context, d Deps) error {
	at := d.Now()
	notices, err := d.Notices.Claim(ctx, at, at.Add(-noticeLease))
	if err != nil {
		return err
	}
	if len(notices) == 0 {
		return nil
	}
	poster, err := d.OpenPoster(ctx)
	if err != nil {
		d.Logger.Error("noticePosterUnavailable", "notices", len(notices), "err", err.Error())
		errs := []error{err}
		for _, n := range notices {
			errs = append(errs, d.Notices.Unclaim(ctx, n.ID))
		}
		return errors.Join(errs...)
	}
	var errs []error
	for _, n := range notices {
		if err := poster.Post(ctx, n); err != nil {
			d.Logger.Error("noticePostFailed", "notice", n.ID, "class", n.Class, "err", err.Error())
			errs = append(errs, err, d.Notices.Unclaim(ctx, n.ID))
			continue
		}
		if err := d.Notices.Posted(ctx, n.ID, d.Now()); err != nil {
			errs = append(errs, err)
			continue
		}
		d.Logger.Info("noticePosted", "notice", n.ID, "class", n.Class)
	}
	return errors.Join(errs...)
}

// noticeDeferral raises a notice for a run the budget ceiling withheld, when
// that ceiling would still withhold it at the next poll: once per ceiling per
// window, reporting whether it raised one; detail is the notice's detail. A
// run with no issue link raises none, since a notice carries one. A failed read
// or write is logged, and the next poll asks again.
//
// A window noticeLiveHold also raises for shares its notice. When that window
// resets is not known here, so the notice stands for a whole period, which a live
// reading then cuts to the real reset.
func noticeDeferral(ctx context.Context, d Deps, cfg BudgetConfig, model string, estimate Reservation, ceiling, link, detail string, history HistoryLoader) bool {
	at := d.Now()
	start, ok := cfg.ceilingStart(ceiling, at)
	if !ok || link == "" {
		return false
	}
	reserved, settled, err := d.Queue.Spend(ctx, cfg, model, at.Add(PollInterval), history)
	if err != nil {
		d.Logger.Warn("deferralSpendUnread", "ceiling", ceiling, "err", err.Error())
		return false
	}
	if !stillBinds(cfg, model, reserved, settled, estimate, ceiling) {
		return false
	}
	n := Notice{ID: deferralNoticeID(ceiling, start), Class: deferralClass + ceiling, Detail: detail, Link: link}
	if i := slices.IndexFunc(cfg.ProviderWindows, func(w Window) bool { return w.Name == ceiling }); i >= 0 && longLiveWindow(ceiling) {
		n.ID, n.Until = deferralNoticeKey+ceiling, at.Add(cfg.ProviderWindows[i].Period)
	}
	return raiseDeferral(ctx, d, n, ceiling, at)
}

// noticeLiveHold raises the notice of a run held by the plan's live week or month,
// which can last long enough for the owner to prefer a free model: once until that
// window resets, whether the live reading or the look-back held a run first. The 5h
// window raises none, nor does one that resets by the next poll or a run with no
// issue link.
func noticeLiveHold(ctx context.Context, d Deps, held GoUsageWindow, link, detail string) bool {
	at, ceiling := d.Now(), ceilingOf(held.Binding())
	if link == "" || !longLiveWindow(ceiling) || !held.ResetsAt.After(at.Add(PollInterval)) {
		return false
	}
	if detail != "" {
		detail += "; it resets at " + held.resetWords()
	}
	n := Notice{ID: deferralNoticeKey + ceiling, Class: deferralClass + ceiling, Detail: detail, Link: link, Until: held.ResetsAt}
	return raiseDeferral(ctx, d, n, ceiling, at)
}

// longLiveWindow reports whether ceiling is the week or month of the plan whose
// usage is read live.
func longLiveWindow(ceiling string) bool {
	return ceiling == GoUsagePlan+"-week" || ceiling == GoUsagePlan+"-month"
}

func raiseDeferral(ctx context.Context, d Deps, n Notice, ceiling string, at time.Time) bool {
	if err := d.Notices.Raise(ctx, n, at); err != nil {
		d.Logger.Warn("deferralNoticeNotRaised", "ceiling", ceiling, "err", err.Error())
		return false
	}
	return true
}

// deferralChoices is a deferral notice's detail: the plan whose budget held
// the run, the ceiling that binds, and the owner's choices of waiting or, when
// one of the plan's own windows or model caps binds, naming free build and
// review models on a ticket. It is empty for a ceiling it cannot name.
func deferralChoices(cfg BudgetConfig, ceiling, plan string, freeTiers [][]string) string {
	held := ceilingName(cfg, ceiling)
	if held == "" {
		return ""
	}
	detail := "plan " + plan + ": wait for " + held + " to reset"
	if !cfg.isProviderCeiling(ceiling) {
		return detail
	}
	var free []string
	for _, models := range freeTiers {
		for _, m := range models {
			if !slices.Contains(free, m) {
				free = append(free, m)
			}
		}
	}
	if len(free) == 0 {
		return detail
	}
	return detail + ", or name free build and review models on a ticket: " + strings.Join(free, ", ") +
		" (a private repository also needs the plan's private opt-in)"
}

// ceilingName is how a notice names ceiling among cfg's, empty for one cfg
// does not carry.
func ceilingName(cfg BudgetConfig, ceiling string) string {
	switch ceiling {
	case CeilingCash:
		return "its cash ceiling"
	case CeilingRunnerMinutes:
		return "its runner-minutes ceiling"
	}
	if slices.ContainsFunc(cfg.ProviderWindows, func(w Window) bool { return w.Name == ceiling }) {
		return "its " + ceiling + " window"
	}
	for _, w := range cfg.ModelCaps {
		if w.Name == ceiling {
			return "its cap on " + ceiling
		}
	}
	return ""
}

// deferralNoticeID names the one notice a ceiling raises in the window
// starting at start; a model cap's name carries a slash, which a document id
// cannot.
func deferralNoticeID(ceiling string, start time.Time) string {
	return deferralNoticeKey + url.PathEscape(ceiling) + "-" + strconv.FormatInt(start.Unix(), 10)
}

// Slack posts notices to a Slack incoming webhook.
type Slack struct {
	// Webhook is the incoming webhook's URL, a credential no error may carry.
	Webhook string
	Client  *http.Client
}

// Post sends the notice's text. Any 2xx is a post.
func (s Slack) Post(ctx context.Context, n Notice) error {
	body, err := json.Marshal(map[string]string{"text": n.Text()})
	if err != nil {
		return fmt.Errorf("encoding notice %s: %w", n.ID, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Webhook, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("building notice %s: the webhook URL does not parse", n.ID)
	}
	req.Header.Set("Content-Type", "application/json")
	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("posting notice %s: %w", n.ID, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBytes))
	return fmt.Errorf("slack refused notice %s: %s: %s", n.ID, res.Status, snippet(raw))
}
