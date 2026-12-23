package planrefresh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/providers"
)

// noLimitsPage is a LimitsPage for a plan that publishes no per-model limit, which
// keeps a refresh under test off the built-in page.
func noLimitsPage(string) string { return "" }

// limitRow is one model's row of a limits page, its usage cell stating text.
func limitRow(id, text string) string {
	return fmt.Sprintf(`<tr data-model=%q><td data-allowance-type="requests"><span class="sr-only">Go: 98; Go Plus: 392</span></td>`+
		`<td data-allowance-type="usage"><span class="sr-only">%s</span></td></tr>`, id, text)
}

// limitsTable is a limits page of rows.
func limitsTable(rows ...string) string {
	return "<html><body><table>" + strings.Join(rows, "") + "</table></body></html>"
}

// refreshLimits is one refresh of a plan whose limits page answers status and body.
func refreshLimits(t *testing.T, status int, body string, last providers.Facts) providers.Facts {
	t.Helper()
	s, base := newSources(t)
	r := s.refresher(t, base, readOn)
	page := bodyServer(t, status, body)
	r.Vendor.LimitsPage = func(string) string { return page.URL }
	return refresh(t, r, plan(base), last)
}

// lastLimits is the facts of an earlier read that found four limits.
func lastLimits() providers.Facts {
	return providers.Facts{ReadOn: "2026-10-07", ModelLimits: providers.ModelLimitsFacts{
		Source: providers.Source{State: providers.ReadChanged, LastGoodReadOn: "2026-10-07"},
		Limits: []providers.ModelLimit{
			{Model: "claude-haiku-5-5", Monthly: 15 * money.Dollar}, {Model: "deepseek-v4.1-flash", Monthly: 100 * money.Dollar},
			{Model: "glm-5", Monthly: 60 * money.Dollar}, {Model: "kimi-k3", Monthly: 15 * money.Dollar},
		},
	}}
}

func TestRefreshStoresTheGoPlansLimitOfEachModelWithTheDateItWasRead(t *testing.T) {
	page, err := os.ReadFile("testdata/opencode-go-limits.html")
	if err != nil {
		t.Fatal(err)
	}
	got := refreshLimits(t, http.StatusOK, string(page), providers.Facts{}).ModelLimits
	want := []providers.ModelLimit{
		{Model: "claude-haiku-5-5", Monthly: 15_000_000},
		{Model: "deepseek-v4.1-flash", Monthly: 100_000_000},
		{Model: "glm-5.3", Monthly: 200_000_000},
		{Model: "kimi-k3", Monthly: 15_000_000},
	}
	if !slices.Equal(got.Limits, want) {
		t.Errorf("limits = %+v, want %+v: the Go plan's, and none for the unlimited model", got.Limits, want)
	}
	if got.Source.State != providers.ReadChanged || got.Source.LastGoodReadOn != "2026-10-14" {
		t.Errorf("source = %+v, want it read on 2026-10-14", got.Source)
	}
}

func TestRefreshKeepsTheStoredLimitsWhenThePageCannotBeUsed(t *testing.T) {
	good := limitRow("glm-5", "Go: $90; Go Plus: $180")
	crowd := make([]string, maxModels+1)
	for i := range crowd {
		crowd[i] = limitRow(fmt.Sprintf("m-%d", i), "Go: $15; Go Plus: $60")
	}
	for name, tt := range map[string]struct {
		status int
		body   string
		reason string
	}{
		"an error status":            {http.StatusBadGateway, good, "502"},
		"no model":                   {http.StatusOK, limitsTable(), "states no model's monthly limit"},
		"a zero limit":               {http.StatusOK, limitsTable(good, limitRow("kimi-k3", "Go: $0; Go Plus: $60")), `"$0" for kimi-k3`},
		"a limit that is not dollar": {http.StatusOK, limitsTable(good, limitRow("kimi-k3", "Go: soon; Go Plus: $60")), `"soon" for kimi-k3`},
		"an id that is not a model":  {http.StatusOK, limitsTable(good, limitRow("Kimi K3", "Go: $15; Go Plus: $60")), "not a model id"},
		"more models than the cap":   {http.StatusOK, limitsTable(crowd...), "over the cap"},
		"no colon after the plan":    {http.StatusOK, limitsTable(good, limitRow("kimi-k3", "Go $0")), `"" for kimi-k3`},
		"no value for the plan":      {http.StatusOK, limitsTable(good, limitRow("kimi-k3", "Go: ; Go Plus: $60")), `"" for kimi-k3`},
		"only the other plan":        {http.StatusOK, limitsTable(good, limitRow("kimi-k3", "Go Plus: $60")), `"" for kimi-k3`},
		"a limit in no known form": {http.StatusOK, limitsTable(good,
			`<tr data-model="kimi-k3"><td data-allowance-type="usage">$15</td></tr>`), `"" for kimi-k3`},
		"two limits for one model":       {http.StatusOK, limitsTable(good, limitRow("glm-5", "Go: $15; Go Plus: $60")), "two different limits for glm-5"},
		"a limit for an unlimited model": {http.StatusOK, limitsTable(limitRow("glm-5", "Go: ∞; Go Plus: ∞"), good), "two different limits for glm-5"},
		"half the stored models": {http.StatusOK, limitsTable(good, limitRow("kimi-k3", "Go: $15; Go Plus: $60")),
			"drops 2 of the last good list's 4 models"},
	} {
		t.Run(name, func(t *testing.T) {
			last := lastLimits()
			facts := refreshLimits(t, tt.status, tt.body, last)
			got := facts.ModelLimits
			if !slices.Equal(got.Limits, last.ModelLimits.Limits) {
				t.Errorf("limits = %+v, want the stored ones", got.Limits)
			}
			if got.Source.State != providers.ReadCouldNotRead || got.Source.LastGoodReadOn != "2026-10-07" {
				t.Errorf("source = %+v, want could-not-read with the stored date", got.Source)
			}
			unread := PlanUnread(facts, false)
			if len(unread) != 1 || unread[0].Name != "model-limits" || !strings.Contains(unread[0].Reason, tt.reason) {
				t.Errorf("unread = %+v, want the model limits reported because %q", unread, tt.reason)
			}
		})
	}
}

func TestRefreshDropsTheLimitOfAModelThePageNoLongerGivesOne(t *testing.T) {
	kept := limitsTable(limitRow("glm-5", "Go: $100; Go Plus: $200"), limitRow("glm-5", "Go: $100; Go Plus: $200"),
		limitRow("claude-haiku-5-5", "Go: $15; Go Plus: $60"), limitRow("deepseek-v4.1-flash", "Go: $100; Go Plus: $200"))
	for name, page := range map[string]string{
		"not listed":                kept,
		"listed with no usage cell": kept + limitsTable(`<tr data-model="kimi-k3"></tr>`),
		"listed with a blank cell":  kept + limitsTable(limitRow("kimi-k3", " ")),
		"listed as unlimited":       kept + limitsTable(limitRow("kimi-k3", "Go: ∞; Go Plus: ∞")),
	} {
		t.Run(name, func(t *testing.T) {
			got := refreshLimits(t, http.StatusOK, page, lastLimits()).ModelLimits
			want := lastLimits().ModelLimits.Limits[:3]
			want[2].Monthly = 100 * money.Dollar
			if !slices.Equal(got.Limits, want) {
				t.Errorf("limits = %+v, want %+v", got.Limits, want)
			}
			if want := []string{"glm-5 monthly limit $60 -> $100", "kimi-k3 monthly limit $15 -> none"}; !slices.Equal(got.Source.Changes, want) {
				t.Errorf("changes = %q, want %q", got.Source.Changes, want)
			}
		})
	}
}

func TestRefreshAcceptsAShorterLimitsPageOnlyWhenALaterDateRepeatsIt(t *testing.T) {
	half := limitsTable(limitRow("glm-5", "Go: $60; Go Plus: $120"), limitRow("kimi-k3", "Go: $15; Go Plus: $60"))
	page := bodyServer(t, http.StatusOK, half)
	r := Refresher{Vendor: Vendor{HTTP: page.Client(), LimitsPage: func(string) string { return page.URL }}}
	read := func(last providers.ModelLimitsFacts, on string) providers.ModelLimitsFacts {
		return r.modelLimits(context.Background(), "opencode-go", last, on)
	}
	stored := lastLimits().ModelLimits

	first := read(stored, "2026-10-14")
	if !slices.Equal(first.Limits, stored.Limits) || !slices.Equal(first.Refused.Models, []string{"glm-5", "kimi-k3"}) || first.Refused.FirstOn != "2026-10-14" {
		t.Fatalf("first read = %+v, want the stored limits kept and the short list remembered", first)
	}
	if again := read(first, "2026-10-14"); again.Source.State != providers.ReadCouldNotRead || !slices.Equal(again.Limits, stored.Limits) {
		t.Fatalf("same-day retry = %+v, want it refused still", again)
	}

	r.Vendor.LimitsPage = func(string) string { return bodyServer(t, http.StatusBadGateway, "").URL }
	down := read(first, "2026-10-17")
	r.Vendor.LimitsPage = func(string) string { return page.URL }
	later := read(down, "2026-10-21")
	if !slices.Equal(later.Limits, stored.Limits[2:]) || later.Source.LastGoodReadOn != "2026-10-21" || len(later.Refused.Models) != 0 {
		t.Fatalf("later read = %+v, want the shorter list accepted and the refusal cleared", later)
	}
	if !strings.Contains(later.Source.Note, "drops 2 of the last good list's 4 models") {
		t.Errorf("note = %q, want why it was accepted", later.Source.Note)
	}
}

func TestParseDollarsReadsAPositiveDollarAmountExactly(t *testing.T) {
	for in, want := range map[string]money.Micros{
		"$15": 15_000_000, "$1,000": 1_000_000_000, "$7.50": 7_500_000,
		"$0.00": 0, "$1,00": 0, "$-5": 0, "15": 0, "$15/mo": 0,
	} {
		if got, ok := parseDollars(in); got != want || ok != (want > 0) {
			t.Errorf("parseDollars(%q) = %d, %t, want %d", in, got, ok, want)
		}
	}
}

// roundTrip is an http.RoundTripper in a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRefreshReadsTheBuiltInLimitsPageOfThePlanThatHasOne(t *testing.T) {
	for provider, want := range map[string][]string{
		"opencode-go": {"https://opencode.ai/console/go"},
		"gemini":      nil,
	} {
		var asked []string
		client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			asked = append(asked, r.URL.String())
			return nil, errors.New("offline")
		})}
		got := Refresher{Vendor: Vendor{HTTP: client}}.modelLimits(context.Background(), provider, providers.ModelLimitsFacts{}, "2026-10-14")
		if !slices.Equal(asked, want) {
			t.Errorf("%s: asked for %q, want %q", provider, asked, want)
		}
		if unread := got.Source.State == providers.ReadCouldNotRead; unread != (want != nil) {
			t.Errorf("%s: source = %+v, want unread only for a plan with a page", provider, got.Source)
		}
	}
}
