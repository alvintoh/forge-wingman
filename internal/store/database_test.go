package store

import (
	"context"
	"testing"
)

func TestOpenFirestoreOpensTheAppDatabase(t *testing.T) {
	// An emulator address keeps the open offline and credential-free; nothing dials it.
	t.Setenv("FIRESTORE_EMULATOR_HOST", "localhost:1")
	client, err := OpenFirestore(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	want := "projects/p/databases/forge-wingman/documents/runs"
	if got := client.Collection("runs").Path; got != want {
		t.Fatalf("collection path = %q, want %q", got, want)
	}
}
