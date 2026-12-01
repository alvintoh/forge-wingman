package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// errNoOutput is a summary with nowhere to go: outside Actions nothing reports it.
var errNoOutput = errors.New("no GITHUB_OUTPUT to report the summary to")

func writeSummary(path string, s runner.Summary) error {
	if path == "" {
		return errNoOutput
	}
	v, err := s.Encode()
	if err != nil {
		return err
	}
	return writeOutputs(path, map[string]string{"summary": v})
}

// writeOutputs appends single-line step outputs to $GITHUB_OUTPUT, or does nothing
// outside Actions.
func writeOutputs(path string, kv map[string]string) error {
	for k, v := range kv {
		if strings.ContainsAny(k+v, "\r\n") {
			return fmt.Errorf("output %s spans lines", k)
		}
	}
	if path == "" {
		return nil
	}
	var out strings.Builder
	for k, v := range kv {
		fmt.Fprintf(&out, "%s=%s\n", k, v)
	}
	return appendFile(path, out.String())
}

// writeMultilineOutput appends one step output that may span lines to
// $GITHUB_OUTPUT, against a delimiter the value does not hold.
func writeMultilineOutput(path, key, value string) error {
	if path == "" {
		return nil
	}
	return appendFile(path, multilineRecord(key, value))
}

// multilineRecord is one step-output record for a value that may span lines: the
// value between a delimiter it does not contain, so a reader finds its end.
func multilineRecord(key, value string) string {
	delim := "EOF" + strings.Repeat("_", delimiterUnderscores(value)+1)
	return fmt.Sprintf("%s<<%s\n%s\n%s\n", key, delim, value, delim)
}

// delimiterUnderscores is the longest run of underscores that follows an "EOF"
// in value, so a delimiter with one more than that cannot appear in it.
func delimiterUnderscores(value string) int {
	longest := 0
	for rest := value; ; {
		at := strings.Index(rest, "EOF")
		if at < 0 {
			return longest
		}
		run := 0
		for at+3+run < len(rest) && rest[at+3+run] == '_' {
			run++
		}
		longest = max(longest, run)
		rest = rest[at+3:]
	}
}

// appendFile appends content to the file at path, creating it owner-only if absent.
func appendFile(path, content string) (err error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("opening %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err := f.WriteString(content); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}
