package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/linear"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// linearServer answers every request with reply and keeps the last request body.
func linearServer(t *testing.T, status int, reply string) (*httptest.Server, *map[string]any) {
	t.Helper()
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token-1" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestAcknowledgePostsAThought(t *testing.T) {
	srv, got := linearServer(t, 200, `{"data":{"agentActivityCreate":{"success":true}}}`)
	l := Linear{Endpoint: srv.URL, Tokens: heldToken("token-1")}
	if err := l.Acknowledge(context.Background(), "session-1"); err != nil {
		t.Fatal(err)
	}
	input := (*got)["variables"].(map[string]any)["input"].(map[string]any)
	content := input["content"].(map[string]any)
	if input["agentSessionId"] != "session-1" || content["type"] != "thought" {
		t.Errorf("input = %v", input)
	}
}

func TestTellPostsAThoughtWithTheBody(t *testing.T) {
	srv, got := linearServer(t, 200, `{"data":{"agentActivityCreate":{"success":true}}}`)
	l := Linear{Endpoint: srv.URL, Tokens: heldToken("token-1")}
	body := "Build held: waiting for its cash ceiling to reset."
	if err := l.Tell(context.Background(), "session-1", body); err != nil {
		t.Fatal(err)
	}
	input := (*got)["variables"].(map[string]any)["input"].(map[string]any)
	content := input["content"].(map[string]any)
	if input["agentSessionId"] != "session-1" || content["type"] != "thought" || content["body"] != body {
		t.Errorf("input = %v", input)
	}
}

// linearFailures are the refusal replies a Linear activity post can meet.
var linearFailures = []struct {
	name, reply string
	status      int
	// detail is a fragment beyond the session the failure must carry.
	detail string
}{
	{"no success", `{"data":{"agentActivityCreate":{"success":false}}}`, 200, "Linear reported no success"},
	{"graphql error beside data", `{"data":{"agentActivityCreate":{"success":true}},"errors":[{"message":"session not found"}]}`, 200, ""},
	{"http error", `{}`, 500, ""},
}

// assertLinearFailure asserts err names the session and the failure.
func assertLinearFailure(t *testing.T, err error, want, detail string) {
	t.Helper()
	if err == nil {
		t.Fatal("posted")
	}
	if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("err = %v, want it to name %q and %q", err, want, detail)
	}
}

func TestLinearFailures(t *testing.T) {
	for _, tc := range linearFailures {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := linearServer(t, tc.status, tc.reply)
			err := (Linear{Endpoint: srv.URL, Tokens: heldToken("token-1")}).Acknowledge(context.Background(), "session-1")
			assertLinearFailure(t, err, "acknowledging session session-1", tc.detail)
		})
	}
}

// TestTellFailures mirrors Acknowledge's, so a broken telling-session wrap is
// caught.
func TestTellFailures(t *testing.T) {
	for _, tc := range linearFailures {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := linearServer(t, tc.status, tc.reply)
			err := (Linear{Endpoint: srv.URL, Tokens: heldToken("token-1")}).Tell(context.Background(), "session-1", "Build held.")
			assertLinearFailure(t, err, "telling session session-1", tc.detail)
		})
	}
}

// heldToken is a token that is never refreshed.
type heldToken string

func (h heldToken) Token(context.Context) (string, error) { return string(h), nil }

func (h heldToken) Refresh(context.Context, string) (string, error) {
	return "", errors.New("a held token is not refreshed")
}

func TestAcknowledgeRetriesWithAReMintedToken(t *testing.T) {
	var mints int
	mint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mints++
		_, _ = fmt.Fprintf(w, `{"access_token":"token-%d"}`, mints)
	}))
	t.Cleanup(mint.Close)
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer token-2" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"errors":[{"message":"unauthorized"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"agentActivityCreate":{"success":true}}}`)
	}))
	t.Cleanup(srv.Close)
	tokens := linear.NewCachedSource(linear.Credentials{ClientID: "client-1", ClientSecret: "secret-1",
		TokenURL: mint.URL, HTTP: mint.Client()}, func() time.Time { return receivedAt })
	if err := (Linear{Endpoint: srv.URL, Tokens: tokens}).Acknowledge(context.Background(), "session-1"); err != nil {
		t.Fatal(err)
	}
	if mints != 2 || strings.Join(sent, ",") != "Bearer token-1,Bearer token-2" {
		t.Fatalf("%d mints, tokens sent %v", mints, sent)
	}
}

// wakeLog counts the wake requests a Job records, failing them with err, and
// keeps how long the last one was given.
type wakeLog struct {
	n      int
	err    error
	budget time.Duration
}

func (w *wakeLog) RequestWake(ctx context.Context) error {
	w.n++
	w.budget = -1
	if deadline, ok := ctx.Deadline(); ok {
		w.budget = time.Until(deadline)
	}
	return w.err
}

// wakeServer counts the run requests it answers with status.
func wakeServer(t *testing.T, status int) (*httptest.Server, *int) {
	t.Helper()
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// TestWakeStartsTheExecutionItCouldNotRecord is a Firestore blip on the wake
// record: the execution still starts, since it may still poll, and the error
// says the wake was not recorded so a caller that can retry does.
func TestWakeStartsTheExecutionItCouldNotRecord(t *testing.T) {
	for name, requests := range map[string]WakeRequester{
		"no store":      nil,
		"a write fails": &wakeLog{err: errors.New("unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			srv, calls := wakeServer(t, http.StatusOK)
			err := Job{RunURI: srv.URL + "/v2/jobs/d:run", Client: srv.Client(), Requests: requests}.Wake(context.Background())
			if !errors.Is(err, ErrWakeNotRecorded) || *calls != 1 {
				t.Fatalf("err = %v after %d run requests, want ErrWakeNotRecorded and one sent", err, *calls)
			}
		})
	}
}

// TestWakeDoesNotCallAFailedStartUnrecorded keeps ErrWakeNotRecorded to a wake
// whose execution did start, so no caller takes a failed start for one.
func TestWakeDoesNotCallAFailedStartUnrecorded(t *testing.T) {
	srv, _ := wakeServer(t, http.StatusForbidden)
	err := Job{RunURI: srv.URL + "/v2/jobs/d:run", Client: srv.Client(), Requests: &wakeLog{err: errors.New("unavailable")}}.Wake(context.Background())
	if err == nil || errors.Is(err, ErrWakeNotRecorded) {
		t.Fatalf("err = %v, want the start's failure and not ErrWakeNotRecorded", err)
	}
}

// TestWakeRecordsOnItsOwnShortDeadline keeps the record and the run request
// inside the webhook's 2s call deadline.
func TestWakeRecordsOnItsOwnShortDeadline(t *testing.T) {
	srv, _ := wakeServer(t, http.StatusOK)
	requests := &wakeLog{}
	if err := (Job{RunURI: srv.URL + "/v2/jobs/d:run", Client: srv.Client(), Requests: requests}).Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	if requests.budget <= 0 || requests.budget > time.Second {
		t.Fatalf("the record was given %v, want a deadline under 1s", requests.budget)
	}
}

func TestWakeReportsAnUnreachableJob(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	if err := (Job{RunURI: srv.URL + "/v2/jobs/d:run", Client: srv.Client(), Requests: &wakeLog{}}).Wake(context.Background()); err == nil {
		t.Fatal("woke an unreachable job")
	}
}

func TestWake(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		wantErr bool
	}{
		{"accepted", 200, false},
		{"refused", 403, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var method, path string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path = r.Method, r.URL.Path
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"name":"operations/1"}`)
			}))
			t.Cleanup(srv.Close)
			requests := &wakeLog{}
			err := Job{RunURI: srv.URL + "/v2/jobs/d:run", Client: srv.Client(), Requests: requests}.Wake(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if requests.n != 1 {
				t.Errorf("%d wake requests recorded, want 1", requests.n)
			}
			if method != http.MethodPost || !strings.HasSuffix(path, ":run") {
				t.Errorf("%s %s", method, path)
			}
		})
	}
}

// TestElicitAsksASelectionActivity covers AC2: one elicitation activity, the
// select signal, the recommendation first, each option carrying its cost.
func TestElicitAsksASelectionActivity(t *testing.T) {
	srv, got := linearServer(t, 200, `{"data":{"agentActivityCreate":{"success":true}}}`)
	l := Linear{Endpoint: srv.URL, Tokens: heldToken("token-1")}
	d := runner.Decision{
		Question: "Which flag should the run use?",
		Context:  []string{"line one", "line two"},
		Options: []runner.DecisionOption{
			{Label: "Reuse the existing flag", Value: "reuse", Cost: "no new config"},
			{Label: "Add a new flag", Value: "new", Cost: "one more env var"},
		},
	}
	if err := l.Elicit(context.Background(), "session-1", d); err != nil {
		t.Fatal(err)
	}
	input := (*got)["variables"].(map[string]any)["input"].(map[string]any)
	if input["agentSessionId"] != "session-1" {
		t.Errorf("agentSessionId = %v", input["agentSessionId"])
	}
	// The signal rides beside content, not inside it: AgentActivityCreateInput
	// declares signal and signalMetadata as its own fields, and options nested
	// in content never reach the activity.
	content := input["content"].(map[string]any)
	if content["type"] != "elicitation" {
		t.Errorf("content = %v", content)
	}
	if _, nested := content["signal"]; nested {
		t.Errorf("signal nested inside content: %v", content)
	}
	if content["body"] != "Which flag should the run use?\n\nline one\nline two" {
		t.Errorf("body = %q", content["body"])
	}
	if input["signal"] != "select" {
		t.Errorf("signal = %v", input["signal"])
	}
	options := input["signalMetadata"].(map[string]any)["options"].([]any)
	if len(options) != 2 {
		t.Fatalf("options = %v", options)
	}
	first := options[0].(map[string]any)
	if first["label"] != "Reuse the existing flag — no new config" || first["value"] != "reuse" {
		t.Errorf("first option = %v", first)
	}
	second := options[1].(map[string]any)
	if second["label"] != "Add a new flag — one more env var" || second["value"] != "new" {
		t.Errorf("second option = %v", second)
	}
}

func TestElicitProvisionalNamesTheOptionTaken(t *testing.T) {
	srv, got := linearServer(t, 200, `{"data":{"agentActivityCreate":{"success":true}}}`)
	d := runner.Decision{Question: "Which flag?", Options: []runner.DecisionOption{
		{Label: "Reuse the flag", Value: "reuse", Cost: "no new config"},
		{Label: "Add a flag", Value: "new", Cost: "one more env var"},
	}}
	if err := (Linear{Endpoint: srv.URL, Tokens: heldToken("token-1")}).ElicitProvisional(context.Background(), "session-1", d, "Reuse the flag"); err != nil {
		t.Fatal(err)
	}
	input := (*got)["variables"].(map[string]any)["input"].(map[string]any)
	if body := input["content"].(map[string]any)["body"]; body != `Auto-pilot took "Reuse the flag" for: Which flag?` {
		t.Errorf("body = %q", body)
	}
	if input["signal"] != "select" {
		t.Errorf("signal = %v", input["signal"])
	}
}

func TestElicitReportsNoSuccess(t *testing.T) {
	srv, _ := linearServer(t, 200, `{"data":{"agentActivityCreate":{"success":false}}}`)
	err := (Linear{Endpoint: srv.URL, Tokens: heldToken("token-1")}).Elicit(context.Background(), "session-1",
		runner.Decision{Question: "Q?"})
	if err == nil {
		t.Fatal("asked with no success reported")
	}
}
