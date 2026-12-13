//go:build !unix

package gc

import "io/fs"

func diskSize(fi fs.FileInfo) int64 { return onDisk(fi.Size()) }

func linkID(fs.FileInfo) ([2]uint64, bool) { return [2]uint64{}, false }
