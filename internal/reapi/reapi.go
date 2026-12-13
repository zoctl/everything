// Package reapi holds the messages of Bazel's Remote Execution API v2
// that cache keys and the action cache need, encoded in protobuf's wire
// format by hand: fields in number order and zero values left out, as
// protobuf's deterministic encoding does, so a digest here is the digest
// a REAPI client computes for the same message.
package reapi

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// A Digest names a blob by its SHA-256 and size.
type Digest struct {
	Hash string
	Size int64
}

// DigestOf returns b's digest.
func DigestOf(b []byte) Digest {
	s := sha256.Sum256(b)
	return Digest{Hash: hex.EncodeToString(s[:]), Size: int64(len(b))}
}

func (d Digest) String() string { return fmt.Sprintf("%s/%d", d.Hash, d.Size) }

// IsZero reports whether d is unset.
func (d Digest) IsZero() bool { return d.Hash == "" }

// A FileNode is a file in a Directory.
type FileNode struct {
	Name       string
	Digest     Digest
	Executable bool
}

// A DirectoryNode is a directory in a Directory, by its digest.
type DirectoryNode struct {
	Name   string
	Digest Digest
}

// A SymlinkNode is a symlink in a Directory. Target is as the link has
// it: relative to the link's directory, with slashes.
type SymlinkNode struct {
	Name   string
	Target string
}

// A Directory is one level of an input tree, each list sorted by name.
type Directory struct {
	Files       []FileNode
	Directories []DirectoryNode
	Symlinks    []SymlinkNode
}

// An EnvVar is one of a Command's environment variables.
type EnvVar struct{ Name, Value string }

// A Property is one of a Platform's name and value pairs.
type Property struct{ Name, Value string }

// A Platform is what an action needs of the machine running it, sorted
// by name.
type Platform []Property

// A Command is what an action runs. Env is sorted by name, OutputPaths
// sorted, and both, like the outputs, are relative to WorkingDirectory,
// itself relative to the input root.
type Command struct {
	Arguments        []string
	Env              []EnvVar
	Platform         Platform
	WorkingDirectory string
	OutputPaths      []string
	// OutputFiles and OutputDirectories are what clients older than
	// OutputPaths send. Marshal leaves them out when they're empty.
	OutputFiles       []string
	OutputDirectories []string
}

// An Action is a Command over an input root: its digest is the action
// cache's key.
type Action struct {
	CommandDigest   Digest
	InputRootDigest Digest
	Timeout         time.Duration
	DoNotCache      bool
	Platform        Platform
}

// An OutputFile is a file an action made, its path relative to the
// working directory.
type OutputFile struct {
	Path       string
	Digest     Digest
	Executable bool
}

// An OutputDirectory is a directory an action made, its path relative
// to the working directory. Tree is the digest of a Tree message holding
// every directory in it.
type OutputDirectory struct {
	Path string
	Tree Digest
}

// An OutputSymlink is a symlink an action made, to a file, a directory
// or nothing, its path relative to the working directory.
type OutputSymlink struct {
	Path   string
	Target string
}

// A Tree is a directory and every directory below it.
type Tree struct {
	Root     *Directory
	Children []*Directory
}

// An ActionResult is what the action cache holds for an action.
type ActionResult struct {
	OutputFiles       []OutputFile
	OutputDirectories []OutputDirectory
	OutputSymlinks    []OutputSymlink
	ExitCode          int32
	StdoutDigest      Digest
	StderrDigest      Digest
}

// The wire types this package uses.
const (
	wireVarint = 0
	wireBytes  = 2
)

type enc []byte

func (e *enc) tag(num, wire int) { *e = binary.AppendUvarint(*e, uint64(num)<<3|uint64(wire)) }

func (e *enc) bytes(num int, b []byte) {
	e.tag(num, wireBytes)
	*e = binary.AppendUvarint(*e, uint64(len(b)))
	*e = append(*e, b...)
}

// str writes a singular string, which proto3 leaves out when empty.
func (e *enc) str(num int, s string) {
	if s != "" {
		e.bytes(num, []byte(s))
	}
}

// strs writes a repeated string, every element, empty or not.
func (e *enc) strs(num int, ss []string) {
	for _, s := range ss {
		e.bytes(num, []byte(s))
	}
}

func (e *enc) varint(num int, v uint64) {
	if v != 0 {
		e.tag(num, wireVarint)
		*e = binary.AppendUvarint(*e, v)
	}
}

func (e *enc) boolean(num int, b bool) {
	if b {
		e.varint(num, 1)
	}
}

func (e *enc) digest(num int, d Digest) {
	if !d.IsZero() {
		e.bytes(num, d.Marshal())
	}
}

// Marshal encodes d.
func (d Digest) Marshal() []byte {
	var e enc
	e.str(1, d.Hash)
	e.varint(2, uint64(d.Size))
	return e
}

// Marshal encodes d.
func (d *Directory) Marshal() []byte {
	var e enc
	for _, f := range d.Files {
		var fe enc
		fe.str(1, f.Name)
		fe.bytes(2, f.Digest.Marshal())
		fe.boolean(4, f.Executable)
		e.bytes(1, fe)
	}
	for _, sub := range d.Directories {
		var de enc
		de.str(1, sub.Name)
		de.bytes(2, sub.Digest.Marshal())
		e.bytes(2, de)
	}
	for _, l := range d.Symlinks {
		var le enc
		le.str(1, l.Name)
		le.str(2, l.Target)
		e.bytes(3, le)
	}
	return e
}

// Marshal encodes c.
func (c *Command) Marshal() []byte {
	var e enc
	e.strs(1, c.Arguments)
	for _, v := range c.Env {
		var ve enc
		ve.str(1, v.Name)
		ve.str(2, v.Value)
		e.bytes(2, ve)
	}
	e.strs(3, c.OutputFiles)
	e.strs(4, c.OutputDirectories)
	if len(c.Platform) > 0 {
		e.bytes(5, c.Platform.Marshal())
	}
	e.str(6, c.WorkingDirectory)
	e.strs(7, c.OutputPaths)
	return e
}

// Marshal encodes p.
func (p Platform) Marshal() []byte {
	var e enc
	for _, pr := range p {
		var pe enc
		pe.str(1, pr.Name)
		pe.str(2, pr.Value)
		e.bytes(1, pe)
	}
	return e
}

// Marshal encodes a.
func (a *Action) Marshal() []byte {
	var e enc
	e.digest(1, a.CommandDigest)
	e.digest(2, a.InputRootDigest)
	if a.Timeout > 0 {
		var de enc
		de.varint(1, uint64(a.Timeout/time.Second))
		de.varint(2, uint64(a.Timeout%time.Second))
		e.bytes(6, de)
	}
	e.boolean(7, a.DoNotCache)
	if len(a.Platform) > 0 {
		e.bytes(10, a.Platform.Marshal())
	}
	return e
}

// Marshal encodes r. It's never nil: a result with nothing to say is
// still a result.
func (r *ActionResult) Marshal() []byte {
	var e enc
	for _, f := range r.OutputFiles {
		var fe enc
		fe.str(1, f.Path)
		fe.bytes(2, f.Digest.Marshal())
		fe.boolean(4, f.Executable)
		e.bytes(2, fe)
	}
	for _, d := range r.OutputDirectories {
		var de enc
		de.str(1, d.Path)
		de.digest(3, d.Tree)
		e.bytes(3, de)
	}
	e.varint(4, uint64(int64(r.ExitCode)))
	e.digest(6, r.StdoutDigest)
	e.digest(8, r.StderrDigest)
	for _, l := range r.OutputSymlinks {
		var le enc
		le.str(1, l.Path)
		le.str(2, l.Target)
		e.bytes(12, le)
	}
	if e == nil {
		// Not nil, which is no result at all where one is embedded.
		return []byte{}
	}
	return e
}

var errBad = errors.New("reapi: malformed message")

// fields calls f with each varint and length-delimited field of b,
// skipping fixed-width ones.
func fields(b []byte, f func(num int, v uint64, data []byte) error) error {
	for len(b) > 0 {
		t, n := binary.Uvarint(b)
		if n <= 0 {
			return errBad
		}
		b = b[n:]
		num := int(t >> 3)
		switch t & 7 {
		case wireVarint:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return errBad
			}
			b = b[n:]
			if err := f(num, v, nil); err != nil {
				return err
			}
		case wireBytes:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) {
				return errBad
			}
			data := b[n : n+int(l)]
			b = b[n+int(l):]
			if err := f(num, 0, data); err != nil {
				return err
			}
		case 1:
			if len(b) < 8 {
				return errBad
			}
			b = b[8:]
		case 5:
			if len(b) < 4 {
				return errBad
			}
			b = b[4:]
		default:
			return errBad
		}
	}
	return nil
}

// UnmarshalDigest decodes a Digest.
func UnmarshalDigest(b []byte) (Digest, error) {
	var d Digest
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			d.Hash = string(data)
		case 2:
			d.Size = int64(v)
		}
		return nil
	})
	return d, err
}

// UnmarshalActionResult decodes an ActionResult, ignoring the fields
// this package doesn't hold.
func UnmarshalActionResult(b []byte) (*ActionResult, error) {
	r := &ActionResult{}
	var old []OutputSymlink
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch num {
		case 2:
			var f OutputFile
			err = fields(data, func(num int, v uint64, data []byte) error {
				var err error
				switch num {
				case 1:
					f.Path = string(data)
				case 2:
					f.Digest, err = UnmarshalDigest(data)
				case 4:
					f.Executable = v != 0
				}
				return err
			})
			r.OutputFiles = append(r.OutputFiles, f)
		case 3:
			var d OutputDirectory
			err = fields(data, func(num int, v uint64, data []byte) error {
				var err error
				switch num {
				case 1:
					d.Path = string(data)
				case 3:
					d.Tree, err = UnmarshalDigest(data)
				}
				return err
			})
			r.OutputDirectories = append(r.OutputDirectories, d)
		case 4:
			r.ExitCode = int32(v)
		case 6:
			r.StdoutDigest, err = UnmarshalDigest(data)
		case 8:
			r.StderrDigest, err = UnmarshalDigest(data)
		case 10, 11:
			// What clients older than output_symlinks send, and newer
			// ones beside it.
			var l OutputSymlink
			l.Path, l.Target, err = pair(data)
			old = append(old, l)
		case 12:
			var l OutputSymlink
			l.Path, l.Target, err = pair(data)
			r.OutputSymlinks = append(r.OutputSymlinks, l)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(r.OutputSymlinks) == 0 {
		r.OutputSymlinks = old
	}
	return r, nil
}
