//go:build !unix

package runner

import "os"

// openForCount opens path for reading.
func openForCount(path string) (*os.File, error) {
	return os.Open(path)
}

// openInRoot opens name in root for reading.
func openInRoot(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
