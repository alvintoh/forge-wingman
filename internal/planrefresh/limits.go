package planrefresh

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/providers"
)

// limitsPages are the pages that publish a monthly limit per model, by plan. A
// plan that publishes none has no entry.
var limitsPages = map[string]string{"opencode-go": "https://opencode.ai/console/go"}

const (
	// limitsPlanLabel is the plan whose limits are read off a limits page, which
	// states the higher "Go Plus" plan's beside them.
	limitsPlanLabel = "Go"
	// unlimited is what a limits page states for a model with no dollar limit.
	unlimited = "∞"
)

// dollarAmount is a whole or cents dollar amount, such as $15, $1,000 or $7.50.
var dollarAmount = regexp.MustCompile(`^\$([0-9]{1,3}(?:,[0-9]{3}){0,2}|[0-9]{1,9})(?:\.([0-9]{2}))?$`)

// limitsPage is the address of provider's limits page, empty when it has none.
func (v Vendor) limitsPage(provider string) string {
	if v.LimitsPage != nil {
		return v.LimitsPage(provider)
	}
	return limitsPages[provider]
}

// ModelLimits reads the monthly limit the page at url states for each model,
// sorted by the vendor's own model id. A model the page states no limit for, or an
// unlimited one, is left out. A page that states no limit at all, one that is not a
// positive dollar amount, or two for one model, is refused whole.
func (v Vendor) ModelLimits(ctx context.Context, url string) ([]providers.ModelLimit, error) {
	page, err := readBody(ctx, v.HTTP, url, maxPageBytes, "")
	if err != nil {
		return nil, err
	}
	return parseLimits(string(page))
}

// parseLimits reads a limits page: one element per model, its id in data-model,
// whose usage cell carries the screen-reader text "Go: $15; Go Plus: $60".
func parseLimits(page string) ([]providers.ModelLimit, error) {
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		return nil, fmt.Errorf("parsing the limits page: %w", err)
	}
	// An unlimited model is held at zero, so a second row giving it a limit conflicts.
	byModel := map[string]money.Micros{}
	for n := range doc.Descendants() {
		id := attribute(n, "data-model")
		if id == "" {
			continue
		}
		if !isModelID(id) {
			return nil, fmt.Errorf("the limits page lists %q, which is not a model id", providers.CapText(id, maxFieldBytes))
		}
		text, stated := statedLimit(n)
		if !stated {
			continue
		}
		var limit money.Micros
		if text != unlimited {
			var ok bool
			if limit, ok = parseDollars(text); !ok {
				return nil, fmt.Errorf("the limits page states %q for %s, which is not a positive dollar amount", providers.CapText(text, maxFieldBytes), id)
			}
		}
		if before, seen := byModel[id]; seen && before != limit {
			return nil, fmt.Errorf("the limits page states two different limits for %s", id)
		}
		byModel[id] = limit
	}
	limits := make([]providers.ModelLimit, 0, len(byModel))
	for id, limit := range byModel {
		if limit > 0 {
			limits = append(limits, providers.ModelLimit{Model: id, Monthly: limit})
		}
	}
	if len(limits) == 0 {
		return nil, errors.New("the limits page states no model's monthly limit")
	}
	slices.SortFunc(limits, func(a, b providers.ModelLimit) int { return strings.Compare(a.Model, b.Model) })
	return limits, nil
}

// statedLimit is what a model's row states as the plan's monthly limit, false when
// its usage cell is missing or blank. A cell with text that gives the plan no value
// states "", which is no limit a caller can read. The row's requests cell carries
// text of the same shape.
func statedLimit(row *html.Node) (string, bool) {
	usage := find(row, func(n *html.Node) bool { return attribute(n, "data-allowance-type") == "usage" })
	if usage == nil || nodeText(usage) == "" {
		return "", false
	}
	text := find(usage, func(n *html.Node) bool { return hasClass(n, "sr-only") })
	if text == nil {
		return "", true
	}
	for part := range strings.SplitSeq(nodeText(text), ";") {
		if label, value, ok := strings.Cut(part, ":"); ok && strings.TrimSpace(label) == limitsPlanLabel {
			return strings.TrimSpace(value), true
		}
	}
	return "", true
}

// nodeText is the words under n, without the space around them.
func nodeText(n *html.Node) string {
	var b strings.Builder
	words(&b, n)
	return strings.TrimSpace(b.String())
}

// parseDollars is a dollar amount in micros, false when s is not a positive one.
func parseDollars(s string) (money.Micros, bool) {
	m := dollarAmount.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	cents := m[2]
	if cents == "" {
		cents = "00"
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(m[1], ",", "")+cents, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return money.Micros(n) * (money.Dollar / 100), true
}

// modelLimits reads provider's monthly limits. A page that could not be read or
// was refused keeps the limits and the date of the last good read, and a plan
// that publishes none records nothing. The models with a limit are judged as the
// model list is, so a partial page never deletes the limits it lacks.
func (r Refresher) modelLimits(ctx context.Context, provider string, last providers.ModelLimitsFacts, on string) providers.ModelLimitsFacts {
	page := r.Vendor.limitsPage(provider)
	if page == "" {
		return providers.ModelLimitsFacts{}
	}
	limits, err := r.Vendor.ModelLimits(ctx, page)
	pending, accepted := last.Refused, ""
	if err == nil {
		var check *listRefusal
		check, pending, accepted = judgeLimits(limits, last, on)
		if check != nil {
			err = fmt.Errorf("refusing the limits page: %w", check)
		}
	}
	if err != nil {
		limits = last.Limits
	}
	facts := providers.ModelLimitsFacts{
		Source:  classify(on, err, limitChanges(last.Limits, limits), last.Source),
		Limits:  limits,
		Refused: pending,
	}
	if accepted != "" {
		facts.Source.Note = accepted
	}
	return facts
}

// judgeLimits is judgeList over the models that have a limit. No rate-carded model
// is required, since a priced one can be unlimited.
func judgeLimits(limits []providers.ModelLimit, last providers.ModelLimitsFacts, on string) (*listRefusal, providers.RefusedList, string) {
	ids := make([]string, len(limits))
	for i, l := range limits {
		ids[i] = l.Model
	}
	known := providers.ModelsFacts{Refused: last.Refused}
	for _, l := range last.Limits {
		known.Models = append(known.Models, providers.ModelFacts{Model: l.Model})
	}
	return judgeList(ids, nil, known, on)
}

// limitChanges names each limit a read added, moved or dropped.
func limitChanges(before, now []providers.ModelLimit) []string {
	older, newer := limitTexts(before), limitTexts(now)
	var changes []string
	for _, l := range now {
		if older[l.Model] != newer[l.Model] {
			changes = append(changes, moved(l.Model, "monthly limit", older[l.Model], newer[l.Model]))
		}
	}
	for _, l := range before {
		if _, listed := newer[l.Model]; !listed {
			changes = append(changes, moved(l.Model, "monthly limit", older[l.Model], ""))
		}
	}
	return changes
}

// limitTexts is each model's limit as a change states it.
func limitTexts(limits []providers.ModelLimit) map[string]string {
	texts := make(map[string]string, len(limits))
	for _, l := range limits {
		texts[l.Model] = "$" + number(l.Monthly.USD())
	}
	return texts
}

// UnpricedLimits are the ids provider's stored limits name that its rate card does
// not price. A model discovery adds later in the same run is one until the next read.
func UnpricedLimits(provider string, facts providers.Facts) []string {
	priced := providers.RateCardModels(provider)
	var ids []string
	for _, l := range facts.ModelLimits.Limits {
		if !slices.Contains(priced, l.Model) {
			ids = append(ids, l.Model)
		}
	}
	return ids
}
