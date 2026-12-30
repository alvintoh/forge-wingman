package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

type githubMinutesPauseDoc struct {
	Account     string    `firestore:"account"`
	PausedAt    time.Time `firestore:"paused_at"`
	Until       time.Time `firestore:"until"`
	LastProbeAt time.Time `firestore:"last_probe_at"`
	ProbeRepo   string    `firestore:"probe_repo"`
	ProbeRunID  string    `firestore:"probe_run_id"`
	ProbeRunURL string    `firestore:"probe_run_url"`
}

// GitHubMinutes keeps one github_minutes/<account> document per GitHub account
// whose Actions minutes ran out, which the dispatcher writes and both the
// dispatcher and surface read.
type GitHubMinutes struct {
	client *firestore.Client
}

// NewGitHubMinutes returns a GitHubMinutes backed by client.
func NewGitHubMinutes(client *firestore.Client) *GitHubMinutes {
	return &GitHubMinutes{client: client}
}

func (g *GitHubMinutes) doc(account string) *firestore.DocumentRef {
	return g.client.Collection(githubMinutesCollection).Doc(strings.ToLower(strings.TrimSpace(account)))
}

// Pauses returns every stored pause, active or not, in account order.
func (g *GitHubMinutes) Pauses(ctx context.Context) ([]dispatcher.GitHubMinutesPause, error) {
	iter := g.client.Collection(githubMinutesCollection).Documents(ctx)
	defer iter.Stop()
	var out []dispatcher.GitHubMinutesPause
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading the GitHub minutes pauses: %w", err)
		}
		var doc githubMinutesPauseDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, fmt.Errorf("decoding the GitHub minutes pause %s: %w", snap.Ref.ID, err)
		}
		out = append(out, dispatcher.GitHubMinutesPause{
			Account: doc.Account, PausedAt: doc.PausedAt, Until: doc.Until,
			LastProbeAt: doc.LastProbeAt, ProbeRepo: doc.ProbeRepo, ProbeRunID: doc.ProbeRunID, ProbeRunURL: doc.ProbeRunURL,
		})
	}
	return out, nil
}

// StartPause records p unless an active pause already exists for its account,
// reporting whether it created one.
func (g *GitHubMinutes) StartPause(ctx context.Context, p dispatcher.GitHubMinutesPause, at time.Time) (bool, error) {
	p.Account = strings.ToLower(strings.TrimSpace(p.Account))
	if p.Account == "" || p.Until.IsZero() {
		return false, errors.New("a GitHub minutes pause needs an account and a reset time")
	}
	doc := g.doc(p.Account)
	var created bool
	err := g.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		created = false
		snap, err := tx.Get(doc)
		switch {
		case status.Code(err) == codes.NotFound:
		case err != nil:
			return err
		default:
			var existing githubMinutesPauseDoc
			if err := snap.DataTo(&existing); err != nil {
				return err
			}
			if existing.Until.After(at) {
				return nil
			}
		}
		if err := tx.Set(doc, githubMinutesPauseDoc{
			Account: p.Account, PausedAt: p.PausedAt, Until: p.Until, LastProbeAt: p.LastProbeAt,
		}); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("starting the GitHub minutes pause for %s: %w", p.Account, err)
	}
	return created, nil
}

// ReserveProbe takes account's one try of at's UTC day for runID in one
// transaction, so of two overlapping polls only one dispatches a try. It reports
// true for a pause that has since cleared or expired, which needs no try.
func (g *GitHubMinutes) ReserveProbe(ctx context.Context, account, repo, runID, runURL string, at time.Time) (bool, error) {
	doc := g.doc(account)
	var ok bool
	err := g.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		ok = true
		snap, err := tx.Get(doc)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		var p githubMinutesPauseDoc
		if err := snap.DataTo(&p); err != nil {
			return err
		}
		pause := dispatcher.GitHubMinutesPause{Until: p.Until, LastProbeAt: p.LastProbeAt}
		if !pause.Active(at) {
			return nil
		}
		if ok = pause.MayProbe(at); !ok {
			return nil
		}
		p.LastProbeAt, p.ProbeRepo, p.ProbeRunID, p.ProbeRunURL = at, repo, runID, runURL
		return tx.Set(doc, p)
	})
	if err != nil {
		return false, fmt.Errorf("reserving the GitHub minutes try of %s: %w", account, err)
	}
	return ok, nil
}

// RecordProbe records that runID was dispatched for account as its one probe
// of the UTC day, leaving a pause that has since cleared alone.
func (g *GitHubMinutes) RecordProbe(ctx context.Context, account, repo, runID, runURL string, at time.Time) error {
	account = strings.ToLower(strings.TrimSpace(account))
	doc := g.doc(account)
	err := g.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(doc)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		var p githubMinutesPauseDoc
		if err := snap.DataTo(&p); err != nil {
			return err
		}
		if !p.Until.After(at) {
			return nil
		}
		p.LastProbeAt, p.ProbeRepo, p.ProbeRunID, p.ProbeRunURL = at, repo, runID, runURL
		return tx.Set(doc, p)
	})
	if err != nil {
		return fmt.Errorf("recording the GitHub minutes probe of %s: %w", account, err)
	}
	return nil
}

// ClearPause removes account's pause, leaving every other account's as it is.
func (g *GitHubMinutes) ClearPause(ctx context.Context, account string) error {
	if _, err := g.doc(account).Delete(ctx); err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("clearing the GitHub minutes pause of %s: %w", account, err)
	}
	return nil
}
