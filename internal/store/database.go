package store

import (
	"context"

	"cloud.google.com/go/firestore"
)

// Database is the one Firestore database all of the app's data lives in
// (adr/0026).
const Database = "forge-wingman"

// OpenFirestore opens a client on Database in project. Every service opens its
// client here, so none can name another database.
func OpenFirestore(ctx context.Context, project string) (*firestore.Client, error) {
	return firestore.NewClientWithDatabase(ctx, project, Database)
}
