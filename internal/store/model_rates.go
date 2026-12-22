package store

import (
	"context"
	"fmt"
	"net/url"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	prov "github.com/alvintoh/forge-wingman/internal/providers"
)

// modelRatesCollection holds one document per rated model, its id the model's
// id path-escaped because a model id like opencode-go/glm-5.3 carries a slash a
// document id cannot.
const modelRatesCollection = "model_rates"

// ModelRates reads and seeds the model rate catalogue.
type ModelRates struct {
	client *firestore.Client
}

// NewModelRates returns a ModelRates backed by client.
func NewModelRates(client *firestore.Client) *ModelRates { return &ModelRates{client: client} }

// ReadRates returns every document in the collection. A document that cannot be
// decoded is returned marked Undecodable with its model taken from its id, so the
// caller can log it and keep that model's last rates rather than lose the rest.
func (m *ModelRates) ReadRates(ctx context.Context) ([]prov.RateDoc, error) {
	snaps, err := m.client.Collection(modelRatesCollection).Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", modelRatesCollection, err)
	}
	docs := make([]prov.RateDoc, 0, len(snaps))
	for _, snap := range snaps {
		var d prov.RateDoc
		if err := snap.DataTo(&d); err != nil {
			model, _ := url.PathUnescape(snap.Ref.ID)
			d = prov.RateDoc{Model: model, Undecodable: true}
		}
		d.DocID = snap.Ref.ID
		docs = append(docs, d)
	}
	return docs, nil
}

// SeedRates creates every document in one transaction, so a seed that fails
// leaves the collection empty, never partly filled. A document that already
// exists means another seeder won, which is success; nothing is overwritten.
func (m *ModelRates) SeedRates(ctx context.Context, docs []prov.RateDoc) error {
	err := m.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		for _, d := range docs {
			if err := tx.Create(m.client.Collection(modelRatesCollection).Doc(prov.RateDocID(d.Model)), d); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("seeding %s: %w", modelRatesCollection, err)
	}
	return nil
}

// AddRate creates doc and marks its model new in one transaction. It reports
// false, and writes nothing, when the model already has a document, so an owner's
// edit is never overwritten.
func (m *ModelRates) AddRate(ctx context.Context, doc prov.RateDoc) (bool, error) {
	ref := m.client.Collection(modelRatesCollection).Doc(prov.RateDocID(doc.Model))
	marks := modelMarkersDoc(m.client)
	created := false
	err := m.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		created = false
		if _, err := tx.Get(ref); err == nil {
			return nil
		} else if status.Code(err) != codes.NotFound {
			return err
		}
		current, err := readMarkersTx(tx, marks)
		if err != nil {
			return err
		}
		current[doc.Model] = prov.MarkNew
		if err := tx.Create(ref, doc); err != nil {
			return err
		}
		created = true
		return tx.Set(marks, map[string]any{markersField: current})
	})
	if err != nil {
		return false, fmt.Errorf("adding the rates of %s: %w", doc.Model, err)
	}
	return created, nil
}

// ChangeRate replaces the stored document of doc's model with doc and marks the
// model price_changed in one transaction; a model already marked new keeps that
// mark, so choosing it is what clears it.
func (m *ModelRates) ChangeRate(ctx context.Context, doc prov.RateDoc) error {
	ref := m.client.Collection(modelRatesCollection).Doc(prov.RateDocID(doc.Model))
	marks := modelMarkersDoc(m.client)
	err := m.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		current, err := readMarkersTx(tx, marks)
		if err != nil {
			return err
		}
		if current[doc.Model] != prov.MarkNew {
			current[doc.Model] = prov.MarkPriceChanged
		}
		if err := tx.Set(ref, doc); err != nil {
			return err
		}
		return tx.Set(marks, map[string]any{markersField: current})
	})
	if err != nil {
		return fmt.Errorf("changing the rates of %s: %w", doc.Model, err)
	}
	return nil
}
