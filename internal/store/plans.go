package store

import (
	"context"
	"fmt"
	"slices"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	prov "github.com/alvintoh/forge-wingman/internal/providers"
)

const (
	// plansCollection holds one provider_plans/<provider> document per plan,
	// written only by the owner's runner commands.
	plansCollection = "provider_plans"
	// factsCollection is the subcollection of a plan the plan facts refresh
	// writes, one document per read date.
	factsCollection = "facts"
)

// Plans reads and writes the owner's provider plan records.
type Plans struct {
	client *firestore.Client
}

// NewPlans returns a Plans backed by client.
func NewPlans(client *firestore.Client) *Plans { return &Plans{client: client} }

func (p *Plans) doc(provider string) *firestore.DocumentRef {
	return p.client.Collection(plansCollection).Doc(provider)
}

// PutDefinition writes provider's definition, leaving any verdict and replies
// already recorded as they are. A change of billing withdraws the opt-in in the
// same write, so consent given for one kind of billing never carries to another.
func (p *Plans) PutDefinition(ctx context.Context, provider string, def prov.Definition) error {
	ref := p.doc(provider)
	err := p.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		var before prov.Plan
		switch snap, err := tx.Get(ref); {
		case status.Code(err) == codes.NotFound:
		case err != nil:
			return err
		default:
			if err := snap.DataTo(&before); err != nil {
				return err
			}
		}
		data := map[string]any{"definition": def}
		paths := []firestore.FieldPath{{"definition"}}
		if before.Definition.Billing != def.Billing {
			data["opted_in"], data["private_opt_in"] = false, false
			paths = append(paths, firestore.FieldPath{"opted_in"}, firestore.FieldPath{"private_opt_in"})
		}
		return tx.Set(ref, data, firestore.Merge(paths...))
	})
	if err != nil {
		return fmt.Errorf("writing plan %s: %w", provider, err)
	}
	return nil
}

// RecordVerdict records the verdict and its evidence on provider's plan, which
// must already be defined.
func (p *Plans) RecordVerdict(ctx context.Context, provider string, note prov.VerdictNote) error {
	_, err := p.doc(provider).Update(ctx, []firestore.Update{
		{Path: "verdict", Value: note.Verdict},
		{Path: "verdict_wording", Value: note.Wording},
		{Path: "verdict_source", Value: note.Source},
		{Path: "verdict_read_on", Value: note.ReadOn},
	})
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("plan %s is not defined", provider)
	}
	if err != nil {
		return fmt.Errorf("recording the verdict on plan %s: %w", provider, err)
	}
	return nil
}

// AddReply appends a vendor reply to provider's plan and sets the verdict in
// the same write, so a reply never lands without the verdict it was read for.
func (p *Plans) AddReply(ctx context.Context, provider string, reply prov.Reply, verdict prov.Verdict) error {
	_, err := p.doc(provider).Update(ctx, []firestore.Update{
		{Path: "replies", Value: firestore.ArrayUnion(reply)},
		{Path: "verdict", Value: verdict},
	})
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("plan %s is not defined", provider)
	}
	if err != nil {
		return fmt.Errorf("recording a reply on plan %s: %w", provider, err)
	}
	return nil
}

// SetOptIn records whether the owner consents to spend on provider's per-token
// plan, which must already be defined.
func (p *Plans) SetOptIn(ctx context.Context, provider string, optedIn bool) error {
	return p.setConsent(ctx, provider, "opted_in", optedIn)
}

// SetPrivateOptIn records whether the owner consents to private repositories'
// runs on provider's free tier, which must already be defined.
func (p *Plans) SetPrivateOptIn(ctx context.Context, provider string, optedIn bool) error {
	return p.setConsent(ctx, provider, "private_opt_in", optedIn)
}

// SetHarnessOptIn records whether the owner consents to harness running on
// provider's plan, which must already be defined. The consent is one name in the
// plan's own list, so two harnesses are opted in independently and a name opted
// in twice leaves the list as it was. A name the plan does not offer cannot be
// opted in, though it can still be withdrawn.
func (p *Plans) SetHarnessOptIn(ctx context.Context, provider, harness string, optedIn bool) error {
	var consent any = firestore.ArrayUnion(harness)
	if !optedIn {
		consent = firestore.ArrayRemove(harness)
	} else {
		plan, ok, err := p.Plan(ctx, provider)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("plan %s is not defined", provider)
		}
		if !plan.OffersHarness(harness) {
			return fmt.Errorf("plan %s offers no harness %q", provider, harness)
		}
	}
	_, err := p.doc(provider).Update(ctx, []firestore.Update{{Path: "harness_opt_in", Value: consent}})
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("plan %s is not defined", provider)
	}
	if err != nil {
		return fmt.Errorf("recording harness %s's opt-in on plan %s: %w", harness, provider, err)
	}
	return nil
}

// setConsent writes one of the owner's consent fields on provider's plan.
func (p *Plans) setConsent(ctx context.Context, provider, field string, optedIn bool) error {
	_, err := p.doc(provider).Update(ctx, []firestore.Update{{Path: field, Value: optedIn}})
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("plan %s is not defined", provider)
	}
	if err != nil {
		return fmt.Errorf("recording %s on plan %s: %w", field, provider, err)
	}
	return nil
}

// Plan reads provider's plan record; ok is false when none is defined.
func (p *Plans) Plan(ctx context.Context, provider string) (plan prov.Plan, ok bool, err error) {
	snap, err := p.doc(provider).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return prov.Plan{}, false, nil
	}
	if err != nil {
		return prov.Plan{}, false, fmt.Errorf("reading plan %s: %w", provider, err)
	}
	if err := snap.DataTo(&plan); err != nil {
		return prov.Plan{}, false, fmt.Errorf("decoding plan %s: %w", provider, err)
	}
	return plan, true, nil
}

// Verdict reports the verdict recorded for provider. A provider with no plan,
// or a plan with no verdict yet, is unconfirmed.
func (p *Plans) Verdict(ctx context.Context, provider string) (prov.Verdict, error) {
	plan, ok, err := p.Plan(ctx, provider)
	if err != nil {
		return "", err
	}
	if !ok {
		return prov.VerdictUnconfirmed, nil
	}
	return plan.RecordedVerdict(), nil
}

// List reads every plan with the date of its latest refreshed facts, ordered by
// provider.
func (p *Plans) List(ctx context.Context) ([]prov.Listing, error) {
	snaps, err := p.client.Collection(plansCollection).OrderBy(firestore.DocumentID, firestore.Asc).Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("listing plans: %w", err)
	}
	rows := make([]prov.Listing, 0, len(snaps))
	for _, snap := range snaps {
		var plan prov.Plan
		if err := snap.DataTo(&plan); err != nil {
			return nil, fmt.Errorf("decoding plan %s: %w", snap.Ref.ID, err)
		}
		date, err := p.latestFactsDate(ctx, snap.Ref)
		if err != nil {
			return nil, err
		}
		rows = append(rows, prov.Listing{Provider: snap.Ref.ID, Plan: plan, FactsDate: date})
	}
	return rows, nil
}

// PutFacts writes one dated read of provider's sources, which must already be
// defined. It is this store's only writer of the facts subcollection: nothing
// here touches the plan's definition, verdict, replies or opt-ins, so a refresh
// cannot change which provider runs.
func (p *Plans) PutFacts(ctx context.Context, provider, date string, facts prov.Facts) error {
	_, err := p.doc(provider).Collection(factsCollection).Doc(date).Set(ctx, facts)
	if err != nil {
		return fmt.Errorf("writing plan %s's facts for %s: %w", provider, date, err)
	}
	return nil
}

// LatestFacts reads the newest facts document recorded for provider's plan, with
// its own date as the id; ok is false when the plan has none.
func (p *Plans) LatestFacts(ctx context.Context, provider string) (facts prov.Facts, date string, ok bool, err error) {
	date, err = p.latestFactsDate(ctx, p.doc(provider))
	if err != nil || date == "" {
		return prov.Facts{}, "", false, err
	}
	facts, ok, err = p.FactsOn(ctx, provider, date)
	if err != nil || !ok {
		return prov.Facts{}, "", false, err
	}
	return facts, date, true, nil
}

// FactsOn reads the facts document of provider's plan dated date; ok is false
// when there is none.
func (p *Plans) FactsOn(ctx context.Context, provider, date string) (facts prov.Facts, ok bool, err error) {
	snap, err := p.doc(provider).Collection(factsCollection).Doc(date).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return prov.Facts{}, false, nil
	}
	if err != nil {
		return prov.Facts{}, false, fmt.Errorf("reading plan %s's facts for %s: %w", provider, date, err)
	}
	if err := snap.DataTo(&facts); err != nil {
		return prov.Facts{}, false, fmt.Errorf("decoding plan %s's facts for %s: %w", provider, date, err)
	}
	return facts, true, nil
}

// FactsDates is the date of every facts document of provider's plan, newest first.
func (p *Plans) FactsDates(ctx context.Context, provider string) ([]string, error) {
	return p.factsDates(ctx, p.doc(provider))
}

// latestFactsDate is the id, a read date, of the newest document in plan's
// facts subcollection, or "" when there is none.
func (p *Plans) latestFactsDate(ctx context.Context, plan *firestore.DocumentRef) (string, error) {
	dates, err := p.factsDates(ctx, plan)
	if err != nil || len(dates) == 0 {
		return "", err
	}
	return dates[0], nil
}

// factsDates is the id of every document in plan's facts subcollection, newest
// first. It reads the ids ascending and reverses them, since a descending key
// scan is unsupported.
func (p *Plans) factsDates(ctx context.Context, plan *firestore.DocumentRef) ([]string, error) {
	snaps, err := plan.Collection(factsCollection).Select().OrderBy(firestore.DocumentID, firestore.Asc).Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("reading the facts of plan %s: %w", plan.ID, err)
	}
	dates := make([]string, 0, len(snaps))
	for _, snap := range slices.Backward(snaps) {
		dates = append(dates, snap.Ref.ID)
	}
	return dates, nil
}
