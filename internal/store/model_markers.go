package store

import (
	"context"
	"fmt"
	"maps"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	prov "github.com/alvintoh/forge-wingman/internal/providers"
)

const (
	modelMarkersDocID = "model_markers"
	markersField      = "markers"
)

// ModelMarkers keeps which models carry a mark, by model id, in one settings
// document so the rate documents stay pure rates.
type ModelMarkers struct {
	client *firestore.Client
}

// NewModelMarkers returns a ModelMarkers backed by client.
func NewModelMarkers(client *firestore.Client) *ModelMarkers { return &ModelMarkers{client: client} }

func modelMarkersDoc(client *firestore.Client) *firestore.DocumentRef {
	return client.Collection(settingsCollection).Doc(modelMarkersDocID)
}

// readMarkersTx returns the document's marks inside tx, empty while none is saved.
func readMarkersTx(tx *firestore.Transaction, ref *firestore.DocumentRef) (map[string]string, error) {
	snap, err := tx.Get(ref)
	if status.Code(err) == codes.NotFound {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the model markers: %w", err)
	}
	return decodeMarkers(snap.Data()), nil
}

// decodeMarkers is the string marks in a document's data; a value that is not a
// string is dropped.
func decodeMarkers(data map[string]any) map[string]string {
	marks := map[string]string{}
	raw, _ := data[markersField].(map[string]any)
	for model, v := range raw {
		if mark, ok := v.(string); ok {
			marks[model] = mark
		}
	}
	return marks
}

// Read returns every mark by model id.
func (m *ModelMarkers) Read(ctx context.Context) (map[string]string, error) {
	snap, err := modelMarkersDoc(m.client).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the model markers: %w", err)
	}
	return decodeMarkers(snap.Data()), nil
}

// ClearOnSave clears every price_changed mark and the new mark of each model in
// chosen, in one transaction.
func (m *ModelMarkers) ClearOnSave(ctx context.Context, chosen []string) error {
	ref := modelMarkersDoc(m.client)
	err := m.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		marks, err := readMarkersTx(tx, ref)
		if err != nil {
			return err
		}
		before := maps.Clone(marks)
		for model, mark := range before {
			if mark == prov.MarkPriceChanged {
				delete(marks, model)
			}
		}
		for _, model := range chosen {
			delete(marks, model) // only new marks remain once price_changed ones are gone
		}
		if maps.Equal(before, marks) {
			return nil
		}
		return tx.Set(ref, map[string]any{markersField: marks})
	})
	if err != nil {
		return fmt.Errorf("clearing the model markers: %w", err)
	}
	return nil
}
