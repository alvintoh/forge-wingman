//go:build unix

package runner

import (
	"os"
	"syscall"
)

// openForCount opens path for reading without following a symlink or blocking
// on a FIFO, so a file swapped after it was checked cannot hang the count.
func openForCount(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

// openInRoot opens name in root for reading without blocking on a FIFO. A Root
// ignores O_NOFOLLOW, so the caller checks what it opened.
func openInRoot(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
