package dispatcher

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestLinearHoldTicketAddsTheHoldKeepingEveryLabel(t *testing.T) {
	var queries []string
	var updates []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding: %v", err)
		}
		queries = append(queries, req.Query)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "TicketHold"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"issue": map[string]any{
					"id":   "issue-uuid",
					"team": map[string]any{"id": "team-1"},
					"labels": map[string]any{"nodes": []map[string]any{
						{"id": "label-size", "name": "size:M"},
					}},
				},
				"issueLabels": map[string]any{"nodes": []map[string]any{
					{"id": "label-hold", "name": "wingman:hold", "team": map[string]any{"id": "team-1"}},
				}},
			}})
		case strings.Contains(req.Query, "AddTicketLabel"):
			updates = append(updates, req.Variables)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"issueUpdate": map[string]any{
					"success": true,
					"issue": map[string]any{"labels": map[string]any{"nodes": []map[string]any{
						{"name": "size:M"}, {"name": "wingman:hold"},
					}}},
				},
			}})
		default:
			t.Errorf("unexpected query %s", req.Query)
		}
	}))
	defer srv.Close()
	err := Linear{Endpoint: srv.URL + "/graphql", Tokens: fixedToken("tok"), Delegate: "agent-1",
		Client: srv.Client()}.HoldTicket(context.Background(), "FRG-18")
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) != 1 {
		t.Fatalf("updates = %v, want one label update", updates)
	}
	labels, _ := updates[0]["labels"].([]any)
	var names []string
	for _, label := range labels {
		names = append(names, label.(string))
	}
	if !slices.Equal(names, []string{"label-size", "label-hold"}) || updates[0]["id"] != "issue-uuid" {
		t.Fatalf("update = %v, want issue-uuid with both label ids", updates[0])
	}
}

func TestLinearHoldTicketLeavesATicketThatAlreadyHasTheHoldAlone(t *testing.T) {
	var updates int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(req.Query, "AddTicketLabel") {
			updates++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"issue": map[string]any{
				"id":   "issue-uuid",
				"team": map[string]any{"id": "team-1"},
				"labels": map[string]any{"nodes": []map[string]any{
					{"id": "label-hold", "name": "Wingman:HOLD"},
				}},
			},
		}})
	}))
	defer srv.Close()
	err := Linear{Endpoint: srv.URL + "/graphql", Tokens: fixedToken("tok"), Delegate: "agent-1",
		Client: srv.Client()}.HoldTicket(context.Background(), "FRG-18")
	if err != nil {
		t.Fatal(err)
	}
	if updates != 0 {
		t.Fatalf("updates = %d, want none for an already held ticket", updates)
	}
}

func TestLinearHoldTicketFailsWhenLinearDoesNotCarryTheHold(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(req.Query, "AddTicketLabel") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"issueUpdate": map[string]any{"success": false, "issue": map[string]any{"labels": map[string]any{"nodes": []any{}}}},
			}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"issue": map[string]any{
				"id":   "issue-uuid",
				"team": map[string]any{"id": "team-1"},
				"labels": map[string]any{"nodes": []map[string]any{
					{"id": "label-size", "name": "size:M"},
				}},
			},
			"issueLabels": map[string]any{"nodes": []map[string]any{
				{"id": "label-hold", "name": "wingman:hold", "team": map[string]any{"id": "team-1"}},
			}},
		}})
	}))
	defer srv.Close()
	err := Linear{Endpoint: srv.URL + "/graphql", Tokens: fixedToken("tok"), Delegate: "agent-1",
		Client: srv.Client()}.HoldTicket(context.Background(), "FRG-18")
	if err == nil {
		t.Fatal("HoldTicket succeeded, want an error when Linear reports no hold")
	}
}
