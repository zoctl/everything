// Package xz reads .xz files: the container with its checks, and the
// LZMA2 filter alone, which is what xz and tar -J write unless told
// otherwise. The standard library has no reader for them, and most C
// toolchains come as .tar.xz.
package xz

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
)

var errCorrupt = errors.New("xz: corrupt input")

var (
	headerMagic = []byte{0xfd, '7', 'z', 'X', 'Z', 0}
	footerMagic = []byte{'Y', 'Z'}
)

const lzma2Filter = 0x21

// A Reader decompresses an .xz file, one or more streams.
type Reader struct {
	in      input
	err     error
	out     []byte // decoded and not yet read
	streams int
	inside  bool // between a stream's header and its footer
	flags   [2]byte
	records []record

	inBlock    bool
	headerSize int64
	dataStart  int64
	size       int64 // of the block so far, uncompressed
	wantComp   int64 // from the header, -1 without
	wantSize   int64
	sum        hash.Hash
	lz         lzma2
}

type record struct{ unpadded, size int64 }

// NewReader returns a Reader of the .xz file r holds.
func NewReader(r io.Reader) *Reader {
	return &Reader{in: input{r: bufio.NewReader(r)}}
}

func (z *Reader) Read(p []byte) (int, error) {
	for len(z.out) == 0 {
		if z.err != nil {
			return 0, z.err
		}
		if len(p) == 0 {
			return 0, nil
		}
		z.err = z.next()
		if z.err == io.EOF && (z.inside || z.streams == 0) {
			z.err = io.ErrUnexpectedEOF
		}
	}
	n := copy(p, z.out)
	z.out = z.out[n:]
	return n, nil
}

func (z *Reader) next() error {
	switch {
	case !z.inside:
		return z.header()
	case z.inBlock:
		return z.chunk()
	}
	z.in.sum = crc32.NewIEEE()
	start := z.in.n
	b, err := z.in.byte()
	if err != nil {
		return err
	}
	if b == 0 {
		return z.index(start)
	}
	return z.blockHeader(b, start)
}

// header reads a stream's header, after any padding that follows the
// stream before it.
func (z *Reader) header() error {
	var hdr [12]byte
	for {
		b, err := z.in.byte()
		if err != nil {
			return err
		}
		if b != 0 || z.streams == 0 {
			hdr[0] = b
			break
		}
		var pad [3]byte
		if err := z.in.full(pad[:]); err != nil {
			return unexpected(err)
		}
		if pad != [3]byte{} {
			return errCorrupt
		}
	}
	z.inside = true
	if err := z.in.full(hdr[1:]); err != nil {
		return err
	}
	if !bytes.Equal(hdr[:6], headerMagic) {
		return errors.New("xz: not an xz file")
	}
	if hdr[6] != 0 || hdr[7] > 15 || crc32.ChecksumIEEE(hdr[6:8]) != binary.LittleEndian.Uint32(hdr[8:]) {
		return errCorrupt
	}
	z.flags = [2]byte{hdr[6], hdr[7]}
	z.records = z.records[:0]
	return nil
}

// checkSize is how long a block's check is, by the stream's flags.
func (z *Reader) checkSize() int {
	return []int{0, 4, 4, 4, 8, 8, 8, 16, 16, 16, 32, 32, 32, 64, 64, 64}[z.flags[1]]
}

func (z *Reader) blockHeader(first byte, start int64) error {
	z.in.sum = nil
	hdr := make([]byte, (int(first)+1)*4)
	hdr[0] = first
	if err := z.in.full(hdr[1:]); err != nil {
		return err
	}
	body := hdr[:len(hdr)-4]
	if crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(hdr[len(hdr)-4:]) {
		return errCorrupt
	}
	flags := body[1]
	if flags&0x3c != 0 {
		return errCorrupt
	}
	p := body[2:]
	z.wantComp, z.wantSize = -1, -1
	var err error
	if flags&0x40 != 0 {
		if z.wantComp, p, err = uvarint(p); err != nil {
			return err
		}
	}
	if flags&0x80 != 0 {
		if z.wantSize, p, err = uvarint(p); err != nil {
			return err
		}
	}
	var id, n int64
	if id, p, err = uvarint(p); err != nil {
		return err
	}
	if flags&3 != 0 || id != lzma2Filter {
		return fmt.Errorf("xz: the file uses a filter besides LZMA2 (%#x), which isn't supported", id)
	}
	if n, p, err = uvarint(p); err != nil || n != 1 || len(p) < 1 || p[0] > 40 {
		return errCorrupt
	}
	dict := int64(0xffffffff)
	if p[0] < 40 {
		dict = int64(2|p[0]&1) << (p[0]/2 + 11)
	}
	for _, b := range p[1:] {
		if b != 0 {
			return errCorrupt
		}
	}
	z.lz.start(dict)
	z.inBlock, z.headerSize, z.dataStart, z.size = true, int64(len(hdr)), z.in.n, 0
	switch z.flags[1] {
	case 1:
		z.sum = crc32.NewIEEE()
	case 4:
		z.sum = crc64.New(crc64.MakeTable(crc64.ECMA))
	case 10:
		z.sum = sha256.New()
	default:
		z.sum = nil // none, or one nothing writes: not checked
	}
	return nil
}

// chunk reads the block's next LZMA2 chunk, or its end.
func (z *Reader) chunk() error {
	out, err := z.lz.chunk(&z.in)
	if err != nil {
		return unexpected(err)
	}
	if out != nil {
		z.size += int64(len(out))
		if z.sum != nil {
			z.sum.Write(out)
		}
		z.out = out
		return nil
	}
	comp := z.in.n - z.dataStart
	if (z.wantComp >= 0 && comp != z.wantComp) || (z.wantSize >= 0 && z.size != z.wantSize) {
		return errCorrupt
	}
	for n := comp; n%4 != 0; n++ {
		b, err := z.in.byte()
		if err != nil {
			return unexpected(err)
		}
		if b != 0 {
			return errCorrupt
		}
	}
	check := make([]byte, z.checkSize())
	if err := z.in.full(check); err != nil {
		return unexpected(err)
	}
	if z.sum != nil {
		got := z.sum.Sum(nil)
		if len(got) < 32 {
			// The CRCs are stored little-endian.
			for i, j := 0, len(got)-1; i < j; i, j = i+1, j-1 {
				got[i], got[j] = got[j], got[i]
			}
		}
		if !bytes.Equal(got, check) {
			return errors.New("xz: a block's check doesn't match its data")
		}
	}
	z.records = append(z.records, record{z.headerSize + comp + int64(len(check)), z.size})
	z.inBlock = false
	return nil
}

// index reads the stream's index and footer and checks them against the
// blocks read.
func (z *Reader) index(start int64) error {
	n, err := z.in.uvarint()
	if err != nil {
		return unexpected(err)
	}
	if n != int64(len(z.records)) {
		return errCorrupt
	}
	for _, rec := range z.records {
		unpadded, err := z.in.uvarint()
		if err != nil {
			return unexpected(err)
		}
		size, err := z.in.uvarint()
		if err != nil {
			return unexpected(err)
		}
		if unpadded != rec.unpadded || size != rec.size {
			return errCorrupt
		}
	}
	for (z.in.n-start)%4 != 0 {
		b, err := z.in.byte()
		if err != nil {
			return unexpected(err)
		}
		if b != 0 {
			return errCorrupt
		}
	}
	want := z.in.sum.Sum32()
	z.in.sum = nil
	var tail [16]byte
	if err := z.in.full(tail[:]); err != nil {
		return unexpected(err)
	}
	size := z.in.n - start - 12
	foot := tail[4:]
	switch {
	case binary.LittleEndian.Uint32(tail[:4]) != want,
		binary.LittleEndian.Uint32(foot[:4]) != crc32.ChecksumIEEE(foot[4:10]),
		(int64(binary.LittleEndian.Uint32(foot[4:8]))+1)*4 != size,
		foot[8] != z.flags[0] || foot[9] != z.flags[1],
		!bytes.Equal(foot[10:], footerMagic):
		return errCorrupt
	}
	z.inside = false
	z.streams++
	return nil
}

func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// input is the compressed file, counted and summed as it's read.
type input struct {
	r   *bufio.Reader
	n   int64
	sum hash.Hash32
}

func (in *input) byte() (byte, error) {
	b, err := in.r.ReadByte()
	if err != nil {
		return 0, err
	}
	in.n++
	if in.sum != nil {
		in.sum.Write([]byte{b})
	}
	return b, nil
}

func (in *input) full(p []byte) error {
	n, err := io.ReadFull(in.r, p)
	in.n += int64(n)
	if in.sum != nil {
		in.sum.Write(p[:n])
	}
	if err == io.EOF && len(p) > 0 {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (in *input) uvarint() (int64, error) {
	var v uint64
	for i := 0; i < 9; i++ {
		b, err := in.byte()
		if err != nil {
			return 0, err
		}
		v |= uint64(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			if b == 0 && i > 0 {
				return 0, errCorrupt
			}
			return int64(v), nil
		}
	}
	return 0, errCorrupt
}

// uvarint reads one of the format's integers off the front of p.
func uvarint(p []byte) (int64, []byte, error) {
	var v uint64
	for i := 0; i < 9 && i < len(p); i++ {
		v |= uint64(p[i]&0x7f) << (7 * i)
		if p[i]&0x80 == 0 {
			if p[i] == 0 && i > 0 {
				return 0, nil, errCorrupt
			}
			return int64(v), p[i+1:], nil
		}
	}
	return 0, nil, errCorrupt
}
