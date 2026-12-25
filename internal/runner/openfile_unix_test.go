//go:build unix

package runner

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOpenForCountNeitherBlocksOnAFIFONorFollowsASymlink(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		f, err := openForCount(fifo)
		if err == nil {
			_ = f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("opening the FIFO: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("opening a FIFO blocked")
	}
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := openForCount(link); !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("err = %v, want the symlink refused", err)
	}
}

// TestHashRegularRefusesAFileSwappedSinceItWasChecked puts another kind of file
// where the checked one was, as a process the command left behind could.
func TestHashRegularRefusesAFileSwappedSinceItWasChecked(t *testing.T) {
	for name, swap := range map[string]func(dir, path string) error{
		"for a FIFO":    func(_, path string) error { return syscall.Mkfifo(path, 0o600) },
		"for a symlink": func(_, path string) error { return os.Symlink("other", path) },
		"for a file":    func(dir, path string) error { return os.Rename(filepath.Join(dir, "spare"), path) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range []string{"tracked", "other", "spare"} {
				writeRepoFile(t, dir, f, "x")
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			info, err := root.Lstat("tracked")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "tracked")
			if err := errors.Join(os.Rename(path, path+"-was"), swap(dir, path)); err != nil {
				t.Fatal(err)
			}
			done := make(chan fileState, 1)
			go func() {
				state, _ := hashRegular(t.Context(), root, "tracked", info)
				done <- state
			}()
			select {
			case state := <-done:
				if state.kind != kindUnreadable {
					t.Errorf("state = %+v, want unreadable", state)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("opening the swapped file blocked")
			}
		})
	}
}
