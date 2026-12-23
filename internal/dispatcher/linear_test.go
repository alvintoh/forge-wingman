package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/linear"
)

// linearServer answers the delegated query with the pages it is given, and
// records the variables each request carried.
func linearServer(t *testing.T, pages []map[string]any) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var seen []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/graphql"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding the request: %v", err)
		}
		if !strings.Contains(req.Query, "delegate: { id: { eq: $delegate } }") {
			t.Errorf("the query does not filter by delegate: %s", req.Query)
		}
		if !strings.Contains(req.Query, "$delegate: ID!") {
			t.Errorf("the query declares $delegate as something other than ID!, which Linear rejects for an id filter: %s", req.Query)
		}
		for _, field := range []string{" relations {", " inverseRelations {", " url\n", " state {"} {
			if !strings.Contains(req.Query, field) {
				t.Errorf("the query does not ask for%s: %s", field, req.Query)
			}
		}
		if got := r.Header.Get("Authorization"); got != "Bearer linear-token" {
			t.Errorf("Authorization = %q", got)
		}
		seen = append(seen, req.Variables)
		page := pages[0]
		if len(pages) > 1 {
			pages = pages[1:]
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(page); err != nil {
			t.Errorf("encoding the reply: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

// linearURL is where a Linear client of the test's own points.
func linearURL(srv *httptest.Server) string {
	return srv.URL + "/graphql"
}

func linearReply(viewer string, hasNext bool, cursor string, nodes ...map[string]any) map[string]any {
	return map[string]any{"data": map[string]any{
		"viewer": map[string]any{"id": viewer},
		"issues": map[string]any{
			"nodes":    nodes,
			"pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": cursor},
		},
	}}
}

func linearNode(id string, priority int, labels ...string) map[string]any {
	var names []map[string]any
	for _, l := range labels {
		names = append(names, map[string]any{"name": l})
	}
	return map[string]any{
		"identifier":  id,
		"url":         "https://linear.app/w/issue/" + id,
		"title":       "feat(dispatcher): poll Linear",
		"description": "Enqueue delegated tickets.",
		"priority":    priority,
		"labels":      map[string]any{"nodes": names},
	}
}

func TestLinearReadsEveryDelegatedPage(t *testing.T) {
	srv, seen := linearServer(t, []map[string]any{
		linearReply("agent-1", true, "cursor-1", linearNode("FRG-18", 2, "size:M")),
		linearReply("agent-1", false, "", linearNode("FRG-19", 0, "size:L")),
	})
	issues, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.Delegated(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 2 || issues[0].ID != "FRG-18" || issues[1].Priority != 0 {
		t.Fatalf("issues = %+v", issues)
	}
	if !slices.Equal(issues[0].Labels, []string{"size:M"}) || issues[0].Body == "" || issues[0].URL != "https://linear.app/w/issue/"+issues[0].ID {
		t.Fatalf("issue = %+v", issues[0])
	}
	if len(*seen) != 2 || (*seen)[0]["after"] != nil || (*seen)[1]["after"] != "cursor-1" {
		t.Fatalf("pages asked with %v", *seen)
	}
}

func TestLinearRefusesATokenReadingAsAnotherAgent(t *testing.T) {
	srv, _ := linearServer(t, []map[string]any{linearReply("agent-2", false, "")})
	_, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.Delegated(context.Background())
	if !errors.Is(err, ErrDelegateMismatch) {
		t.Fatalf("err = %v, want a delegate mismatch", err)
	}
}

func TestLinearReportsAQueryItCannotRun(t *testing.T) {
	for name, reply := range map[string]map[string]any{
		"errors beside the data":  {"errors": []map[string]any{{"message": "Invalid delegate id"}}},
		"a status that is not OK": nil,
		"a body that is not JSON": nil,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch name {
				case "a status that is not OK":
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, "unauthorized")
				case "a body that is not JSON":
					_, _ = io.WriteString(w, "<html>gateway</html>")
				default:
					_ = json.NewEncoder(w).Encode(reply)
				}
			}))
			defer srv.Close()
			_, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("t"), Delegate: "agent-1",
				Client: srv.Client()}.Delegated(context.Background())
			if err == nil || errors.Is(err, ErrDelegateMismatch) {
				t.Fatalf("err = %v, want the query's own failure", err)
			}
		})
	}
}

func TestLinearReadsBlockingRelationsInBothDirections(t *testing.T) {
	node := linearNode("run-a", 2, "size:M")
	node["relations"] = map[string]any{"nodes": []map[string]any{
		{"type": "blocks", "relatedIssue": map[string]any{"identifier": "run-x"}},
		{"type": "related", "relatedIssue": map[string]any{"identifier": "run-y"}},
	}}
	node["inverseRelations"] = map[string]any{"nodes": []map[string]any{
		{"type": "blocks", "issue": map[string]any{"identifier": "run-p"}},
		{"type": "duplicate", "issue": map[string]any{"identifier": "run-q"}},
	}}
	srv, _ := linearServer(t, []map[string]any{linearReply("agent-1", false, "", node, linearNode("run-b", 0, "size:L"))})
	issues, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.Delegated(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(issues[0].Blocks, []string{"run-x"}) || !slices.Equal(issues[0].BlockedBy, []string{"run-p"}) {
		t.Fatalf("issue = %+v, want only the blocking relations kept", issues[0])
	}
	if len(issues[1].Blocks) != 0 || len(issues[1].BlockedBy) != 0 {
		t.Fatalf("issue = %+v, want no relations for an issue with none", issues[1])
	}
}

// TestLinearReadsWhetherABlockerIsDone is AC1, AC2 and AC4: a blocked-by issue
// in any state but completed or canceled still holds the ticket, one in those
// two does not, and one whose state the reply did not carry counts as open.
func TestLinearReadsWhetherABlockerIsDone(t *testing.T) {
	node := linearNode("run-a", 2, "size:M")
	node["inverseRelations"] = map[string]any{"nodes": []map[string]any{
		{"type": "blocks", "issue": map[string]any{"identifier": "run-started", "state": map[string]any{"type": "started"}}},
		{"type": "blocks", "issue": map[string]any{"identifier": "run-completed", "state": map[string]any{"type": "completed"}}},
		{"type": "blocks", "issue": map[string]any{"identifier": "run-canceled", "state": map[string]any{"type": "canceled"}}},
		{"type": "blocks", "issue": map[string]any{"identifier": "run-unread"}},
	}}
	srv, _ := linearServer(t, []map[string]any{linearReply("agent-1", false, "", node)})
	issues, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.Delegated(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"run-started", "run-completed", "run-canceled", "run-unread"}
	if !slices.Equal(issues[0].BlockedBy, want) {
		t.Fatalf("BlockedBy = %v, want every blocking relation kept in %v", issues[0].BlockedBy, want)
	}
	wantOpen := []string{"run-started", "run-unread"}
	if !slices.Equal(issues[0].BlockedByOpen, wantOpen) {
		t.Fatalf("BlockedByOpen = %v, want %v", issues[0].BlockedByOpen, wantOpen)
	}
	if got := issues[0].BlockerStates; len(got) != 2 || got["run-started"] != "started" || got["run-unread"] != "" {
		t.Fatalf("BlockerStates = %v, want the state type of each open blocker", got)
	}
}

// queryServer answers each request with the next reply, recording every request's
// query, variables and token.
func queryServer(t *testing.T, replies ...map[string]any) (*httptest.Server, *[]queryCall) {
	t.Helper()
	var seen []queryCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding the request: %v", err)
		}
		seen = append(seen, queryCall{query: req.Query, variables: req.Variables, auth: r.Header.Get("Authorization")})
		reply := replies[0]
		if len(replies) > 1 {
			replies = replies[1:]
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			t.Errorf("encoding the reply: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

// queryCall is one request a Linear client made.
type queryCall struct {
	query     string
	variables map[string]any
	auth      string
}

// TestOnlyTheLinearClientHoldsTheDelegateMutation: no non-test source file of the
// package but the Linear client carries the GraphQL input that sets an issue's
// delegate, so a delegation goes through DelegateIssue, which only the owner's
// start request calls.
func TestOnlyTheLinearClientHoldsTheDelegateMutation(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "linear.go" {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "delegateId") {
				t.Errorf("%s sets a Linear delegate: %s", fset.Position(lit.Pos()), lit.Value)
			}
			return true
		})
	}
}

// TestPollWritesNothingToLinearWhenNothingIsClaimed: a poll with nothing to claim
// only reads the issues delegated to the agent.
func TestPollWritesNothingToLinearWhenNothingIsClaimed(t *testing.T) {
	srv, seen := queryServer(t, linearReply("agent-1", false, ""))
	source := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1", Client: srv.Client()}
	if _, err := Poll(context.Background(), pollDeps(source, &fakeQueue{}, &fakeWorkflow{}), buildConfig); err != nil {
		t.Fatal(err)
	}
	if len(*seen) == 0 {
		t.Fatal("the poll made no Linear request")
	}
	for _, call := range *seen {
		if strings.Contains(call.query, "mutation") || strings.Contains(call.query, "delegateId") {
			t.Errorf("the poll wrote to Linear: %s", call.query)
		}
	}
}

// fixedToken is a token that is never refreshed.
type fixedToken string

func (f fixedToken) Token(context.Context) (string, error) { return string(f), nil }

func (f fixedToken) Refresh(context.Context, string) (string, error) {
	return "", errors.New("a fixed token is not refreshed")
}

// mintServer mints minted-1, minted-2, … or, with fail set, refuses every mint.
func mintServer(t *testing.T, fail bool) (linear.Credentials, *int) {
	t.Helper()
	var mints int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mints++
		_, _ = fmt.Fprintf(w, `{"access_token":"minted-%d"}`, mints)
	}))
	t.Cleanup(srv.Close)
	return linear.Credentials{ClientID: "client-1", ClientSecret: "secret-1", TokenURL: srv.URL, HTTP: srv.Client()}, &mints
}

// gatedServer answers the pages in order, refusing with a 401 each request
// refuse picks by its index and token; it records every Authorization header.
func gatedServer(t *testing.T, refuse func(n int, token string) bool, pages ...map[string]any) (*httptest.Server, *[]string) {
	t.Helper()
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		sent = append(sent, auth)
		if refuse != nil && refuse(len(sent)-1, strings.TrimPrefix(auth, "Bearer ")) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"errors":[{"message":"Authentication required","extensions":{"code":"AUTHENTICATION_ERROR"}}]}`)
			return
		}
		page := pages[0]
		pages = pages[1:]
		_ = json.NewEncoder(w).Encode(page)
	}))
	t.Cleanup(srv.Close)
	return srv, &sent
}

func TestLinearMintsOncePerPollAndRefreshesARefusedTokenOnce(t *testing.T) {
	creds, mints := mintServer(t, false)
	expiresOnThirdPage := func(n int, token string) bool { return n >= 2 && token == "minted-1" }
	srv, sent := gatedServer(t, expiresOnThirdPage,
		linearReply("agent-1", true, "cursor-1", linearNode("ABC-1", 2, "size:M")),
		linearReply("agent-1", true, "cursor-2", linearNode("ABC-2", 2, "size:M")),
		linearReply("agent-1", false, "", linearNode("ABC-3", 2, "size:M")))
	l := Linear{Endpoint: srv.URL, Tokens: linear.NewPollSource(creds), Delegate: "agent-1", Client: srv.Client(), Page: 1}
	issues, err := l.Delegated(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := "Bearer minted-1,Bearer minted-1,Bearer minted-1,Bearer minted-2"
	if len(issues) != 3 || *mints != 2 || strings.Join(*sent, ",") != want {
		t.Fatalf("%d issues, %d mints, sent %v", len(issues), *mints, *sent)
	}
}

func TestPollAdmitsNothingWithoutAnAcceptedToken(t *testing.T) {
	page := func(cursor string) map[string]any {
		return linearReply("agent-1", cursor != "", cursor, linearNode("ABC-1", 2, "size:M", "repo:octo/scratch"))
	}
	for _, tc := range []struct {
		name      string
		failMint  bool
		refuse    func(n int, token string) bool
		wantMints int
		wantSent  int
	}{
		{name: "the mint fails", failMint: true},
		{name: "the refreshed token is refused too", refuse: func(int, string) bool { return true },
			wantMints: 2, wantSent: 2},
		{name: "a second refusal in the same poll", refuse: func(n int, token string) bool {
			return (n == 1 && token == "minted-1") || (n == 3 && token == "minted-2")
		}, wantMints: 2, wantSent: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creds, mints := mintServer(t, tc.failMint)
			srv, sent := gatedServer(t, tc.refuse, page("cursor-1"), page("cursor-2"), page("cursor-3"), page(""))
			source := Linear{Endpoint: srv.URL, Tokens: linear.NewPollSource(creds), Delegate: "agent-1",
				Client: srv.Client(), Page: 1}
			q := &fakeQueue{}
			w := &fakeWorkflow{}
			if _, err := Poll(context.Background(), pollDeps(source, q, w), buildConfig); err == nil {
				t.Fatal("polled without an accepted token")
			}
			if len(q.queued) != 0 || len(q.rejected) != 0 || len(w.claims) != 0 {
				t.Fatalf("queued %v, rejected %v, dispatched %v", q.queued, q.rejected, w.claims)
			}
			if *mints != tc.wantMints || len(*sent) != tc.wantSent {
				t.Fatalf("%d mints, %d queries", *mints, len(*sent))
			}
		})
	}
}

// ticketReply is one ticket as the state query's reply carries it: its own
// Linear id, the state it holds, the manual order a state change rewrites, and
// its team's own workflow states.
func ticketReply(uuid, stateID, stateName, stateType string, order float64, team ...map[string]any) map[string]any {
	issue := map[string]any{
		"id":        uuid,
		"state":     map[string]any{"id": stateID, "name": stateName, "type": stateType},
		"sortOrder": order,
		"team":      map[string]any{"states": map[string]any{"nodes": team}},
	}
	return map[string]any{"data": map[string]any{"issue": issue}}
}

// stateNode is one workflow state of a ticket's team.
func stateNode(id, name, kind string) map[string]any {
	return map[string]any{"id": id, "name": name, "type": kind}
}

// setStateReply is what the move's mutation answers: the state the ticket reads
// back as, and the order it reads back at.
func setStateReply(success bool, stateID string, order float64) map[string]any {
	issue := map[string]any{"state": map[string]any{"id": stateID}, "sortOrder": order}
	return map[string]any{"data": map[string]any{"issueUpdate": map[string]any{"success": success, "issue": issue}}}
}

// teamStates is a team's workflow as the ticket reply carries it: In Review is a
// started state beside In Progress, so a move has to tell them apart by name.
func teamStates() []map[string]any {
	return []map[string]any{
		stateNode("state-backlog", "Backlog", "backlog"),
		stateNode("state-todo", "Todo", "unstarted"),
		stateNode("state-progress", "In Progress", "started"),
		stateNode("state-review", "In Review", "started"),
		stateNode("state-done", "Done", "completed"),
		stateNode("state-canceled", "Canceled", "canceled"),
	}
}

// TestLinearStartTicketMovesAnUnstartedTicketToItsTeamsInProgressState: the
// state id is resolved from the ticket's own team, never carried as a constant,
// and the manual order a state change rewrites is written with the move and read
// back.
func TestLinearStartTicketMovesAnUnstartedTicketToItsTeamsInProgressState(t *testing.T) {
	srv, seen := queryServer(t,
		ticketReply("uuid-18", "state-todo", "Todo", "unstarted", 12.5, teamStates()...),
		setStateReply(true, "state-progress", 12.5))
	prior, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.StartTicket(context.Background(), "FRG-18")
	if err != nil {
		t.Fatal(err)
	}
	if prior != "state-todo" {
		t.Fatalf("prior = %q, want the state the ticket held before the move", prior)
	}
	if len(*seen) != 2 {
		t.Fatalf("requests = %+v, want the read and the move", *seen)
	}
	for _, field := range []string{"team {", "states {", "sortOrder"} {
		if !strings.Contains((*seen)[0].query, field) {
			t.Errorf("the state query does not ask for %s: %s", field, (*seen)[0].query)
		}
	}
	if got := (*seen)[1].variables; got["id"] != "uuid-18" || got["state"] != "state-progress" || got["order"] != 12.5 {
		t.Fatalf("variables = %v, want the ticket's own id, its team's In Progress state and its order", got)
	}
	for _, field := range []string{"stateId: $state", "sortOrder: $order", "$order: Float!"} {
		if !strings.Contains((*seen)[1].query, field) {
			t.Errorf("the move does not carry %s: %s", field, (*seen)[1].query)
		}
	}
}

// TestLinearStartTicketLeavesATicketThatIsNotUnstartedAlone: In Review is a
// started state beside In Progress, and a ticket holding one — or a finished or
// canceled one — is not touched.
func TestLinearStartTicketLeavesATicketThatIsNotUnstartedAlone(t *testing.T) {
	for name, held := range map[string]struct{ id, stateName, kind string }{
		"in progress": {"state-progress", "In Progress", "started"},
		"in review":   {"state-review", "In Review", "started"},
		"done":        {"state-done", "Done", "completed"},
		"canceled":    {"state-canceled", "Canceled", "canceled"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, seen := queryServer(t, ticketReply("uuid-18", held.id, held.stateName, held.kind, 1, teamStates()...))
			prior, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
				Client: srv.Client()}.StartTicket(context.Background(), "FRG-18")
			if err != nil {
				t.Fatal(err)
			}
			if prior != "" {
				t.Fatalf("prior = %q, want no state reported for a ticket the claim did not move", prior)
			}
			if len(*seen) != 1 {
				t.Fatalf("requests = %+v, want the read alone", *seen)
			}
		})
	}
}

// TestLinearStartTicketReportsAMoveLinearDidNotTake: a reply reading the ticket
// back anywhere but where it was put — or at another order — is not a move the
// dispatcher may count as made.
func TestLinearStartTicketReportsAMoveLinearDidNotTake(t *testing.T) {
	for name, reply := range map[string]map[string]any{
		"the move was refused":   setStateReply(false, "state-progress", 12.5),
		"the state is unchanged": setStateReply(true, "state-todo", 12.5),
		"the order moved":        setStateReply(true, "state-progress", 99),
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := queryServer(t,
				ticketReply("uuid-18", "state-todo", "Todo", "unstarted", 12.5, teamStates()...), reply)
			prior, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
				Client: srv.Client()}.StartTicket(context.Background(), "FRG-18")
			if err == nil || prior != "" {
				t.Fatalf("prior = %q, err = %v, want the move Linear did not take reported", prior, err)
			}
		})
	}
}

// TestLinearRestoreTicketPutsAStartedTicketBackWhereItWas: the restore writes the
// state the claim recorded, with the order the ticket holds now.
func TestLinearRestoreTicketPutsAStartedTicketBackWhereItWas(t *testing.T) {
	srv, seen := queryServer(t,
		ticketReply("uuid-18", "state-progress", "In Progress", "started", 3, teamStates()...),
		setStateReply(true, "state-todo", 3))
	err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.RestoreTicket(context.Background(), "FRG-18", "state-todo")
	if err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 2 {
		t.Fatalf("requests = %+v, want the read and the move", *seen)
	}
	if got := (*seen)[1].variables; got["state"] != "state-todo" || got["order"] != 3.0 {
		t.Fatalf("variables = %v, want the recorded state at the order the ticket holds", got)
	}
}

// TestLinearRestoreTicketLeavesATicketThatMovedOnAlone: a ticket Linear's own
// pull-request automation took to In Review, or the owner moved by hand, is not
// dragged back to where the claim found it.
func TestLinearRestoreTicketLeavesATicketThatMovedOnAlone(t *testing.T) {
	srv, seen := queryServer(t, ticketReply("uuid-18", "state-review", "In Review", "started", 3, teamStates()...))
	err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.RestoreTicket(context.Background(), "FRG-18", "state-todo")
	if err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 1 {
		t.Fatalf("requests = %+v, want the read alone", *seen)
	}
}

// TestLinearRestoreTicketWritesNothingWithNoStateToPutBack: a claim that moved
// nothing has nothing to undo, so no request is made at all.
func TestLinearRestoreTicketWritesNothingWithNoStateToPutBack(t *testing.T) {
	srv, seen := queryServer(t)
	client := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Client: srv.Client()}
	if err := client.RestoreTicket(context.Background(), "FRG-18", ""); err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 0 {
		t.Fatalf("requests = %+v, want nothing written for a claim that moved nothing", *seen)
	}
}

// ticketStatesReply is one state read's reply: the viewer that proves which
// agent the token reads as, and each aliased ticket's state.
func ticketStatesReply(viewer string, nodes ...any) map[string]any {
	data := map[string]any{"viewer": map[string]any{"id": viewer}}
	for i, node := range nodes {
		data[ticketStateAlias(i)] = node
	}
	return map[string]any{"data": data}
}

// ticketStateNode is one ticket as a state read carries it.
func ticketStateNode(stateType string) map[string]any {
	return map[string]any{"state": map[string]any{"type": stateType}}
}

// TestLinearReadsEachWaitingTicketsStateType: the read asks for every ticket in
// one query, one aliased field each, and reports the types it read — a ticket
// the reply carried as null, and one it left out, both absent from the result.
func TestLinearReadsEachWaitingTicketsStateType(t *testing.T) {
	data := map[string]any{"viewer": map[string]any{"id": "agent-1"}}
	data[ticketStateAlias(0)] = ticketStateNode(stateTypeCompleted)
	data[ticketStateAlias(1)] = ticketStateNode("started")
	data[ticketStateAlias(2)] = nil
	srv, seen := queryServer(t, map[string]any{"data": data})
	types, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1", "FRG-2", "FRG-3", "FRG-4"})
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 2 || types["FRG-1"].StateType != stateTypeCompleted || types["FRG-2"].StateType != "started" {
		t.Fatalf("types = %v, want the two tickets Linear carried", types)
	}
	if len(*seen) != 1 {
		t.Fatalf("requests = %+v, want one read for one batch", *seen)
	}
	call := (*seen)[0]
	for _, field := range []string{"$id0: String!", "$id3: String!", "viewer {", "s0: issue(id: $id0)", "s3: issue(id: $id3)", "delegate {"} {
		if !strings.Contains(call.query, field) {
			t.Errorf("the query does not carry %q: %s", field, call.query)
		}
	}
	if call.variables["id0"] != "FRG-1" || call.variables["id3"] != "FRG-4" {
		t.Fatalf("variables = %v, want each ticket named by its own", call.variables)
	}
}

// TestLinearReadsEachTicketsDelegateAgainstTheConfiguredAgent: the state read
// reports a ticket delegated to the configured agent as delegated, and one
// delegated to another agent or nobody as undelegated.
func TestLinearReadsEachTicketsDelegateAgainstTheConfiguredAgent(t *testing.T) {
	data := map[string]any{"viewer": map[string]any{"id": "agent-1"}}
	data[ticketStateAlias(0)] = map[string]any{
		"state":    map[string]any{"type": "started"},
		"delegate": map[string]any{"id": "agent-1"},
	}
	data[ticketStateAlias(1)] = map[string]any{
		"state":    map[string]any{"type": "started"},
		"delegate": map[string]any{"id": "agent-2"},
	}
	data[ticketStateAlias(2)] = map[string]any{
		"state":    map[string]any{"type": "started"},
		"delegate": nil,
	}
	srv, _ := queryServer(t, map[string]any{"data": data})
	states, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1", "FRG-2", "FRG-3"})
	if err != nil {
		t.Fatal(err)
	}
	if !states["FRG-1"].Delegated {
		t.Errorf("FRG-1 delegated = %v, want the configured agent's ticket delegated", states["FRG-1"].Delegated)
	}
	if states["FRG-2"].Delegated || states["FRG-3"].Delegated {
		t.Errorf("states = %v, want another agent's and neither agent's ticket undelegated", states)
	}
}

// TestTicketStatesQueryNamesStateAndDelegateForEachTicket: one batch asks
// Linear for each ticket's state and delegate in a single exact query.
func TestTicketStatesQueryNamesStateAndDelegateForEachTicket(t *testing.T) {
	query, vars := ticketStatesQuery([]string{"FRG-1", "FRG-2"})
	want := `query TicketStates($id0: String!, $id1: String!) {
  viewer {
    id
  }
  s0: issue(id: $id0) {
    state {
      type
    }
    delegate {
      id
    }
  }
  s1: issue(id: $id1) {
    state {
      type
    }
    delegate {
      id
    }
  }
}`
	if query != want {
		t.Fatalf("query =\n%s\nwant\n%s", query, want)
	}
	if vars["id0"] != "FRG-1" || vars["id1"] != "FRG-2" {
		t.Fatalf("variables = %v, want each ticket named by its own", vars)
	}
}

// TestLinearReadsNoTicketsAsAnEmptyResult: an empty or nil ticket list asks
// Linear nothing and reports no ticket states.
func TestLinearReadsNoTicketsAsAnEmptyResult(t *testing.T) {
	srv, seen := queryServer(t)
	client := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1", Client: srv.Client()}
	for name, tickets := range map[string][]string{"nil": nil, "empty": []string{}} {
		t.Run(name, func(t *testing.T) {
			states, err := client.TicketStateTypes(context.Background(), tickets)
			if err != nil || len(states) != 0 {
				t.Fatalf("states = %v, %v, want an empty result", states, err)
			}
		})
	}
	if len(*seen) != 0 {
		t.Fatalf("requests = %+v, want no read for no tickets", *seen)
	}
}

// TestLinearReadsTicketStatesInBatches: a queue longer than one batch costs one
// read per batch, and every batch's types are reported.
func TestLinearReadsTicketStatesInBatches(t *testing.T) {
	tickets := make([]string, ticketStatesBatch+1)
	for i := range tickets {
		tickets[i] = fmt.Sprintf("FRG-%d", i+1)
	}
	nodes := make([]any, ticketStatesBatch)
	for i := range nodes {
		nodes[i] = ticketStateNode("started")
	}
	last := ticketStateNode(stateTypeCanceled)
	last["delegate"] = map[string]any{"id": "agent-1"}
	srv, seen := queryServer(t, ticketStatesReply("agent-1", nodes...), ticketStatesReply("agent-1", last))
	types, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), tickets)
	if err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 2 {
		t.Fatalf("requests = %d, want one read per batch of %d", len(*seen), ticketStatesBatch)
	}
	if len(types) != len(tickets) ||
		types[tickets[len(tickets)-1]] != (TicketState{StateType: stateTypeCanceled, Delegated: true}) {
		t.Fatalf("types = %v, want every batch's state types and delegates", types)
	}
}

// TestLinearReportsNoTicketStatesWhenALaterBatchFails: the first batch's reply
// is not reported alone, since a caller withdraws runs by what it is handed.
func TestLinearReportsNoTicketStatesWhenALaterBatchFails(t *testing.T) {
	tickets := make([]string, ticketStatesBatch+1)
	nodes := make([]any, ticketStatesBatch)
	for i := range tickets {
		tickets[i] = fmt.Sprintf("FRG-%d", i+1)
	}
	for i := range nodes {
		nodes[i] = ticketStateNode("started")
	}
	srv, _ := queryServer(t, ticketStatesReply("agent-1", nodes...),
		map[string]any{"errors": []map[string]any{{"message": "rate limited"}}})
	states, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), tickets)
	if err == nil || states != nil {
		t.Fatalf("states = %v, err = %v, want the read refused whole", states, err)
	}
}

// TestLinearRefusesTicketStatesForABlankDelegate: with no agent configured every
// ticket would read as undelegated, so the read is refused instead.
func TestLinearRefusesTicketStatesForABlankDelegate(t *testing.T) {
	srv, _ := queryServer(t, ticketStatesReply("agent-1", ticketStateNode("started")))
	states, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"),
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1"})
	if !errors.Is(err, ErrDelegateMismatch) || states != nil {
		t.Fatalf("states = %v, err = %v, want the read refused", states, err)
	}
}

// TestLinearLeavesOutATicketWhoseDelegateWasNotFound: an error under a ticket's
// own field leaves its delegate null beside a real state, which is an unread
// delegate and not an undelegated ticket.
func TestLinearLeavesOutATicketWhoseDelegateWasNotFound(t *testing.T) {
	srv, _ := queryServer(t, map[string]any{
		"data": map[string]any{
			"viewer": map[string]any{"id": "agent-1"},
			"s0":     map[string]any{"state": map[string]any{"type": "started"}, "delegate": nil},
			"s1":     ticketStateNode("started"),
		},
		"errors": []map[string]any{ticketNotFound("s0", "delegate")},
	})
	states, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1", "FRG-2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, read := states["FRG-1"]; read || len(states) != 1 {
		t.Fatalf("states = %v, want only the ticket no error named", states)
	}
}

func TestLinearRefusesTicketStatesFromATokenReadingAsAnotherAgent(t *testing.T) {
	srv, _ := queryServer(t, ticketStatesReply("agent-2", ticketStateNode(stateTypeCompleted)))
	types, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1"})
	if !errors.Is(err, ErrDelegateMismatch) || types != nil {
		t.Fatalf("types = %v, err = %v, want the read refused whole", types, err)
	}
}

// TestLinearRefusesTicketStatesWithoutAViewer: a reply that carries no viewer
// proves nothing about which agent read it, so the whole read is refused rather
// than reported as every waiting run's state.
func TestLinearRefusesTicketStatesWithoutAViewer(t *testing.T) {
	srv, _ := queryServer(t, map[string]any{"data": map[string]any{}})
	types, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1"})
	if err == nil || types != nil || !strings.Contains(err.Error(), "carried no viewer") {
		t.Fatalf("types = %v, err = %v, want the reply without a viewer refused", types, err)
	}
}

// TestLinearRefusesTicketStatesFromARequestThatFailed: the failure Linear
// answered with is reported as that failure, never as the reply shape a request
// that never arrived leaves behind.
func TestLinearRefusesTicketStatesFromARequestThatFailed(t *testing.T) {
	srv, _ := queryServer(t, map[string]any{"errors": []map[string]any{{"message": "rate limited"}}})
	types, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1"})
	if err == nil || types != nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("types = %v, err = %v, want the failed read reported as Linear's own refusal", types, err)
	}
	if strings.Contains(err.Error(), "no viewer") {
		t.Fatalf("err = %v, want the request's failure, not the reply's missing viewer", err)
	}
}

// ticketNotFound is the error Linear answers beside the data when an aliased
// issue field names a ticket that does not exist, as observed live.
func ticketNotFound(path ...any) map[string]any {
	return map[string]any{
		"message":    "Entity not found: Issue",
		"path":       path,
		"extensions": map[string]any{"code": "INPUT_ERROR"},
	}
}

// TestLinearReadsTheOtherTicketsBesideOneNotFound: a deleted ticket leaves only
// itself absent, so one such ticket cannot stop every other run's withdrawal.
func TestLinearReadsTheOtherTicketsBesideOneNotFound(t *testing.T) {
	srv, _ := queryServer(t, map[string]any{
		"data": map[string]any{
			"viewer": map[string]any{"id": "agent-1"},
			"s0":     ticketStateNode(stateTypeCompleted),
			"s1":     nil,
		},
		"errors": []map[string]any{ticketNotFound("s1")},
	})
	types, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-313", "FRG-99999"})
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 1 || types["FRG-313"].StateType != stateTypeCompleted {
		t.Fatalf("types = %v, want the found ticket alone", types)
	}
}

// TestLinearRefusesTicketStatesBesideAnErrorNotNamingATicket: a not-found error
// that names no ticket alias, or any other error beside one that does, fails
// the read whole.
func TestLinearRefusesTicketStatesBesideAnErrorNotNamingATicket(t *testing.T) {
	for name, errs := range map[string][]map[string]any{
		"no path":       {ticketNotFound()},
		"not an alias":  {ticketNotFound("viewer")},
		"another error": {ticketNotFound("s1"), {"message": "rate limited", "path": []any{"s0"}}},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := queryServer(t, map[string]any{
				"data":   map[string]any{"viewer": map[string]any{"id": "agent-1"}, "s0": ticketStateNode(stateTypeCompleted), "s1": nil},
				"errors": errs,
			})
			types, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
				Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1", "FRG-2"})
			if err == nil || types != nil {
				t.Fatalf("types = %v, err = %v, want the read refused whole", types, err)
			}
		})
	}
}

// TestLinearRefusesATicketStateNodeItCannotRead: one aliased field of the wrong
// shape fails the read whole, so a ticket whose state could not be read never
// reads as one whose state is not closed.
func TestLinearRefusesATicketStateNodeItCannotRead(t *testing.T) {
	srv, _ := queryServer(t, map[string]any{"data": map[string]any{
		"viewer": map[string]any{"id": "agent-1"},
		"s0":     7,
	}})
	types, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.TicketStateTypes(context.Background(), []string{"FRG-1"})
	if err == nil || types != nil || !strings.Contains(err.Error(), "reading the state of FRG-1") {
		t.Fatalf("types = %v, err = %v, want the unreadable node refused whole", types, err)
	}
}

// projectNamesReply is one page of the projects' names as the project names
// query reads them.
func projectNamesReply(viewer string, hasNext bool, cursor string, nodes ...map[string]any) map[string]any {
	return map[string]any{"data": map[string]any{
		"viewer": map[string]any{"id": viewer},
		"projects": map[string]any{
			"nodes":    nodes,
			"pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": cursor},
		},
	}}
}

// TestLinearReadsEveryProjectNamePage: the record offers every project the token
// reads, and carries the names alone — a reply's other fields are dropped.
func TestLinearReadsEveryProjectNamePage(t *testing.T) {
	srv, seen := queryServer(t,
		projectNamesReply("agent-1", true, "cursor-1", map[string]any{"name": "Forge", "id": "project-1", "description": "ignored"}),
		projectNamesReply("agent-1", false, "", map[string]any{"name": "Atlas", "state": "started"}),
	)
	names, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.ProjectNames(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"Forge", "Atlas"}) {
		t.Fatalf("names = %v, want every page's names and nothing else the reply carried", names)
	}
	if len(*seen) != 2 || (*seen)[0].variables["after"] != nil || (*seen)[1].variables["after"] != "cursor-1" {
		t.Fatalf("pages asked with %+v", *seen)
	}
	for _, call := range *seen {
		if !strings.Contains(call.query, "projects(first: $first, after: $after)") {
			t.Errorf("the query does not page the projects: %s", call.query)
		}
		if !strings.Contains(call.query, "nodes {\n      name\n    }") {
			t.Errorf("the query asks for a field other than the project's name: %s", call.query)
		}
	}
}

func TestLinearRefusesProjectNamesFromATokenReadingAsAnotherAgent(t *testing.T) {
	srv, _ := queryServer(t, projectNamesReply("agent-2", false, "", map[string]any{"name": "Forge"}))
	_, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.ProjectNames(context.Background())
	if !errors.Is(err, ErrDelegateMismatch) {
		t.Fatalf("err = %v, want a delegate mismatch", err)
	}
}

// TestLinearRefusesProjectNamesFromAPageItCouldNotRead: a page that fails fails
// the read whole, so a partial set is never recorded over a whole one.
func TestLinearRefusesProjectNamesFromAPageItCouldNotRead(t *testing.T) {
	srv, _ := queryServer(t,
		projectNamesReply("agent-1", true, "cursor-1", map[string]any{"name": "Forge"}),
		map[string]any{"errors": []map[string]any{{"message": "rate limited"}}},
	)
	names, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.ProjectNames(context.Background())
	if err == nil || names != nil {
		t.Fatalf("names = %v, err = %v, want the partial read refused whole", names, err)
	}
}

// TestLinearReportsAProjectNamePageItCouldNotRequest: a page whose request fails
// is reported as that failure, never as another agent's token, which a reply
// that never arrived cannot show.
func TestLinearReportsAProjectNamePageItCouldNotRequest(t *testing.T) {
	srv, _ := queryServer(t, map[string]any{"errors": []map[string]any{{"message": "rate limited"}}})
	names, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.ProjectNames(context.Background())
	if err == nil || names != nil {
		t.Fatalf("names = %v, err = %v, want the read refused whole", names, err)
	}
	if errors.Is(err, ErrDelegateMismatch) {
		t.Fatalf("err = %v, want the page's own failure, not a delegate mismatch", err)
	}
}

// archivedNode is one archived ticket as the open-archived query answers it.
func archivedNode(uuid, id, archivedAt, stateType string, team ...map[string]any) map[string]any {
	return map[string]any{
		"id": uuid, "identifier": id, "archivedAt": archivedAt,
		"state":   map[string]any{"type": stateType},
		"project": map[string]any{"name": "Roadmap"},
		"team":    map[string]any{"states": map[string]any{"nodes": team}},
	}
}

func archivedReply(viewer string, hasNext bool, cursor string, nodes ...map[string]any) map[string]any {
	return map[string]any{"data": map[string]any{
		"viewer": map[string]any{"id": viewer},
		"issues": map[string]any{
			"nodes":    nodes,
			"pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": cursor},
		},
	}}
}

func TestLinearOpenArchivedReadsEveryPageAndKeepsOnlyOpenArchivedTickets(t *testing.T) {
	srv, seen := queryServer(t,
		archivedReply("agent-1", true, "c1",
			archivedNode("uuid-52", "FRG-52", "2026-11-04T03:16:22Z", "backlog", teamStates()...),
			archivedNode("uuid-60", "FRG-60", "2026-11-04T03:16:22Z", "completed", teamStates()...)),
		archivedReply("agent-1", false, "",
			archivedNode("uuid-61", "FRG-61", "", "backlog", teamStates()...),
			archivedNode("uuid-62", "FRG-62", "2026-11-04T03:16:22Z", "duplicate", teamStates()...),
			archivedNode("uuid-63", "FRG-63", "2026-11-04T03:16:22Z", "canceled", teamStates()...),
			archivedNode("uuid-79", "FRG-79", "2026-11-04T03:16:22Z", "started")))
	got, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.OpenArchived(context.Background(), []string{"Roadmap"})
	if err != nil {
		t.Fatal(err)
	}
	want := []ArchivedTicket{
		{IssueID: "uuid-52", ID: "FRG-52", Project: "Roadmap", CanceledState: "state-canceled"},
		{IssueID: "uuid-79", ID: "FRG-79", Project: "Roadmap"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("tickets = %+v, want %+v", got, want)
	}
	if len(*seen) != 2 || (*seen)[1].variables["after"] != "c1" {
		t.Fatalf("requests = %+v, want two pages, the second after c1", *seen)
	}
	q := (*seen)[0].query
	for _, field := range []string{"includeArchived: true", "projectMilestone: { null: false }",
		"archivedAt: { null: false }", `nin: ["completed", "canceled", "duplicate"]`, "project: { name: { in: $projects } }"} {
		if !strings.Contains(q, field) {
			t.Errorf("the query does not carry %s: %s", field, q)
		}
	}
	if p, _ := (*seen)[0].variables["projects"].([]any); len(p) != 1 || p[0] != "Roadmap" {
		t.Errorf("projects = %v, want [Roadmap]", (*seen)[0].variables["projects"])
	}
}

func TestLinearOpenArchivedRefusesATokenReadingAsAnotherAgent(t *testing.T) {
	srv, _ := queryServer(t, archivedReply("agent-2", false, ""))
	if _, err := (Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}).OpenArchived(context.Background(), []string{"Roadmap"}); err == nil {
		t.Fatal("want a token reading as another agent refused")
	}
}

func cancelReply(success bool, stateID string, milestone any) map[string]any {
	issue := map[string]any{"state": map[string]any{"id": stateID}, "projectMilestone": milestone}
	return map[string]any{"data": map[string]any{"issueUpdate": map[string]any{"success": success, "issue": issue}}}
}

func TestLinearCancelArchivedCancelsAndTakesTheTicketOutOfItsMilestone(t *testing.T) {
	srv, seen := queryServer(t, cancelReply(true, "state-canceled", nil))
	err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.CancelArchived(context.Background(),
		ArchivedTicket{IssueID: "uuid-52", ID: "FRG-52", CanceledState: "state-canceled"})
	if err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 1 {
		t.Fatalf("requests = %+v, want the one update", *seen)
	}
	if v := (*seen)[0].variables; v["id"] != "uuid-52" || v["state"] != "state-canceled" {
		t.Fatalf("variables = %v, want the ticket's own id and its team's canceled state", v)
	}
	for _, field := range []string{"stateId: $state", "projectMilestoneId: null"} {
		if !strings.Contains((*seen)[0].query, field) {
			t.Errorf("the update does not carry %s: %s", field, (*seen)[0].query)
		}
	}
}

func TestLinearCancelArchivedReportsAnUpdateLinearDidNotTake(t *testing.T) {
	for name, reply := range map[string]map[string]any{
		"refused":            cancelReply(false, "state-canceled", nil),
		"another state":      cancelReply(true, "state-todo", nil),
		"still in milestone": cancelReply(true, "state-canceled", map[string]any{"id": "m-1"}),
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := queryServer(t, reply)
			err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
				Client: srv.Client()}.CancelArchived(context.Background(),
				ArchivedTicket{IssueID: "uuid-52", ID: "FRG-52", CanceledState: "state-canceled"})
			if err == nil {
				t.Fatal("want the update Linear did not take reported")
			}
		})
	}
}

func TestLinearCancelArchivedSendsNothingWithoutACanceledState(t *testing.T) {
	srv, seen := queryServer(t, cancelReply(true, "", nil))
	err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.CancelArchived(context.Background(), ArchivedTicket{IssueID: "uuid-79", ID: "FRG-79"})
	if err == nil || len(*seen) != 0 {
		t.Fatalf("err = %v, requests = %d, want a refusal with nothing sent", err, len(*seen))
	}
}

func TestLinearOpenArchivedPrefersTheStateNamedCanceled(t *testing.T) {
	team := []map[string]any{
		stateNode("state-wont", "Won't do", "canceled"),
		stateNode("state-canceled", "Canceled", "canceled"),
	}
	srv, _ := queryServer(t, archivedReply("agent-1", false, "",
		archivedNode("uuid-52", "FRG-52", "2026-11-04T03:16:22Z", "backlog", team...)))
	got, err := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}.OpenArchived(context.Background(), []string{"Roadmap"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].CanceledState != "state-canceled" {
		t.Fatalf("tickets = %+v, want the state named Canceled", got)
	}
}

func TestLinearOpenArchivedRefusesAnotherPageWithoutACursor(t *testing.T) {
	srv, seen := queryServer(t, archivedReply("agent-1", true, ""))
	if _, err := (Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1",
		Client: srv.Client()}).OpenArchived(context.Background(), []string{"Roadmap"}); err == nil || len(*seen) != 1 {
		t.Fatalf("err = %v, requests = %d, want one read then a refusal", err, len(*seen))
	}
}
