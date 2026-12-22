package planrefresh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

const (
	// maxDiscoveredOutputUSD is the most a model may charge per million output
	// tokens and still be added to the catalogue.
	maxDiscoveredOutputUSD = 5.0
	// discoveredOutputModality is the only output a discovered model may have.
	discoveredOutputModality = "text"
	// discoveredType is the only model type a discovered model may have.
	discoveredType = "chat"
)

// discoveredFamilies are the vendor's family prefixes a model must start with.
var discoveredFamilies = []string{"deepseek", "claude", "glm", "muse"}

// RateStore is what discovery reads and writes of the model catalogue.
type RateStore interface {
	ReadRates(ctx context.Context) ([]providers.RateDoc, error)
	// AddRate creates the document and marks its model new, false when it exists.
	AddRate(ctx context.Context, doc providers.RateDoc) (bool, error)
	// ChangeRate stores the document and marks its model price_changed.
	ChangeRate(ctx context.Context, doc providers.RateDoc) error
}

// Discoverer adds the models a vendor lists to the catalogue and follows their
// listed prices.
type Discoverer struct {
	Vendor Vendor
	Rates  RateStore
	Logger *slog.Logger
}

// listedModel is the part of a vendor's model entry discovery reads.
type listedModel struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Family     string `json:"family"`
	Modalities struct {
		Output []string `json:"output"`
	} `json:"modalities"`
	Cost struct {
		Text struct {
			Input  listedSide `json:"input"`
			Output listedSide `json:"output"`
		} `json:"text"`
		Multipliers []json.RawMessage `json:"multipliers"`
	} `json:"cost"`
}

// listedMultiplier is the one time-of-use surcharge shape that maps to a stored
// peak: a factor over weekday UTC hour windows. Anything else fails to decode.
type listedMultiplier struct {
	When struct {
		UTCDays struct {
			In []string `json:"in"`
		} `json:"utc_days"`
		Any []struct {
			All []struct {
				UTCHours struct {
					GTE string `json:"gte"`
					LT  string `json:"lt"`
				} `json:"utc_hours"`
			} `json:"all"`
		} `json:"any"`
	} `json:"when"`
	Factor float64 `json:"factor"`
}

// listedNumber is a price a listing states as a number; a value of any other
// shape, such as a cache write priced per duration, reads as not stated, so one
// model's odd entry never spoils the rest of the listing.
type listedNumber struct {
	value float64
	ok    bool
}

func (n *listedNumber) UnmarshalJSON(b []byte) error {
	n.ok = json.Unmarshal(b, &n.value) == nil
	return nil
}

// or is the number, or fallback when the listing does not state one.
func (n listedNumber) or(fallback float64) float64 {
	if n.ok {
		return n.value
	}
	return fallback
}

// listedSide is one side's price, its cache prices and its long-context overrides.
type listedSide struct {
	Price listedNumber `json:"price"`
	Cache struct {
		Read  listedNumber `json:"read"`
		Write listedNumber `json:"write"`
	} `json:"cache"`
	Overrides []listedOverride `json:"overrides"`
}

// listedOverride is a price that applies when the context is over a threshold.
type listedOverride struct {
	When struct {
		Context struct {
			GT *int64 `json:"gt"`
		} `json:"context"`
	} `json:"when"`
	Price listedNumber `json:"price"`
	Cache struct {
		Read  listedNumber `json:"read"`
		Write listedNumber `json:"write"`
	} `json:"cache"`
}

// Listing reads provider's models endpoint with each model's type, family and cost.
func (v Vendor) Listing(ctx context.Context, provider string) ([]listedModel, error) {
	body, err := v.modelsBody(ctx, provider)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Data []listedModel `json:"data"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return nil, fmt.Errorf("decoding the model listing: %w", err)
	}
	if len(reply.Data) == 0 {
		return nil, errors.New("the model listing is empty")
	}
	if len(reply.Data) > maxModels {
		return nil, fmt.Errorf("the model listing holds %d models, over the cap of %d", len(reply.Data), maxModels)
	}
	return reply.Data, nil
}

// Discover adds each listed model that passes the family, type, modality and
// price filters and is not in the catalogue yet, and stores the listed rates of
// a catalogued model whose price moved. A listing that cannot be read adds and
// marks nothing and is not an error; the error is a catalogue that cannot be
// read or written.
func (d Discoverer) Discover(ctx context.Context, provider string) error {
	listing, err := d.Vendor.Listing(ctx, provider)
	switch {
	case errors.Is(err, ErrNoModelList):
		return nil
	case err != nil:
		d.Logger.Warn("modelDiscoveryUnread", "provider", provider, "err", providers.CapText(err.Error(), maxNoteBytes))
		return nil
	}
	docs, err := d.Rates.ReadRates(ctx)
	if err != nil {
		return fmt.Errorf("reading the catalogue for %s: %w", provider, err)
	}
	stored := make(map[string]providers.RateDoc, len(docs))
	for _, doc := range docs {
		stored[doc.DocID] = doc
	}
	var failed []error
	for _, m := range listing {
		model := provider + "/" + m.ID
		if !isModelID(m.ID) {
			d.skip(model, "not-a-model-id")
			continue
		}
		var err error
		if doc, have := stored[providers.RateDocID(model)]; have {
			err = d.follow(ctx, model, m, doc)
		} else {
			err = d.add(ctx, model, m)
		}
		if err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// add adds a model that passes the filters, never as free.
func (d Discoverer) add(ctx context.Context, model string, m listedModel) error {
	if !wanted(m) || !affordable(m) {
		return nil
	}
	rates, reason := checkedRates(model, m, providers.Rates{})
	if reason != "" {
		d.skip(model, reason)
		return nil
	}
	created, err := d.Rates.AddRate(ctx, providers.RateDocOf(model, rates))
	if err != nil {
		return err
	}
	if created {
		d.Logger.Info("modelDiscovered", "model", model)
	}
	return nil
}

// follow stores the listed rates of a catalogued model that passes the same
// filters when they differ from the stored ones. A field the listing does not
// state keeps its stored value.
func (d Discoverer) follow(ctx context.Context, model string, m listedModel, doc providers.RateDoc) error {
	have, err := doc.Rates()
	if err != nil || free(have) || !wanted(m) { // a stored free model is free-tier by design
		return nil
	}
	rates, reason := checkedRates(model, m, have)
	if reason != "" {
		d.skip(model, reason)
		return nil
	}
	if reflect.DeepEqual(have, rates) {
		return nil
	}
	if err := d.Rates.ChangeRate(ctx, providers.RateDocOf(model, rates)); err != nil {
		return err
	}
	d.Logger.Info("modelPriceChanged", "model", model)
	return nil
}

// checkedRates is a listed model's rate card, or the reason it cannot be stored.
func checkedRates(model string, m listedModel, base providers.Rates) (providers.Rates, string) {
	rates, reason := listedRates(m, base)
	if reason != "" {
		return providers.Rates{}, reason
	}
	if err := providers.CheckDiscoveredRates(model, rates); err != nil {
		return providers.Rates{}, "refused-rates"
	}
	return rates, ""
}

// skip logs a listed model that was not added or followed, and why.
func (d Discoverer) skip(model, reason string) {
	d.Logger.Warn("modelDiscoverySkipped", "reason", reason, "model", model)
}

// wanted reports whether a listed model passes the family, type and modality filters.
func wanted(m listedModel) bool {
	return slices.ContainsFunc(discoveredFamilies, func(f string) bool { return strings.HasPrefix(m.Family, f) }) &&
		m.Type == discoveredType &&
		slices.Equal(m.Modalities.Output, []string{discoveredOutputModality})
}

// affordable reports whether a listed model's output price is within the cap that
// admits a new model. A catalogued model is followed past it, so its price is never stale.
func affordable(m listedModel) bool { return m.Cost.Text.Output.Price.value <= maxDiscoveredOutputUSD }

// listedRates is a listed model's rate card, or the reason it has none: an input
// or output price that is missing (read as zero) or zero, long-context overrides
// that name more than one threshold, or a surcharge that does not map to a
// stored peak. A rate, tier or peak the listing does not state keeps base's.
func listedRates(m listedModel, base providers.Rates) (providers.Rates, string) {
	in, out := m.Cost.Text.Input, m.Cost.Text.Output
	if in.Price.value <= 0 || out.Price.value <= 0 {
		return providers.Rates{}, "no-price"
	}
	r := providers.Rates{
		Input: in.Price.value, Output: out.Price.value,
		CacheRead: in.Cache.Read.or(base.CacheRead), CacheWrite: in.Cache.Write.or(base.CacheWrite),
		Peak: base.Peak, Above: base.Above,
	}
	inTier, outTier := tierOf(in), tierOf(out)
	switch {
	case inTier == nil && outTier == nil:
	case inTier != nil && outTier != nil && *inTier.When.Context.GT != *outTier.When.Context.GT:
		return providers.Rates{}, "tiers-disagree"
	default:
		tier := providers.ContextTier{Input: r.Input, Output: r.Output, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite}
		if base.Above != nil {
			tier = *base.Above
		}
		if inTier != nil {
			tier.ContextTokens = *inTier.When.Context.GT
			tier.Input = inTier.Price.or(tier.Input)
			tier.CacheRead = inTier.Cache.Read.or(tier.CacheRead)
			tier.CacheWrite = inTier.Cache.Write.or(tier.CacheWrite)
		}
		if outTier != nil {
			tier.ContextTokens = *outTier.When.Context.GT
			tier.Output = outTier.Price.or(tier.Output)
		}
		r.Above = &tier
	}
	if len(m.Cost.Multipliers) > 0 {
		peak, ok := peakOf(m.Cost.Multipliers)
		if !ok {
			return providers.Rates{}, "peak-unmapped"
		}
		r.Peak = peak
	}
	return r, ""
}

// peakOf maps a listing's surcharge to a stored peak: exactly one multiplier,
// applying Monday to Friday UTC over hour windows each stated by a gte and an lt
// on the hour. Any other shape, or key, is not mapped.
func peakOf(raw []json.RawMessage) (*providers.Peak, bool) {
	if len(raw) != 1 {
		return nil, false
	}
	var mult listedMultiplier
	dec := json.NewDecoder(bytes.NewReader(raw[0]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&mult); err != nil || mult.Factor < 1 {
		return nil, false
	}
	if !slices.Equal(mult.When.UTCDays.In, []string{"mon", "tue", "wed", "thu", "fri"}) || len(mult.When.Any) == 0 {
		return nil, false
	}
	peak := &providers.Peak{Multiplier: mult.Factor}
	for _, window := range mult.When.Any {
		if len(window.All) != 2 {
			return nil, false
		}
		from, okFrom := hourOf(window.All[0].UTCHours.GTE)
		to, okTo := hourOf(window.All[1].UTCHours.LT)
		if !okFrom || !okTo || window.All[0].UTCHours.LT != "" || window.All[1].UTCHours.GTE != "" {
			return nil, false
		}
		peak.Hours = append(peak.Hours, providers.HourRange{From: from, To: to})
	}
	return peak, true
}

// hourOf is the hour of an "HH:00" time.
func hourOf(t string) (int, bool) {
	hh, ok := strings.CutSuffix(t, ":00")
	if !ok || len(hh) != 2 {
		return 0, false
	}
	h, err := strconv.Atoi(hh)
	return h, err == nil
}

// tierOf is the side's override that sets a context threshold, nil when none does.
func tierOf(s listedSide) *listedOverride {
	for i := range s.Overrides {
		if s.Overrides[i].When.Context.GT != nil {
			return &s.Overrides[i]
		}
	}
	return nil
}

// free reports whether every stored rate is zero.
func free(r providers.Rates) bool {
	return r.Input == 0 && r.Output == 0 && r.CacheRead == 0 && r.CacheWrite == 0
}
