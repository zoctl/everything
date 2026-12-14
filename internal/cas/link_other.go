//go:build !darwin

package cas

import "os"

// link puts the file src at dst, which mustn't exist, as a hard link.
func link(src, dst string) error { return os.Link(src, dst) }
