//go:build unix

package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// A read of a pipe nobody writes to never returns, so the drop must not open one.
func TestAPipeInPlaceOfAWorkflowIsPutBack(t *testing.T) {
	repo := listedRepo(t, heldChecks)
	wt := fixWorktree(t, repo)
	wt.heldWorkflows = []string{heldCI}
	pipe := filepath.Join(wt.Dir, filepath.FromSlash(freeFile))
	if err := errors.Join(putFile(heldCI, "on: issues\n")(wt.Dir), os.Remove(pipe), syscall.Mkfifo(pipe, 0o600)); err != nil {
		t.Fatal(err)
	}
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	var sum Summary
	done := make(chan error, 1)
	go func() {
		_, err := dropWorkflowChanges(context.Background(), deps, testConfig(t, repo), wt, &sum)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the drop waits on the pipe")
	}
	if got := droppedNames(sum); !slices.Equal(got, []string{heldCI, freeFile}) {
		t.Errorf("dropped %q, want %s and the pipe", got, heldCI)
	}
	if out := mustGit(t, wt.Dir, "status", "--porcelain"); out != "" {
		t.Errorf("left %q, want the base's own files", out)
	}
}
