package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func TestWriteOutputsRefusesAMultilineValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	if err := writeOutputs(path, map[string]string{"summary": "a\nb=c"}); err == nil {
		t.Fatal("wrote a value spanning lines")
	}
	if err := writeOutputs(path, map[string]string{"summary": `{"a":"b\nc"}`}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `summary={"a":"b\nc"}`+"\n" {
		t.Fatalf("GITHUB_OUTPUT = %q", got)
	}
}

func TestWriteSummaryWithNoOutputIsUnreported(t *testing.T) {
	if err := writeSummary("", runner.SetupSummary(errors.New("x"), time.Now())); !errors.Is(err, errNoOutput) {
		t.Fatalf("err = %v, want errNoOutput", err)
	}
}

func TestWriteMultilineOutputUsesADelimiter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	if err := writeMultilineOutput(path, "body", "a\nb"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	delim, ok := strings.CutPrefix(lines[0], "body<<")
	if !ok || len(lines) != 4 || lines[1] != "a" || lines[2] != "b" || lines[3] != delim {
		t.Fatalf("GITHUB_OUTPUT = %q", got)
	}
}

// A value holding the delimiter is wrapped in a longer one, so the record still
// closes where a reader looks for its end.
func TestMultilineRecordLengthensADelimiterTheValueHolds(t *testing.T) {
	cases := []struct {
		name, value, delim string
	}{
		{"no EOF in the value", "a\nb", "EOF_"},
		{"an EOF line", "a\nEOF\nb", "EOF_"},
		{"a held delimiter", "a\nEOF__\nb", "EOF___"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			record := multilineRecord("body", c.value)
			lines := strings.Split(strings.TrimSuffix(record, "\n"), "\n")
			delim, ok := strings.CutPrefix(lines[0], "body<<")
			if !ok || delim != c.delim {
				t.Fatalf("record = %q, want the delimiter %q", record, c.delim)
			}
			if lines[len(lines)-1] != delim || strings.Join(lines[1:len(lines)-1], "\n") != c.value {
				t.Fatalf("record = %q, want the value alone between its delimiters", record)
			}
		})
	}
}

func TestAppendFileAppendsAndCreatesOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	for _, line := range []string{"a\n", "b\n"} {
		if err := appendFile(path, line); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "a\nb\n" {
		t.Fatalf("file = %q, err %v, want both appends", got, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, err %v, want 0600", info.Mode(), err)
	}
	if err := appendFile(t.TempDir(), "x"); err == nil {
		t.Fatal("appendFile wrote to a directory")
	}
}
