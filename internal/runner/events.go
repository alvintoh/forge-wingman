package runner

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

var maxEventLine = 64 << 20

// Usage is the token and cost total across every model step of one agent run.
type Usage struct {
	Input      int64   `firestore:"input" json:"input"`
	Output     int64   `firestore:"output" json:"output"`
	Reasoning  int64   `firestore:"reasoning" json:"reasoning"`
	CacheRead  int64   `firestore:"cache_read" json:"cache_read"`
	CacheWrite int64   `firestore:"cache_write" json:"cache_write"`
	Cost       float64 `firestore:"cost" json:"cost"`
	Steps      int     `firestore:"steps" json:"steps"`
}

// addTokens adds n's five token counts to u, each saturating as AddTokens does:
// a negative count reads as zero and no total wraps. Cost and Steps are not
// counted here.
func (u *Usage) addTokens(n Usage) {
	u.Input, u.Output, u.Reasoning, u.CacheRead, u.CacheWrite = AddTokens(u.Input, n.Input),
		AddTokens(u.Output, n.Output), AddTokens(u.Reasoning, n.Reasoning),
		AddTokens(u.CacheRead, n.CacheRead), AddTokens(u.CacheWrite, n.CacheWrite)
}

// ToolUse is one tool call a step made: the tool's name and, for the tools that
// name one, the repository path it touched. A call a harness reports as failed
// or unfinished is not one — it is not what the request did.
type ToolUse struct {
	Tool string `json:"tool"`
	Path string `json:"path,omitempty"`
}

// event is one line of the agent's own event stream: every harness translates
// its frames into this shape, so the parsers below stay harness-neutral.
type event struct {
	Type    string `json:"type"`
	Message string `json:"message,omitempty"`
	Part    struct {
		Tokens struct {
			Input     int64 `json:"input"`
			Output    int64 `json:"output"`
			Reasoning int64 `json:"reasoning"`
			Cache     struct {
				Read  int64 `json:"read"`
				Write int64 `json:"write"`
			} `json:"cache"`
		} `json:"tokens"`
		Cost float64 `json:"cost"`
		// Time is when a step's request was made, in epoch milliseconds; zero when the harness does not say.
		Time int64 `json:"time,omitempty"`
		// Tools are the calls this step's request made, each with the path it
		// touched, so a step's record names what the agent did in it.
		Tools []ToolUse `json:"tools,omitempty"`
		// ContextTokens is what the step's request read: its input plus its cache reads.
		ContextTokens int64 `json:"context_tokens,omitempty"`
	} `json:"part"`
}

// sessionEvent reports a session id in the runner's own event shape.
type sessionEvent struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionID"`
}

// textEvent is a text part in the runner's own event shape.
type textEvent struct {
	Type string `json:"type"`
	Part struct {
		Text string `json:"text"`
	} `json:"part"`
}

func newTextEvent(text string) textEvent {
	var e textEvent
	e.Type = "text"
	e.Part.Text = text
	return e
}

// errorEvent is a harness's own fatal-error report in the runner's event shape,
// written only from its structured error field, never from model text.
type errorEvent struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func newErrorEvent(message string) errorEvent {
	return errorEvent{Type: "error", Message: message}
}

// LastError returns the message of the last error event in the agent's JSON
// event stream, and whether one appeared.
func LastError(r io.Reader) (string, bool, error) {
	var message string
	found := false
	if err := scanEvents(r, func(e event) {
		if e.Type == "error" && e.Message != "" {
			message, found = e.Message, true
		}
	}); err != nil {
		return "", false, err
	}
	return message, found, nil
}

// scanEvents calls visit for every JSON event in the agent's event stream,
// skipping lines that are not JSON events.
func scanEvents(r io.Reader, visit func(e event)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, min(64*1024, maxEventLine)), maxEventLine)
	for sc.Scan() {
		var e event
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		visit(e)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading events: %w", err)
	}
	return nil
}

// stepUsage is one step_finish event's tokens and cost, counted as one step.
func stepUsage(e event) Usage {
	t := e.Part.Tokens
	return Usage{Input: t.Input, Output: t.Output, Reasoning: t.Reasoning, CacheRead: t.Cache.Read,
		CacheWrite: t.Cache.Write, Cost: e.Part.Cost, Steps: 1}
}

// SumUsage totals the step_finish events in the agent's JSON event stream.
//
// Lines that are not JSON events are skipped.
func SumUsage(r io.Reader) (Usage, error) { return sumUsage(r, nil) }

// sumUsage is SumUsage, priced from rates when rates is non-nil: each step at
// the rates in force at its time and for its own context size, replacing the
// harness's figure, and an untimed step at peak. A negative count reads as
// zero and each token total saturates at the int64 maximum, so a corrupt
// stream cannot wrap one below zero.
func sumUsage(r io.Reader, rates *providers.Rates) (Usage, error) {
	var u Usage
	err := scanEvents(r, func(e event) {
		if e.Type != "step_finish" {
			return
		}
		s := stepUsage(e)
		if rates != nil {
			var at time.Time
			if e.Part.Time != 0 {
				at = time.UnixMilli(e.Part.Time)
			}
			s.Cost = rates.ForContext(s.Input+s.CacheRead+s.CacheWrite).At(at).CostUSD(s.Input, s.Output, s.CacheRead, s.CacheWrite)
		}
		u.addTokens(s)
		u.Cost += s.Cost
		u.Steps++
	})
	return u, err
}

// RequestUsage returns each step_finish event's usage in stream order: one
// entry per model request.
func RequestUsage(r io.Reader) ([]Usage, error) {
	var reqs []Usage
	err := scanEvents(r, func(e event) {
		if e.Type == "step_finish" {
			reqs = append(reqs, stepUsage(e))
		}
	})
	return reqs, err
}

// FinalText returns the last text part in the agent's JSON event stream, empty
// when none appeared.
//
// A text part carries the message accumulated so far rather than a delta, so
// the last one seen holds the final text; lines that are not JSON events are
// skipped, the same as SumUsage.
func FinalText(r io.Reader) (string, error) {
	var text string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, min(64*1024, maxEventLine)), maxEventLine)
	for sc.Scan() {
		var e struct {
			Type string `json:"type"`
			Part struct {
				Text string `json:"text"`
			} `json:"part"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Type != "text" {
			continue
		}
		text = e.Part.Text
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("reading events: %w", err)
	}
	return text, nil
}

// SessionID returns the session id the agent's JSON event stream reports,
// read from the first event that carries one, so this works even on a run that
// never completed. Empty when none appeared.
func SessionID(r io.Reader) (string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, min(64*1024, maxEventLine)), maxEventLine)
	for sc.Scan() {
		var e struct {
			SessionID string `json:"sessionID"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.SessionID == "" {
			continue
		}
		return e.SessionID, nil
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("reading events: %w", err)
	}
	return "", nil
}
