package store

import (
	"context"
	"fmt"
	"slices"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const modelChoiceDocID = "model-choice"

// modelChoicePhases are the phases in the order they are reported, with each one's stored field.
var modelChoicePhases = []struct {
	phase runner.Phase
	field string
}{
	{runner.PhasePlan, "plan"}, {runner.PhaseBuild, "build"}, {runner.PhaseReview, "review"},
}

// ModelChoice keeps the owner's model for each phase in the owner database, which
// the surface sets and every dispatch reads.
type ModelChoice struct {
	client *firestore.Client
}

// NewModelChoice returns a ModelChoice backed by client, which must be one
// opened on OwnerDatabase.
func NewModelChoice(client *firestore.Client) *ModelChoice {
	return &ModelChoice{client: client}
}

func (m *ModelChoice) doc() *firestore.DocumentRef {
	return m.client.Collection(settingsCollection).Doc(modelChoiceDocID)
}

// decodeModelChoice reads the stored phases from a document's data, and names
// the phases whose stored value is not a string, which read as not chosen.
func decodeModelChoice(data map[string]any) (runner.ModelChoice, []runner.Phase) {
	var c runner.ModelChoice
	var notString []runner.Phase
	for _, p := range modelChoicePhases {
		v, present := data[p.field]
		if !present {
			continue
		}
		id, ok := v.(string)
		if !ok {
			notString = append(notString, p.phase)
			continue
		}
		switch p.phase {
		case runner.PhasePlan:
			c.Plan = id
		case runner.PhaseBuild:
			c.Build = id
		case runner.PhaseReview:
			c.Review = id
		}
	}
	return c, notString
}

// readModelChoice is the stored choice as it stands, the valid phases beside the
// phases that are not valid, in plan, build, review order.
func readModelChoice(data map[string]any) (stored, valid runner.ModelChoice, invalid []runner.Phase) {
	stored, notString := decodeModelChoice(data)
	valid, bad := stored.Valid()
	for _, p := range modelChoicePhases {
		if slices.Contains(bad, p.phase) || slices.Contains(notString, p.phase) {
			invalid = append(invalid, p.phase)
		}
	}
	return stored, valid, invalid
}

// read returns the document's data, empty while none is saved.
func (m *ModelChoice) read(ctx context.Context) (map[string]any, error) {
	snap, err := m.doc().Get(ctx)
	if status.Code(err) == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the model choice: %w", err)
	}
	return snap.Data(), nil
}

// Saved returns the phases the owner chose that are valid, the others empty, and
// the phases that are not valid, so one stale phase does not drop the rest.
func (m *ModelChoice) Saved(ctx context.Context) (runner.ModelChoice, []runner.Phase, error) {
	data, err := m.read(ctx)
	if err != nil {
		return runner.ModelChoice{}, nil, err
	}
	_, valid, invalid := readModelChoice(data)
	return valid, invalid, nil
}

// Value returns each phase's stored model, its default while none is chosen, and
// the phases whose stored model is not valid.
func (m *ModelChoice) Value(ctx context.Context) (runner.ModelChoice, []runner.Phase, error) {
	data, err := m.read(ctx)
	if err != nil {
		return runner.ModelChoice{}, nil, err
	}
	stored, _, invalid := readModelChoice(data)
	return stored.WithDefaults(), invalid, nil
}

// Set saves model for phase in one transaction, effective from the next dispatch.
// It checks the phase against the other phases' valid models only, so a stale
// phase beside it neither blocks the save nor is saved over.
func (m *ModelChoice) Set(ctx context.Context, phase runner.Phase, model string, at time.Time) error {
	field := ""
	for _, p := range modelChoicePhases {
		if p.phase == phase {
			field = p.field
		}
	}
	err := m.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(m.doc())
		var data map[string]any
		switch {
		case status.Code(err) == codes.NotFound:
		case err != nil:
			return fmt.Errorf("reading the model choice: %w", err)
		default:
			data = snap.Data()
		}
		_, valid, _ := readModelChoice(data)
		if _, err := valid.WithPhase(phase, model); err != nil {
			return err
		}
		return tx.Set(m.doc(), map[string]any{field: model, setAtField: at}, firestore.MergeAll)
	})
	if err != nil {
		return fmt.Errorf("setting the model choice: %w", err)
	}
	return nil
}
