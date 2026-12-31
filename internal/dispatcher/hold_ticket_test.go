package dispatcher

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// holdServer answers the hold read with read, and records the variables of every
// label it is asked to add, which it answers with success.
func holdServer(t *testing.T, read map[string]any, success bool) (Linear, *[]map[string]any) {
	t.Helper()
	added := new([]map[string]any)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding: %v", err)
		}
		data := read
		if strings.Contains(req.Query, "issueAddLabel") {
			*added = append(*added, req.Variables)
			data = map[string]any{"issueAddLabel": map[string]any{"success": success}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return Linear{Endpoint: srv.URL + "/graphql", Tokens: fixedToken("tok"), Delegate: "agent-1", Client: srv.Client()}, added
}

func holdRead(held bool, labels ...map[string]any) map[string]any {
	on := []map[string]any{}
	if held {
		on = append(on, map[string]any{"id": "label-hold"})
	}
	return map[string]any{
		"issue":       map[string]any{"id": "issue-uuid", "team": map[string]any{"id": "team-1"}, "labels": map[string]any{"nodes": on}},
		"issueLabels": map[string]any{"nodes": labels},
	}
}

func TestLinearHoldTicketAddsOnlyTheHoldLabelTheTicketsTeamCanUse(t *testing.T) {
	other := map[string]any{"id": "label-other", "team": map[string]any{"id": "team-2"}}
	for name, own := range map[string]map[string]any{
		"its team's":      {"id": "label-hold", "team": map[string]any{"id": "team-1"}},
		"the workspace's": {"id": "label-hold", "team": nil},
	} {
		t.Run(name, func(t *testing.T) {
			linear, added := holdServer(t, holdRead(false, own, other), true)
			if err := linear.HoldTicket(context.Background(), "FRG-18"); err != nil {
				t.Fatal(err)
			}
			want := []map[string]any{{"id": "issue-uuid", "label": "label-hold"}}
			if !reflect.DeepEqual(*added, want) {
				t.Fatalf("added %v, want %v", *added, want)
			}
		})
	}
}

func TestLinearHoldTicketLeavesAHeldTicketAlone(t *testing.T) {
	linear, added := holdServer(t, holdRead(true), true)
	if err := linear.HoldTicket(context.Background(), "FRG-18"); err != nil {
		t.Fatal(err)
	}
	if len(*added) != 0 {
		t.Fatalf("added %v, want nothing", *added)
	}
}

func TestLinearHoldTicketFailsWhenTheHoldIsNotOn(t *testing.T) {
	label := map[string]any{"id": "label-hold", "team": nil}
	other := map[string]any{"id": "label-other", "team": map[string]any{"id": "team-2"}}
	for name, tc := range map[string]struct {
		read    map[string]any
		success bool
	}{
		"no such label for its team": {holdRead(false, other), true},
		"Linear refused it":          {holdRead(false, label), false},
		"no such ticket":             {map[string]any{"issue": nil, "issueLabels": map[string]any{"nodes": []any{label}}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			linear, _ := holdServer(t, tc.read, tc.success)
			if err := linear.HoldTicket(context.Background(), "FRG-18"); err == nil {
				t.Fatal("err = nil, want the ticket reported as not held")
			}
		})
	}
}
