package dispatcher

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/money"
)

// GoUsagePlan is the paid plan whose live usage GoUsageEndpoint reports.
const GoUsagePlan = "opencode-go"

// GoUsageEndpoint is the plan's usage route, the only source of the usage a
// plan's own fixed limits cannot see. The vendor's own client reads it, and on
// 2026-11-09 it answered {"usage":{"rolling":…,"weekly":…,"monthly":…}} with a
// status, a whole-number percent and an ISO resetsAt in each window. The vendor
// documents those same fields at https://opencode.ai/inference/go/v1/usage
// (https://opencode.ai/docs/console/go/); the two answers have not been compared.
const GoUsageEndpoint = "https://opencode.ai/zen/go/v1/usage"

// CeilingGoUsage names the hold a spent OpenCode Go window puts on a run; the
// binding carries the window's name and its reset time after it.
const CeilingGoUsage = "go-usage"

// GoUsageHeldPercent is the share of a window at which admission holds a run;
// the rest is left for runs already started to finish.
const GoUsageHeldPercent = 98

// GoUsageRateLimited is the window status the route reports once the vendor has
// stopped serving it.
const GoUsageRateLimited = "rate-limited"

const (
	goUsageOKStatus = "ok"
	// goUsageSession attributes the read to this dispatcher, as the route
	// requires a session header.
	goUsageSession = "forge-wingman-dispatcher"
	// DefaultGoUsageTimeout bounds one read, below the dispatcher's own
	// request timeout so a hung route cannot outlast the poll.
	DefaultGoUsageTimeout = 5 * time.Second
	goUsageMaxBody        = 1 << 20
)

// GoUsageReader reads the OpenCode Go plan's live window usage.
type GoUsageReader interface {
	Read(ctx context.Context) (GoUsage, error)
}

// GoUsage is the plan's windows as the usage route reports them.
type GoUsage struct {
	Windows []GoUsageWindow
}

// GoUsageWindow is one of the plan's windows: the vendor's own status, the
// share of it used, and when it next resets.
type GoUsageWindow struct {
	Name     string
	Status   string
	Percent  float64
	ResetsAt time.Time
}

// SpentWindow is the window withholding a run at at, and false when every
// window has room: the window that frees last, since that is when the run can
// start. A window whose reset has passed holds nothing, so a run is admitted on
// the first poll after its window resets with no owner action. A status other
// than rate-limited holds nothing by itself; the percent still decides.
func (u GoUsage) SpentWindow(at time.Time) (GoUsageWindow, bool) {
	var held *GoUsageWindow
	for i := range u.Windows {
		w := &u.Windows[i]
		if !w.ResetsAt.After(at) {
			continue
		}
		if w.Status != GoUsageRateLimited && w.Percent < GoUsageHeldPercent {
			continue
		}
		if held == nil || w.ResetsAt.After(held.ResetsAt) {
			held = w
		}
	}
	if held == nil {
		return GoUsageWindow{}, false
	}
	return *held, true
}

// Binding is the words a run held on w waits on, naming the window and when it
// resets, e.g. "go-usage week resets 2026-11-10T00:00:00Z".
func (w GoUsageWindow) Binding() string {
	return CeilingGoUsage + " " + w.Name + " resets " + w.resets()
}

// ceilingOf is the one name of the ceiling binding holds a run on: a live hold's
// is its window as the plan's configuration names it, the name a hold on the
// look-back carries, so a reading that comes and goes, or a reset that moves,
// does not read as another hold. Any other binding is its own name.
func ceilingOf(binding string) string {
	live, ok := strings.CutPrefix(binding, CeilingGoUsage+" ")
	if !ok {
		return binding
	}
	window, _, _ := strings.Cut(live, " resets ")
	return GoUsagePlan + "-" + window
}

func (w GoUsageWindow) resets() string {
	return w.ResetsAt.UTC().Format(time.RFC3339)
}

// unknownStatuses lists each window whose status is neither ok nor
// rate-limited as "<window>=<status>", empty when every status is known.
func (u GoUsage) unknownStatuses() []string {
	var out []string
	for _, w := range u.Windows {
		if w.Status != goUsageOKStatus && w.Status != GoUsageRateLimited {
			out = append(out, w.Name+"="+w.Status)
		}
	}
	return out
}

// used is the share of limit the vendor reports spent in w. The percent is a whole
// number, so it is off by at most a point; past 100 nothing fits, whatever it is.
func (w GoUsageWindow) used(limit money.Micros) money.Micros {
	return limit.ScaleUp(money.Micros(math.Ceil(min(w.Percent, 101))), 100)
}

// heldWords is how a held run's ticket is told it waits for w to reset.
func (w GoUsageWindow) heldWords() string {
	return "Build held: waiting for the plan's " + w.Name + " usage window to reset at " +
		w.resetWords() + "."
}

func (w GoUsageWindow) resetWords() string {
	return w.ResetsAt.UTC().Format("2006-01-02 15:04") + " UTC"
}

// WithGoUsage is cfg judging each of the plan's windows by usage rather than by
// the cost of the runs that settled inside a look-back of the same length: the
// vendor's window starts and resets on its own dates and counts use this
// dispatcher never sees. A window usage does not carry, or whose reset has passed
// by at, keeps the look-back.
func (cfg BudgetConfig) WithGoUsage(usage GoUsage, at time.Time) BudgetConfig {
	live := map[string]GoUsageWindow{}
	for _, w := range usage.Windows {
		if w.ResetsAt.After(at) {
			live[ceilingOf(w.Binding())] = w
		}
	}
	cfg.Live = live
	return cfg
}

// newGoUsageReading is a poll's live OpenCode Go usage: the first candidate on
// that plan reads it and every later one reuses the answer, so the route is
// read at most once a poll. A read that fails, times out or comes back in an
// unknown shape is logged once as goUsageNotRead and carries no window, leaving
// the plan's fixed limits to decide. Either line says which the poll used.
func newGoUsageReading(ctx context.Context, d Deps) func() GoUsage {
	var (
		read  bool
		usage GoUsage
	)
	return func() GoUsage {
		if read {
			return usage
		}
		read = true
		if d.GoUsage == nil {
			d.Logger.Warn("goUsageNotRead", "judged_by", "estimate", "err", "no usage reader configured")
			return usage
		}
		got, err := d.GoUsage.Read(ctx)
		if err != nil {
			d.Logger.Warn("goUsageNotRead", "judged_by", "estimate", "err", err.Error())
			return usage
		}
		usage = got
		live, passed := usage.shares(d.Now())
		d.Logger.Info("goUsageRead", "judged_by", "live", "windows", strings.Join(live, ","), "reset_passed", strings.Join(passed, ","))
		if unknown := usage.unknownStatuses(); len(unknown) > 0 {
			d.Logger.Warn("goUsageStatusUnknown", "statuses", strings.Join(unknown, ","))
		}
		return usage
	}
}

// shares lists each window as "<window>=<percent>", and apart from them the names
// of those whose reset has passed by at, which the look-back judges instead.
func (u GoUsage) shares(at time.Time) (live, passed []string) {
	for _, w := range u.Windows {
		if w.ResetsAt.After(at) {
			live = append(live, fmt.Sprintf("%s=%v", w.Name, w.Percent))
		} else {
			passed = append(passed, w.Name)
		}
	}
	return live, passed
}

// heldOn is the window binding names, false for a run no live window held.
func (u GoUsage) heldOn(binding string) (GoUsageWindow, bool) {
	i := slices.IndexFunc(u.Windows, func(w GoUsageWindow) bool { return w.Binding() == binding })
	if i < 0 {
		return GoUsageWindow{}, false
	}
	return u.Windows[i], true
}

// GoUsageClient reads the plan's usage with the key Token yields: the same key
// the run's model calls bill against, so the windows it reports are the run's
// own.
type GoUsageClient struct {
	Token func(context.Context) (string, error)
	// URL is the usage route; empty reads GoUsageEndpoint.
	URL string
	// Timeout bounds one read; zero takes DefaultGoUsageTimeout.
	Timeout time.Duration
	// Client is the HTTP client; nil takes http.DefaultClient.
	Client *http.Client
}

// Read returns the plan's windows, or why they could not be read: a failed
// request, a non-200 answer, a timeout, or a shape this route has not carried.
func (c GoUsageClient) Read(ctx context.Context) (GoUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(c.Timeout, DefaultGoUsageTimeout))
	defer cancel()
	key, err := c.Token(ctx)
	if err != nil {
		return GoUsage{}, err
	}
	if key == "" {
		return GoUsage{}, errors.New("the OpenCode Go key is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cmp.Or(c.URL, GoUsageEndpoint), nil)
	if err != nil {
		return GoUsage{}, fmt.Errorf("building the OpenCode Go usage request: %w", err)
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("authorization", "Bearer "+key)
	req.Header.Set("x-opencode-session", goUsageSession)
	res, err := cmp.Or(c.Client, http.DefaultClient).Do(req)
	if err != nil {
		return GoUsage{}, fmt.Errorf("reading OpenCode Go usage: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return GoUsage{}, fmt.Errorf("OpenCode Go usage answered %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, goUsageMaxBody))
	if err != nil {
		return GoUsage{}, fmt.Errorf("reading OpenCode Go usage body: %w", err)
	}
	return parseGoUsage(body)
}

// goUsageDoc is the route's payload. Windows this route adds are ignored, and
// one of the known three that is missing or malformed makes the whole read
// unusable rather than silently dropping a window a run could be spending.
type goUsageDoc struct {
	Usage *goUsageWindows `json:"usage"`
}

type goUsageWindows struct {
	Rolling *goUsageWindowDoc `json:"rolling"`
	Weekly  *goUsageWindowDoc `json:"weekly"`
	Monthly *goUsageWindowDoc `json:"monthly"`
}

type goUsageWindowDoc struct {
	Status   *string  `json:"status"`
	Percent  *float64 `json:"percent"`
	ResetsAt *string  `json:"resetsAt"`
}

// parseGoUsage decodes the route's payload into the plan's windows.
func parseGoUsage(body []byte) (GoUsage, error) {
	var doc goUsageDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return GoUsage{}, fmt.Errorf("OpenCode Go usage is not JSON: %w", err)
	}
	if doc.Usage == nil {
		return GoUsage{}, errors.New("OpenCode Go usage carries no usage object")
	}
	known := []struct {
		name string
		doc  *goUsageWindowDoc
	}{
		{"5h", doc.Usage.Rolling},
		{"week", doc.Usage.Weekly},
		{"month", doc.Usage.Monthly},
	}
	usage := GoUsage{Windows: make([]GoUsageWindow, 0, len(known))}
	for _, w := range known {
		window, err := parseGoUsageWindow(w.name, w.doc)
		if err != nil {
			return GoUsage{}, err
		}
		usage.Windows = append(usage.Windows, window)
	}
	return usage, nil
}

// parseGoUsageWindow decodes one window, rejecting a shape carrying a value
// admission could not act on. Any status string and a percent above 100
// (overage) are accepted, since the percent alone can still hold a run.
func parseGoUsageWindow(name string, doc *goUsageWindowDoc) (GoUsageWindow, error) {
	if doc == nil || doc.Status == nil || doc.Percent == nil || doc.ResetsAt == nil {
		return GoUsageWindow{}, fmt.Errorf("OpenCode Go usage has no complete %s window", name)
	}
	if *doc.Percent < 0 {
		return GoUsageWindow{}, fmt.Errorf("OpenCode Go usage reports the %s window at %v percent", name, *doc.Percent)
	}
	resetsAt, err := time.Parse(time.RFC3339, *doc.ResetsAt)
	if err != nil {
		return GoUsageWindow{}, fmt.Errorf("OpenCode Go usage reports the %s window resetting at %q", name, *doc.ResetsAt)
	}
	return GoUsageWindow{Name: name, Status: *doc.Status, Percent: *doc.Percent, ResetsAt: resetsAt}, nil
}
