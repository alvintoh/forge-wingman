package store

import (
	"context"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"errors"
)

func TestCopyOptionsValidate(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    CopyOptions
		bad  bool
	}{
		{"valid", CopyOptions{From: "(default)", To: "forge-wingman"}, false},
		{"valid with collections", CopyOptions{From: "a", To: "b", Collections: []string{"runs", "settings"}}, false},
		{"empty source", CopyOptions{To: "b"}, true},
		{"empty destination", CopyOptions{From: "a"}, true},
		{"same database", CopyOptions{From: "a", To: "a"}, true},
		{"empty collection", CopyOptions{From: "a", To: "b", Collections: []string{"runs", " "}}, true},
		{"padded collection", CopyOptions{From: "a", To: "b", Collections: []string{"runs", " settings"}}, true},
		{"duplicate collection", CopyOptions{From: "a", To: "b", Collections: []string{"runs", "runs"}}, true},
		{"nested collection", CopyOptions{From: "a", To: "b", Collections: []string{"runs/x/y"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.o.Validate(); (err != nil) != tc.bad {
				t.Fatalf("err = %v, bad = %v", err, tc.bad)
			}
		})
	}
}

func TestCopyDatabaseRefusesBadOptionsBeforeTouchingAClient(t *testing.T) {
	if _, err := CopyDatabase(context.Background(), nil, nil, CopyOptions{From: "a", To: "a"}); err == nil {
		t.Fatal("copy onto itself was accepted")
	}
}

func TestSplitBatches(t *testing.T) {
	for _, tc := range []struct {
		n, size int
		want    [][2]int
	}{
		{0, 400, nil},
		{1, 400, [][2]int{{0, 1}}},
		{400, 400, [][2]int{{0, 400}}},
		{401, 400, [][2]int{{0, 400}, {400, 401}}},
		{900, 400, [][2]int{{0, 400}, {400, 800}, {800, 900}}},
	} {
		if got := splitBatches(tc.n, tc.size); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("splitBatches(%d, %d) = %v, want %v", tc.n, tc.size, got, tc.want)
		}
	}
}

func TestDiffCollection(t *testing.T) {
	doc := func(v string) map[string]any { return map[string]any{"k": v} }
	for _, tc := range []struct {
		name     string
		src, dst map[string]map[string]any
		want     []string
	}{
		{"equal", map[string]map[string]any{"a": doc("1")}, map[string]map[string]any{"a": doc("1")}, nil},
		{"missing", map[string]map[string]any{"a": doc("1")}, map[string]map[string]any{},
			[]string{"p: 1 documents in the source, 0 in the destination", "p/a: missing from the destination"}},
		{"extra in destination", map[string]map[string]any{}, map[string]map[string]any{"a": doc("1")},
			[]string{"p: 0 documents in the source, 1 in the destination"}},
		{"changed data", map[string]map[string]any{"a": doc("1")}, map[string]map[string]any{"a": doc("2")},
			[]string{"p/a: data differs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := diffCollection("p", tc.src, tc.dst); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("diff = %v, want %v", got, tc.want)
			}
		})
	}
}

// copyClients returns two emulator clients; separate projects, fresh on every
// run, keep the two sides apart and leave nothing to clean up.
func copyClients(t *testing.T) (from, to *firestore.Client) {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	from, err := firestore.NewClient(ctx, "copy-from-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	to, err = firestore.NewClient(ctx, "copy-to-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = from.Close(); _ = to.Close() })
	return from, to
}

func TestCopyDatabaseCopiesNestedDocumentsAndRepeatsHarmlessly(t *testing.T) {
	from, to := copyClients(t)
	ctx := context.Background()
	seed := map[string]map[string]any{
		"alpha/a1":                {"n": int64(1), "s": "x"},
		"alpha/a2":                {"n": int64(2)},
		"alpha/a1/sub/s1":         {"deep": true},
		"alpha/a1/sub/s1/leaf/l1": {"v": "leaf"},
		"beta/b1":                 {"list": []any{"p", "q"}},
		"gamma/g1":                {"skipped": true},
	}
	for path, data := range seed {
		if _, err := from.Doc(path).Set(ctx, data); err != nil {
			t.Fatal(err)
		}
	}
	// A document that holds only subcollections must still be walked.
	if _, err := from.Doc("beta/b1/ghost/g/under/u").Set(ctx, map[string]any{"v": 1}); err != nil {
		t.Fatal(err)
	}

	dry, err := CopyDatabase(ctx, from, to, CopyOptions{From: "f", To: "t", Collections: []string{"alpha", "beta"}, DryRun: true})
	if err != nil || dry.Documents() == 0 {
		t.Fatalf("dry run = %+v, %v", dry, err)
	}
	if got, _ := readCollection(ctx, to, "alpha"); len(got) != 0 {
		t.Fatalf("dry run wrote %d documents", len(got))
	}

	opts := CopyOptions{From: "f", To: "t", Collections: []string{"alpha", "beta"}}
	res, err := CopyDatabase(ctx, from, to, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Documents() != dry.Documents() {
		t.Fatalf("copied %d documents, dry run counted %d", res.Documents(), dry.Documents())
	}
	for _, p := range res.Paths {
		src, _ := readCollection(ctx, from, p.Path)
		dst, _ := readCollection(ctx, to, p.Path)
		if !reflect.DeepEqual(src, dst) {
			t.Errorf("%s differs: %v vs %v", p.Path, src, dst)
		}
	}
	if got, _ := readCollection(ctx, to, "gamma"); len(got) != 0 {
		t.Errorf("collection outside -collections was copied: %v", got)
	}
	again, err := CopyDatabase(ctx, from, to, opts)
	if err != nil || !reflect.DeepEqual(again, res) {
		t.Fatalf("second run = %+v, %v, want %+v", again, err, res)
	}
}

func TestCopyDatabaseFailsVerificationOnAnExtraDestinationDocument(t *testing.T) {
	from, to := copyClients(t)
	ctx := context.Background()
	if _, err := from.Doc("delta/d1").Set(ctx, map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := to.Doc("delta/stray").Set(ctx, map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	_, err := CopyDatabase(ctx, from, to, CopyOptions{From: "f", To: "t", Collections: []string{"delta"}})
	if !errors.Is(err, ErrCopyMismatch) || !strings.Contains(err.Error(), "delta") {
		t.Fatalf("err = %v, want ErrCopyMismatch naming delta", err)
	}
}
