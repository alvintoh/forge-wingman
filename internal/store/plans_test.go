package store

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/money"
	prov "github.com/alvintoh/forge-wingman/internal/providers"
)

// planStore returns a Plans over the emulator, with a cleanup that removes the
// plans for ids and any facts written under them.
func planStore(t *testing.T, ids ...string) (*Plans, *firestore.Client) {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	client, err := firestore.NewClient(context.Background(), "forge-wingman-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		for _, id := range ids {
			ref := client.Collection(plansCollection).Doc(id)
			for _, date := range []string{"2026-09-20", "2026-09-27"} {
				_, _ = ref.Collection(factsCollection).Doc(date).Delete(ctx)
			}
			_, _ = ref.Delete(ctx)
		}
		_ = client.Close()
	})
	return NewPlans(client), client
}

func readPlan(t *testing.T, client *firestore.Client, id string) prov.Plan {
	t.Helper()
	snap, err := client.Collection(plansCollection).Doc(id).Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var plan prov.Plan
	if err := snap.DataTo(&plan); err != nil {
		t.Fatal(err)
	}
	return plan
}

var planDef = prov.Definition{
	Name:           "Go Plan",
	MonthlyPrice:   15_500_000,
	Pages:          []prov.Locator{{URL: "https://vendor.example/pricing", Selector: "#plans"}},
	Harnesses:      []prov.HarnessPair{{Harness: "command-code", Model: "glm-5"}},
	LimitBehaviour: prov.LimitHardStop,
	Billing:        prov.BillingPerToken,
}

var planNote = prov.VerdictNote{Verdict: prov.VerdictRestricted, Wording: "no automated use", Source: "https://vendor.example/terms", ReadOn: "2026-09-30"}

func TestPutDefinitionKeepsTheVerdictAlreadyRecorded(t *testing.T) {
	id := fresh("plan-define")
	p, client := planStore(t, id)
	ctx := context.Background()
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	if err := p.RecordVerdict(ctx, id, planNote); err != nil {
		t.Fatal(err)
	}
	redefined := planDef
	redefined.MonthlyPrice = 18_000_000
	if err := p.PutDefinition(ctx, id, redefined); err != nil {
		t.Fatal(err)
	}
	got := readPlan(t, client, id)
	if got.Definition.MonthlyPrice != 18_000_000 || got.Verdict != prov.VerdictRestricted || got.Wording != "no automated use" ||
		got.Source != "https://vendor.example/terms" || got.ReadOn != "2026-09-30" {
		t.Fatalf("plan = %+v, want the new price with the verdict and its evidence untouched", got)
	}
}

func TestRecordVerdictRefusesAPlanThatIsNotDefined(t *testing.T) {
	id := fresh("plan-undefined")
	p, _ := planStore(t, id)
	if err := p.RecordVerdict(context.Background(), id, planNote); err == nil || !strings.Contains(err.Error(), "is not defined") {
		t.Fatalf("err = %v, want a refusal naming the undefined plan", err)
	}
}

func TestAddReplyAppendsTheReplyAndSetsTheVerdictInOneWrite(t *testing.T) {
	id := fresh("plan-reply")
	p, client := planStore(t, id)
	ctx := context.Background()
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	if err := p.AddReply(ctx, id, prov.Reply{Text: "agent use is fine", At: at}, prov.VerdictAllowed); err != nil {
		t.Fatal(err)
	}
	got := readPlan(t, client, id)
	if got.Verdict != prov.VerdictAllowed || len(got.Replies) != 1 || got.Replies[0].Text != "agent use is fine" || !got.Replies[0].At.Equal(at) {
		t.Fatalf("plan = %+v, want the reply stored beside verdict allowed", got)
	}
}

func TestAddReplyRefusesAPlanThatIsNotDefined(t *testing.T) {
	id := fresh("plan-reply-undefined")
	p, _ := planStore(t, id)
	if err := p.AddReply(context.Background(), id, prov.Reply{Text: "x"}, prov.VerdictAllowed); err == nil || !strings.Contains(err.Error(), "is not defined") {
		t.Fatalf("err = %v, want a refusal naming the undefined plan", err)
	}
}

func TestVerdictIsUnconfirmedUntilOneIsRecorded(t *testing.T) {
	undefined, defined := fresh("plan-none"), fresh("plan-bare")
	p, _ := planStore(t, undefined, defined)
	ctx := context.Background()
	if got, err := p.Verdict(ctx, undefined); err != nil || got != prov.VerdictUnconfirmed {
		t.Fatalf("no plan: verdict %q, err %v, want unconfirmed", got, err)
	}
	if err := p.PutDefinition(ctx, defined, planDef); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Verdict(ctx, defined); err != nil || got != prov.VerdictUnconfirmed {
		t.Fatalf("no verdict yet: verdict %q, err %v, want unconfirmed", got, err)
	}
	if err := p.RecordVerdict(ctx, defined, planNote); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Verdict(ctx, defined); err != nil || got != prov.VerdictRestricted {
		t.Fatalf("recorded: verdict %q, err %v, want restricted", got, err)
	}
}

func TestListReadsEachPlanWithItsLatestFactsDate(t *testing.T) {
	withFacts, without := fresh("plan-facts"), fresh("plan-nofacts")
	p, client := planStore(t, withFacts, without)
	ctx := context.Background()
	for _, id := range []string{withFacts, without} {
		if err := p.PutDefinition(ctx, id, planDef); err != nil {
			t.Fatal(err)
		}
	}
	for _, date := range []string{"2026-09-20", "2026-09-27"} {
		if _, err := client.Collection(plansCollection).Doc(withFacts).Collection(factsCollection).Doc(date).Set(ctx, map[string]any{"changes": []string{}}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := p.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.Provider] = r.FactsDate
	}
	if d, ok := got[withFacts]; !ok || d != "2026-09-27" {
		t.Fatalf("facts date for %s = %q (listed %v), want 2026-09-27", withFacts, d, ok)
	}
	if d, ok := got[without]; !ok || d != "" {
		t.Fatalf("facts date for %s = %q (listed %v), want none", without, d, ok)
	}
}

func TestPlanReadsADefinedPlanAndReportsAnUndefinedOneAbsent(t *testing.T) {
	defined, undefined := fresh("plan-read"), fresh("plan-read-none")
	p, _ := planStore(t, defined, undefined)
	ctx := context.Background()
	if err := p.PutDefinition(ctx, defined, planDef); err != nil {
		t.Fatal(err)
	}
	got, ok, err := p.Plan(ctx, defined)
	if err != nil || !ok || got.Definition.Billing != prov.BillingPerToken || got.OptedIn {
		t.Fatalf("plan %+v, ok %v, err %v, want the defined per-token plan, not opted in", got, ok, err)
	}
	if _, ok, err := p.Plan(ctx, undefined); err != nil || ok {
		t.Fatalf("ok %v, err %v, want an undefined plan reported absent without an error", ok, err)
	}
}

func TestSetOptInSurvivesRedefiningThePlanAndRefusesAnUndefinedOne(t *testing.T) {
	id, undefined := fresh("plan-optin"), fresh("plan-optin-none")
	p, client := planStore(t, id, undefined)
	ctx := context.Background()
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	if err := p.SetOptIn(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	if got := readPlan(t, client, id); !got.OptedIn || got.Definition.Billing != prov.BillingPerToken {
		t.Fatalf("plan = %+v, want the opt-in kept through a re-definition", got)
	}
	if err := p.SetOptIn(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if got := readPlan(t, client, id); got.OptedIn {
		t.Fatalf("plan = %+v, want the opt-in withdrawn", got)
	}
	if err := p.SetOptIn(ctx, undefined, true); err == nil || !strings.Contains(err.Error(), "is not defined") {
		t.Fatalf("err = %v, want a refusal naming the undefined plan", err)
	}
}

func TestSetHarnessOptInRecordsOneHarnessAndRefusesAnUndefinedPlan(t *testing.T) {
	id, undefined := fresh("plan-harness-optin"), fresh("plan-harness-optin-none")
	p, client := planStore(t, id, undefined)
	ctx := context.Background()
	def := planDef
	def.Harnesses = []prov.HarnessPair{{Harness: "vendor-cli", Model: "m"}, {Harness: "other-cli", Model: "m"}}
	if err := p.PutDefinition(ctx, id, def); err != nil {
		t.Fatal(err)
	}
	if err := p.SetHarnessOptIn(ctx, id, "typo-cli", true); err == nil || !strings.Contains(err.Error(), "offers no harness") {
		t.Fatalf("err = %v, want a refusal naming the harness the plan does not offer", err)
	}
	if err := p.SetHarnessOptIn(ctx, id, "vendor-cli", true); err != nil {
		t.Fatal(err)
	}
	if err := p.SetHarnessOptIn(ctx, id, "other-cli", true); err != nil {
		t.Fatal(err)
	}
	if err := p.PutDefinition(ctx, id, def); err != nil {
		t.Fatal(err)
	}
	got := readPlan(t, client, id)
	if !slices.Contains(got.HarnessOptIn, "vendor-cli") || !slices.Contains(got.HarnessOptIn, "other-cli") {
		t.Fatalf("harness opt-in = %v, want both harnesses kept through a re-definition", got.HarnessOptIn)
	}
	if err := p.SetHarnessOptIn(ctx, id, "vendor-cli", false); err != nil {
		t.Fatal(err)
	}
	if got := readPlan(t, client, id); slices.Contains(got.HarnessOptIn, "vendor-cli") || !slices.Contains(got.HarnessOptIn, "other-cli") {
		t.Fatalf("harness opt-in = %v, want the withdrawn harness alone gone", got.HarnessOptIn)
	}
	if err := p.SetHarnessOptIn(ctx, undefined, "vendor-cli", true); err == nil || !strings.Contains(err.Error(), "is not defined") {
		t.Fatalf("err = %v, want a refusal naming the undefined plan", err)
	}
}

func TestPutDefinitionWithdrawsTheOptInWhenBillingChanges(t *testing.T) {
	id := fresh("plan-billing")
	p, client := planStore(t, id)
	ctx := context.Background()
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	if err := p.SetOptIn(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPrivateOptIn(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	free := planDef
	free.Billing = prov.BillingFree
	if err := p.PutDefinition(ctx, id, free); err != nil {
		t.Fatal(err)
	}
	if got := readPlan(t, client, id); got.OptedIn || got.PrivateOptIn || got.Definition.Billing != prov.BillingFree {
		t.Fatalf("plan = %+v, want the new billing with both opt-ins withdrawn", got)
	}
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	if got := readPlan(t, client, id); got.OptedIn || got.Definition.Billing != prov.BillingPerToken {
		t.Fatalf("plan = %+v, want per-token again without the earlier opt-in", got)
	}
}

func TestSetPrivateOptInLeavesTheSpendOptInAlone(t *testing.T) {
	id, undefined := fresh("plan-private"), fresh("plan-private-none")
	p, client := planStore(t, id, undefined)
	ctx := context.Background()
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPrivateOptIn(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if got := readPlan(t, client, id); !got.PrivateOptIn || got.OptedIn {
		t.Fatalf("plan = %+v, want only the private opt-in recorded", got)
	}
	if err := p.SetPrivateOptIn(ctx, undefined, true); err == nil || !strings.Contains(err.Error(), "is not defined") {
		t.Fatalf("err = %v, want a refusal naming the undefined plan", err)
	}
}

// TestFactsRoundTripTheRankingWithItsCountsAndLastGoodDate asserts a ranking's
// sizes, lists, counts and could-not-read source come back as written, with an
// empty list read back empty.
func TestFactsRoundTripTheRankingWithItsCountsAndLastGoodDate(t *testing.T) {
	id := fresh("plan-ranking")
	p, _ := planStore(t, id)
	ctx := context.Background()
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	ranking := prov.RankingFacts{
		Source: prov.Source{State: prov.ReadCouldNotRead, LastGoodReadOn: "2026-09-20", Note: "settled runs unreadable"},
		Sizes: []prov.SizeRanking{{
			Size:     "S",
			Ranked:   []prov.RankedModel{{Model: "alpha/fast", Settled: 6, Passed: 5}, {Model: "alpha/slow", Settled: 5, Passed: 5}},
			BelowBar: []prov.RankedModel{{Model: "alpha/new"}},
		}, {Size: "M"}},
	}
	facts := prov.Facts{ReadOn: "2026-09-27", Ranking: ranking}
	if err := p.PutFacts(ctx, id, facts.ReadOn, facts); err != nil {
		t.Fatal(err)
	}
	got, _, ok, err := p.LatestFacts(ctx, id)
	if err != nil || !ok {
		t.Fatalf("ok = %t, err = %v, want the facts recorded", ok, err)
	}
	if got.Ranking.Source.State != ranking.Source.State || got.Ranking.Source.LastGoodReadOn != "2026-09-20" ||
		!slices.Equal(got.Ranking.Sizes[0].Ranked, ranking.Sizes[0].Ranked) ||
		!slices.Equal(got.Ranking.Sizes[0].BelowBar, ranking.Sizes[0].BelowBar) ||
		got.Ranking.Sizes[1].Size != "M" || len(got.Ranking.Sizes[1].Ranked) != 0 {
		t.Fatalf("ranking = %+v, want %+v", got.Ranking, ranking)
	}
}

// TestFactsRoundTripTheModelLimitsAndReadWithoutThem asserts the limits and their
// source come back as written, and a document written before limits existed reads
// with none.
func TestFactsRoundTripTheModelLimitsAndReadWithoutThem(t *testing.T) {
	id := fresh("plan-limits")
	p, client := planStore(t, id)
	ctx := context.Background()
	if _, err := client.Collection(plansCollection).Doc(id).Collection(factsCollection).Doc("2026-09-20").Set(ctx, map[string]any{"read_on": "2026-09-20"}); err != nil {
		t.Fatal(err)
	}
	old, _, ok, err := p.LatestFacts(ctx, id)
	if err != nil || !ok || old.ReadOn != "2026-09-20" || len(old.ModelLimits.Limits) != 0 || old.ModelLimits.Source.LastGoodReadOn != "" {
		t.Fatalf("facts = %+v, ok %t, err %v, want the old document read with no limits", old, ok, err)
	}
	want := prov.ModelLimitsFacts{
		Source:  prov.Source{State: prov.ReadChanged, LastGoodReadOn: "2026-09-27", Changes: []string{"deepseek-v4.1-flash monthly limit $60 -> $100"}},
		Limits:  []prov.ModelLimit{{Model: "deepseek-v4.1-flash", Monthly: 100 * money.Dollar}},
		Refused: prov.RefusedList{Models: []string{"glm-5.3"}, FirstOn: "2026-09-27"},
	}
	if err := p.PutFacts(ctx, id, "2026-09-27", prov.Facts{ReadOn: "2026-09-27", ModelLimits: want}); err != nil {
		t.Fatal(err)
	}
	got, _, _, err := p.LatestFacts(ctx, id)
	if err != nil || !reflect.DeepEqual(got.ModelLimits, want) {
		t.Fatalf("limits = %+v, err %v, want %+v", got.ModelLimits, err, want)
	}
}

// TestModelLimitsAndPriceChangesLeaveEachOtherAlone asserts a price change keeps
// the stored limit, and a changed limit marks no model price_changed.
func TestModelLimitsAndPriceChangesLeaveEachOtherAlone(t *testing.T) {
	id := fresh("plan-limits-price")
	p, client := planStore(t, id)
	rates, _ := modelRatesOver(t)
	markers := NewModelMarkers(client)
	clearMarks := func() { _, _ = modelMarkersDoc(client).Delete(context.Background()) }
	clearMarks()
	t.Cleanup(clearMarks)
	ctx := context.Background()
	put := func(date string, limit money.Micros) {
		t.Helper()
		facts := prov.Facts{ReadOn: date, ModelLimits: prov.ModelLimitsFacts{Limits: []prov.ModelLimit{{Model: "glm-5.3", Monthly: limit}}}}
		if err := p.PutFacts(ctx, id, date, facts); err != nil {
			t.Fatal(err)
		}
	}
	put("2026-09-20", 60*money.Dollar)
	put("2026-09-27", 200*money.Dollar)
	if marks, err := markers.Read(ctx); err != nil || len(marks) != 0 {
		t.Fatalf("marks = %v, err %v, want none for a changed limit", marks, err)
	}
	if err := rates.ChangeRate(ctx, prov.RateDocOf("opencode-go/glm-5.3", prov.Rates{Input: 1, Output: 2})); err != nil {
		t.Fatal(err)
	}
	got, _, _, err := p.LatestFacts(ctx, id)
	if err != nil || len(got.ModelLimits.Limits) != 1 || got.ModelLimits.Limits[0].Monthly != 200*money.Dollar {
		t.Fatalf("limits = %+v, err %v, want the $200 kept through a price change", got.ModelLimits, err)
	}
}

// TestPutFactsWritesOneDatedDocumentAndLeavesThePlanAlone asserts the facts
// subcollection holds one document per read date, that the newest is the one read
// back, and that writing facts never reaches the plan's own record.
func TestPutFactsWritesOneDatedDocumentAndLeavesThePlanAlone(t *testing.T) {
	id := fresh("plan-facts")
	p, client := planStore(t, id)
	ctx := context.Background()
	if err := p.PutDefinition(ctx, id, planDef); err != nil {
		t.Fatal(err)
	}
	if _, date, ok, err := p.LatestFacts(ctx, id); err != nil || ok || date != "" {
		t.Fatalf("read %q (ok %t), err = %v, want no facts recorded yet", date, ok, err)
	}
	first := prov.Facts{ReadOn: "2026-09-20", Price: 15 * money.Dollar, Flags: []prov.Flag{prov.FlagCanSpendPast}}
	second := prov.Facts{ReadOn: "2026-09-27", Price: 18 * money.Dollar, Flags: []prov.Flag{prov.FlagOutsidePriceBand}}
	for _, facts := range []prov.Facts{first, second} {
		if err := p.PutFacts(ctx, id, facts.ReadOn, facts); err != nil {
			t.Fatal(err)
		}
	}
	if dates, err := p.FactsDates(ctx, id); err != nil || !slices.Equal(dates, []string{"2026-09-27", "2026-09-20"}) {
		t.Fatalf("dates = %v, err = %v, want both newest first", dates, err)
	}
	if got, ok, err := p.FactsOn(ctx, id, "2026-09-20"); err != nil || !ok || got.Price != 15*money.Dollar {
		t.Fatalf("read %+v (ok %t), err = %v, want the earlier document", got, ok, err)
	}
	if _, ok, err := p.FactsOn(ctx, id, "2026-09-13"); err != nil || ok {
		t.Fatalf("ok = %t, err = %v, want no document on a date never read", ok, err)
	}
	got, date, ok, err := p.LatestFacts(ctx, id)
	if err != nil || !ok {
		t.Fatalf("ok = %t, err = %v, want the facts recorded", ok, err)
	}
	if date != "2026-09-27" || got.Price != 18*money.Dollar || !slices.Equal(got.Flags, second.Flags) {
		t.Fatalf("read %+v dated %q, want the newest document alone", got, date)
	}
	snaps, err := client.Collection(plansCollection).Doc(id).Collection(factsCollection).OrderBy(firestore.DocumentID, firestore.Asc).Documents(ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(snaps))
	for _, snap := range snaps {
		ids = append(ids, snap.Ref.ID)
	}
	if want := []string{"2026-09-20", "2026-09-27"}; !slices.Equal(ids, want) {
		t.Fatalf("facts documents %v, want %v", ids, want)
	}
	if plan := readPlan(t, client, id); plan.Definition.Name != planDef.Name || plan.Definition.MonthlyPrice != planDef.MonthlyPrice {
		t.Fatalf("plan = %+v, want the definition it was written with", plan.Definition)
	}
}
