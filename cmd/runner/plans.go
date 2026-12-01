package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("plan-define",
		"-provider <name> ...  record a provider plan's price, billing, limit behaviour, pages and harnesses",
		envProject, runWithEnv(planDefine))
	registerCommand("plan-optin",
		"-provider <name>  record the owner's consent to a per-token provider's spend, or with -private to private repos on its free tier, or with -harness to a harness that is not open-source",
		envProject, runWithEnv(planOptIn))
	registerCommand("plan-verdict",
		"-provider <name> ...  record the verdict on a plan's terms with its wording and source",
		envProject, runWithEnv(planVerdict))
	registerCommand("plan-reply",
		"-provider <name> ...  record a vendor reply and the verdict it leads to",
		envProject, runWithEnv(planReply))
	registerCommand("plan-list",
		"print every plan side by side with its harnesses, their licences and its trailing runs' cached share per phase, flagging the ones to look at, then each plan's latest ranking against its ladder: rung 1 against the top ranked model, the other rungs by their place in the ranking (-h gives the rule)",
		envProject, runWithEnv(planList))
}

// listFlag collects a repeatable flag's values.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// planDefine records a provider plan's definition, keeping any verdict already
// recorded against it.
func planDefine(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("plan-define", flag.ContinueOnError)
	provider := fs.String("provider", "", "provider the plan belongs to")
	name := fs.String("name", "", "plan name")
	price := fs.String("price-usd", "", "monthly price in USD")
	limit := fs.String("limit", string(providers.LimitUnknown), "behaviour at the limit: hard-stop, can-spend-past or unknown")
	billing := fs.String("billing", "", "how the plan charges: free, allowance or per-token")
	var pages, harnesses listFlag
	fs.Var(&pages, "page", "vendor page to read: an https URL, then optionally a selector (repeatable)")
	fs.Var(&harnesses, "harness", "harness:model the plan is offered through (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	def, defErr := providers.NewDefinition(*name, *price, pages, harnesses, *limit, *billing)
	plans, closeStore, err := openPlans(ctx, e, *provider, true, defErr)
	if err != nil {
		return err
	}
	defer closeStore()
	if err := plans.PutDefinition(ctx, *provider, def); err != nil {
		return err
	}
	logger.Info("planDefined", "provider", *provider, "monthlyPriceUSD", def.MonthlyPrice.USD(), "limit", string(def.LimitBehaviour), "billing", string(def.Billing))
	return nil
}

// planOptIn records one of the owner's consents on a plan, or withdraws it: to
// spend on a per-token provider, with -private to private repositories' runs on
// its free tier, or with -harness to a harness that is not open-source, which no
// run selects without it. No run job writes any of them, so a ticket or a run
// cannot opt a provider or a harness in.
func planOptIn(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("plan-optin", flag.ContinueOnError)
	provider := fs.String("provider", "", "provider whose per-token spend the owner accepts; per provider, and cleared if its billing is later changed")
	optedIn := fs.Bool("opted-in", true, "false withdraws the opt-in")
	private := fs.Bool("private", false, "record the opt-in to private repositories' runs on the provider's free tier instead")
	harness := fs.String("harness", "", "record the opt-in to this harness on the provider's plan instead, for a harness that is not open-source")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *private && *harness != "" {
		return errors.New("-private and -harness are separate opt-ins")
	}
	plans, closeStore, err := openPlans(ctx, e, *provider, true, nil)
	if err != nil {
		return err
	}
	defer closeStore()
	if *harness != "" {
		if err := plans.SetHarnessOptIn(ctx, *provider, *harness, *optedIn); err != nil {
			return err
		}
		logger.Info("planHarnessOptInRecorded", "provider", *provider, "harness", *harness, "optedIn", *optedIn)
		return nil
	}
	set := plans.SetOptIn
	if *private {
		set = plans.SetPrivateOptIn
	}
	if err := set(ctx, *provider, *optedIn); err != nil {
		return err
	}
	logger.Info("planOptInRecorded", "provider", *provider, "optedIn", *optedIn, "private", *private)
	return nil
}

// planVerdict records the verdict on a plan's terms with the wording, page and
// date it rests on.
func planVerdict(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("plan-verdict", flag.ContinueOnError)
	provider := fs.String("provider", "", "provider the verdict is about")
	verdict := fs.String("verdict", "", "allowed, restricted or unconfirmed")
	wording := fs.String("wording", "", "the vendor's own words the verdict rests on")
	source := fs.String("source", "", "https URL of the page the wording came from")
	readOn := fs.String("read-on", "", "date the wording was read, yyyy-mm-dd")
	if err := fs.Parse(args); err != nil {
		return err
	}
	note, noteErr := providers.NewVerdictNote(*verdict, *wording, *source, *readOn)
	plans, closeStore, err := openPlans(ctx, e, *provider, true, noteErr)
	if err != nil {
		return err
	}
	defer closeStore()
	if err := plans.RecordVerdict(ctx, *provider, note); err != nil {
		return err
	}
	logger.Info("planVerdictRecorded", "provider", *provider, "verdict", string(note.Verdict))
	return nil
}

// planReply records a vendor support reply and the verdict it leads to, which
// is required so a reply never sits beside a verdict it did not review.
func planReply(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("plan-reply", flag.ContinueOnError)
	provider := fs.String("provider", "", "provider the reply is about")
	text := fs.String("reply", "", "the vendor's reply")
	verdict := fs.String("verdict", "", "the verdict after the reply: allowed, restricted or unconfirmed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	now := time.Now().UTC()
	reply, replyErr := providers.NewReply(*text, now)
	v, verdictErr := providers.ParseVerdict(*verdict)
	plans, closeStore, err := openPlans(ctx, e, *provider, true, errors.Join(replyErr, verdictErr))
	if err != nil {
		return err
	}
	defer closeStore()
	if err := plans.AddReply(ctx, *provider, reply, v); err != nil {
		return err
	}
	logger.Info("planReplyRecorded", "provider", *provider, "verdict", string(v))
	return nil
}

// planListHelp is what plan-list -h prints: the rule the ranking section follows.
const planListHelp = `usage: runner plan-list

Prints every plan side by side, then each plan's latest recorded ranking against
its escalation ladder, which is one hand-picked list of models, cheapest first.
Rung 1, the cheapest ladder model, is compared with the top ranked model for each
size S, M and L, the model a claim would choose; a size where they differ is
printed with both, and a size where no model cleared the bar is named once. Every
other rung gets one line saying where that ladder model stands in each size's
ranking (ranked 2nd, below the bar, not ranked), with no verdict. A plan with no
ladder, no ranking or a top ranked model equal to rung 1 for every size gets one
line. The date is when the ranking was last read, so a carried-forward ranking
shows its own week.
`

// planListStore is what plan-list reads of the plans: each plan and the facts
// last recorded for it. It writes nothing.
type planListStore interface {
	List(ctx context.Context) ([]providers.Listing, error)
	LatestFacts(ctx context.Context, provider string) (facts providers.Facts, date string, ok bool, err error)
}

// planCaches reads the trailing runs' prompt-cache figures per plan.
type planCaches interface {
	PlanCaches(ctx context.Context, since time.Time) (map[string]store.PlanCache, error)
}

// planList prints every plan side by side, flagging the ones to look at, with
// each plan's harness pairs and their licences and its trailing runs' cached
// share per phase, then each plan's latest ranking against its ladder.
func planList(ctx context.Context, _ *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("plan-list", flag.ContinueOnError)
	fs.Usage = func() { _, _ = fmt.Fprint(fs.Output(), planListHelp) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	fsc, closeStore, err := openStore(ctx, e, "", false, nil)
	if err != nil {
		return err
	}
	defer closeStore()
	return runPlanList(ctx, os.Stdout, store.NewPlans(fsc), store.NewRecords(fsc), harnessLicences(e.harnesses), providers.Escalation, time.Now())
}

// runPlanList writes the side-by-side table and then the ranking report, reading
// the ladder of each plan through ladderOf. A plan's facts are read only when it
// has a ladder to compare them with, and one that cannot be read is named as
// unreadable while the other plans are still reported; the error returned names
// each such plan.
func runPlanList(ctx context.Context, w io.Writer, plans planListStore, records planCaches, licences map[string]runner.Licence, ladderOf func(plan string) []string, now time.Time) error {
	rows, err := plans.List(ctx)
	if err != nil {
		return err
	}
	caches, err := records.PlanCaches(ctx, now.Add(-runner.TrailingWindow))
	if err != nil {
		return err
	}
	for i := range rows {
		rows[i].Harnesses = harnessLines(rows[i].Plan.Definition.Harnesses, licences)
	}
	attachPlanCaches(rows, caches)
	if err := providers.WriteTable(w, rows); err != nil {
		return err
	}
	if len(rows) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	var failed []error
	for _, row := range rows {
		ladder := ladderOf(row.Provider)
		var ranking providers.RankingFacts
		if len(ladder) > 0 {
			facts, _, _, err := plans.LatestFacts(ctx, row.Provider)
			if err != nil {
				failed = append(failed, fmt.Errorf("reading the facts of %s: %w", row.Provider, err))
				if _, err := fmt.Fprintln(w, row.Provider+": ranking unreadable"); err != nil {
					return err
				}
				continue
			}
			ranking = facts.Ranking
		}
		if _, err := fmt.Fprintln(w, strings.Join(providers.RankingLines(row.Provider, ladder, ranking), "\n")); err != nil {
			return err
		}
	}
	return errors.Join(failed...)
}

// attachPlanCaches sets each row's phase cache cells from the figures of the
// plan named by the row's provider.
func attachPlanCaches(rows []providers.Listing, caches map[string]store.PlanCache) {
	for i := range rows {
		cache := caches[rows[i].Provider]
		rows[i].BuildCache = runner.PhaseCacheCell(cache, runner.PhaseBuild)
		rows[i].PlanCache = runner.PhaseCacheCell(cache, runner.PhasePlan)
	}
}

// harnessLines renders a plan's pairs as the side-by-side view lists them:
// open-source pairs first, keeping the plan's own order within each group.
func harnessLines(pairs []providers.HarnessPair, licences map[string]runner.Licence) []providers.HarnessLine {
	lines := make([]providers.HarnessLine, 0, len(pairs))
	for _, p := range pairs {
		lines = append(lines, providers.HarnessLine{Harness: p.Harness, Model: p.Model, Licence: string(licences[p.Harness])})
	}
	slices.SortStableFunc(lines, func(a, b providers.HarnessLine) int {
		return licenceRank(a.Licence) - licenceRank(b.Licence)
	})
	return lines
}

// licenceRank puts the open-source pairs of a plan's row first, since they are
// the ones every run may select.
func licenceRank(licence string) int {
	if licence == string(runner.LicenceOpenSource) {
		return 0
	}
	return 1
}

// harnessLicences names the licence each harness this build registers runs
// under, as the adapter that owns it records.
func harnessLicences(harnesses []runner.Harness) map[string]runner.Licence {
	licences := make(map[string]runner.Licence, len(harnesses))
	for _, h := range harnesses {
		licences[h.Name()] = h.Licence()
	}
	return licences
}

// harnessOptIn reads the opt-in each of models' plans records and returns the
// resolver a command that runs agents consults before it may select a harness,
// from the plan store the owner CLI alone writes (plan-optin -harness). It is the
// only way a harness that is not open-source is admitted: a command with no
// project to read the store from — every run job — consults no opt-in at all,
// and a plan whose record cannot be read contributes none.
func harnessOptIn(ctx context.Context, logger *slog.Logger, getenv func(string) string, models []string) runner.HarnessOptIn {
	fsc, err := firestore.NewClient(ctx, getenv("GOOGLE_CLOUD_PROJECT"))
	if err != nil {
		logger.Warn("harnessOptInUnread", "err", err.Error())
		return nil
	}
	defer func() { _ = fsc.Close() }()
	return optInResolver(ctx, logger, store.NewPlans(fsc), models)
}

// planReader reads one provider's plan record; ok is false when none is defined.
type planReader interface {
	Plan(ctx context.Context, provider string) (plan providers.Plan, ok bool, err error)
}

// optInResolver reads each distinct plan of models once; a plan that cannot be
// read records an empty opt-in set, so it is not re-read and admits no harness.
func optInResolver(ctx context.Context, logger *slog.Logger, plans planReader, models []string) runner.HarnessOptIn {
	optedIn := make(map[string]map[string]bool, len(models))
	for _, model := range models {
		plan := runner.Provider(model)
		if plan == "" {
			continue
		}
		if _, read := optedIn[plan]; read {
			continue
		}
		record, ok, err := plans.Plan(ctx, plan)
		if err != nil {
			logger.Warn("harnessOptInUnread", "plan", plan, "err", err.Error())
			optedIn[plan] = map[string]bool{}
			continue
		}
		names := map[string]bool{}
		if ok {
			for _, harness := range record.HarnessOptIn {
				names[harness] = true
			}
		}
		optedIn[plan] = names
	}
	return func(plan, harness string) bool { return optedIn[plan][harness] }
}

// openStore opens the store's client for an owner command: the account must be
// the owner's, and a command naming a provider must name a valid one with valid
// input before Firestore is touched, so a refusal never reaches it.
func openStore(ctx context.Context, e env, provider string, named bool, inputErr error) (*firestore.Client, func(), error) {
	if err := e.identity.CheckAccount(); err != nil {
		return nil, nil, err
	}
	if named && !providerPattern.MatchString(provider) {
		return nil, nil, fmt.Errorf("provider %q is not a provider name", provider)
	}
	if inputErr != nil {
		return nil, nil, inputErr
	}
	if e.project == "" {
		return nil, nil, errors.New("GOOGLE_CLOUD_PROJECT is not set")
	}
	fsc, err := firestore.NewClient(ctx, e.project)
	if err != nil {
		return nil, nil, fmt.Errorf("firestore client: %w", err)
	}
	return fsc, func() { _ = fsc.Close() }, nil
}

// openPlans opens the plan store for an owner command.
func openPlans(ctx context.Context, e env, provider string, named bool, inputErr error) (*store.Plans, func(), error) {
	fsc, closeStore, err := openStore(ctx, e, provider, named, inputErr)
	if err != nil {
		return nil, nil, err
	}
	return store.NewPlans(fsc), closeStore, nil
}
