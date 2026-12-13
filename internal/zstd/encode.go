// Copyright 2026 Zoxobit LLC
// SPDX-License-Identifier: Apache-2.0

package zstd

import (
	"encoding/binary"
	"io"
	"math/bits"
)

// What a Writer writes: blocks of 128 KiB at most, each with matches as
// far back as a 1 MiB window, literals as they are and sequences in the
// predefined tables. That's a fraction of what zstd can do and quick:
// what repeats shrinks, what doesn't goes out raw.
const (
	blockSize  = 128 << 10
	windowLog  = 20
	windowSize = 1 << windowLog
	hashBits   = 16
	minMatch   = 4
)

type sequence struct {
	lit, off, match int
}

// A Writer compresses what's written to it into one zstd frame. Close
// ends the frame.
type Writer struct {
	w      io.Writer
	err    error
	buf    []byte // up to two windows of what came before, then the block being filled
	start  int    // where that block starts in buf
	table  []int32
	lits   []byte
	seqs   []sequence
	out    []byte
	header bool
	closed bool
}

// NewWriter returns a Writer whose frame goes to w, a block at a time:
// one Write for each.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w, table: make([]int32, 1<<hashBits)}
}

func (w *Writer) Write(p []byte) (int, error) {
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	n := 0
	for len(p) > 0 && w.err == nil {
		k := min(len(p), blockSize-(len(w.buf)-w.start))
		w.buf = append(w.buf, p[:k]...)
		p, n = p[k:], n+k
		if len(w.buf)-w.start == blockSize {
			w.flush(false)
		}
	}
	return n, w.err
}

// Close writes what's left and ends the frame. It doesn't close the
// Writer's writer.
func (w *Writer) Close() error {
	if !w.closed && w.err == nil {
		w.flush(true)
	}
	w.closed = true
	return w.err
}

// flush writes the block being filled, the frame's last or not.
func (w *Writer) flush(last bool) {
	out := w.out[:0]
	if !w.header {
		// The magic number, a descriptor with no content size, checksum
		// or dictionary, and the window.
		out = append(out, 0x28, 0xb5, 0x2f, 0xfd, 0, (windowLog-10)<<3)
		w.header = true
	}
	block := w.buf[w.start:]
	head := len(out)
	out = append(out, 0, 0, 0)
	w.find()
	kind := 2
	if len(w.seqs) > 0 {
		out = w.compressed(out)
	}
	if len(w.seqs) == 0 || len(out)-head-3 >= len(block) {
		kind = 0
		out = append(out[:head+3], block...)
	}
	h := uint32(kind)<<1 | uint32(len(out)-head-3)<<3
	if last {
		h |= 1
	}
	out[head], out[head+1], out[head+2] = byte(h), byte(h>>8), byte(h>>16)
	w.out = out
	_, w.err = w.w.Write(out)

	w.start = len(w.buf)
	if w.start >= 2*windowSize {
		drop := w.start - windowSize
		copy(w.buf, w.buf[drop:])
		w.buf = w.buf[:windowSize]
		w.start = windowSize
		for i, p := range w.table {
			w.table[i] = max(p-int32(drop), 0)
		}
	}
}

// find takes the block apart into literals and the matches between
// them: for each place, the last one whose next four bytes hashed alike.
func (w *Writer) find() {
	w.lits, w.seqs = w.lits[:0], w.seqs[:0]
	buf, end := w.buf, len(w.buf)
	anchor, i := w.start, w.start
	hash := func(v uint32) uint32 { return (v * 2654435761) >> (32 - hashBits) }
	for i+minMatch <= end {
		v := binary.LittleEndian.Uint32(buf[i:])
		h := hash(v)
		at := int(w.table[h]) - 1
		w.table[h] = int32(i + 1)
		if at < 0 || i-at > windowSize || binary.LittleEndian.Uint32(buf[at:]) != v {
			// The longer nothing matches, the bigger the steps.
			i += 1 + (i-anchor)>>6
			continue
		}
		n := minMatch
		for i+n < end && buf[at+n] == buf[i+n] {
			n++
		}
		for i > anchor && at > 0 && buf[i-1] == buf[at-1] {
			i, at, n = i-1, at-1, n+1
		}
		w.lits = append(w.lits, buf[anchor:i]...)
		w.seqs = append(w.seqs, sequence{lit: i - anchor, off: i - at, match: n})
		i += n
		anchor = i
		if i+minMatch <= end {
			w.table[hash(binary.LittleEndian.Uint32(buf[i-2:]))] = int32(i - 1)
		}
	}
	w.lits = append(w.lits, buf[anchor:end]...)
}

// compressed appends the block as a compressed one: its literals raw,
// then its sequences.
func (w *Writer) compressed(out []byte) []byte {
	switch n := len(w.lits); {
	case n < 1<<5:
		out = append(out, byte(n<<3))
	case n < 1<<12:
		out = append(out, byte(n<<4)|1<<2, byte(n>>4))
	default:
		out = append(out, byte(n<<4)|3<<2, byte(n>>4), byte(n>>12))
	}
	out = append(out, w.lits...)

	switch n := len(w.seqs); {
	case n < 128:
		out = append(out, byte(n))
	case n < 0x7f00:
		out = append(out, byte(n>>8)+128, byte(n))
	default:
		out = append(out, 255, byte(n-0x7f00), byte((n-0x7f00)>>8))
	}
	out = append(out, 0) // the predefined tables, all three

	// The stream is read from its end, so it's written from the last
	// sequence to the first: for each the bits that take the three
	// states from the sequence before to this one, then its extra bits.
	b := bitWriter{out: out}
	var ll, of, ml uint8
	for i := len(w.seqs) - 1; i >= 0; i-- {
		s := w.seqs[i]
		lc, lv, ln := lengthCode(uint32(s.lit), literalLengthOffset, 0, literalLengthBase)
		mc, mv, mn := lengthCode(uint32(s.match), matchLengthOffset, 3, matchLengthBase)
		ov := uint32(s.off) + 3 // 1 to 3 are the repeated offsets, which aren't used
		oc := uint8(bits.Len32(ov) - 1)
		if i == len(w.seqs)-1 {
			ll, of, ml = literalCodes.first[lc], offsetCodes.first[oc], matchCodes.first[mc]
		} else {
			of = offsetCodes.encode(&b, of, oc)
			ml = matchCodes.encode(&b, ml, mc)
			ll = literalCodes.encode(&b, ll, lc)
		}
		b.add(lv, ln)
		b.add(mv, mn)
		b.add(ov-1<<oc, oc)
	}
	b.add(uint32(ml), matchCodes.log)
	b.add(uint32(of), offsetCodes.log)
	b.add(uint32(ll), literalCodes.log)
	b.add(1, 1) // where the reader starts
	if b.n > 0 {
		b.out = append(b.out, byte(b.acc))
	}
	return b.out
}

// lengthCode returns the code of a literal or match length, and the
// bits that say which of the code's lengths it is. Codes below first
// are a length each, least on up; base has the rest.
func lengthCode(v uint32, first int, least uint32, base []uint32) (code uint8, extra uint32, n uint8) {
	if v-least < uint32(first) {
		return uint8(v - least), 0, 0
	}
	i := len(base) - 1
	for base[i]&0xffffff > v {
		i--
	}
	return uint8(first + i), v - base[i]&0xffffff, uint8(base[i] >> 24)
}

type bitWriter struct {
	out []byte
	acc uint64
	n   uint
}

// add writes the low n bits of v.
func (b *bitWriter) add(v uint32, n uint8) {
	b.acc |= uint64(v) & (1<<n - 1) << b.n
	b.n += uint(n)
	for b.n >= 8 {
		b.out = append(b.out, byte(b.acc))
		b.acc >>= 8
		b.n -= 8
	}
}

// A codeTable is a decoding table turned round: for a code and the
// state the reader is to end in, the state it has to be in before.
type codeTable struct {
	log   uint8
	dec   []fseBaselineEntry
	first []uint8   // by code, a state that decodes to it
	state [][]uint8 // by code, then by the state after
}

func (t *codeTable) encode(b *bitWriter, after, code uint8) uint8 {
	s := t.state[code][after]
	e := &t.dec[s]
	b.add(uint32(after)-uint32(e.base), e.bits)
	return s
}

func newCodeTable(log uint8, dec []fseBaselineEntry, codes int, code func(e fseBaselineEntry) int) *codeTable {
	t := &codeTable{log: log, dec: dec, first: make([]uint8, codes), state: make([][]uint8, codes)}
	for s, e := range dec {
		c := code(e)
		if t.state[c] == nil {
			t.state[c] = make([]uint8, len(dec))
			t.first[c] = uint8(s)
		}
		for v := int(e.base); v < int(e.base)+1<<e.bits; v++ {
			t.state[c][v] = uint8(s)
		}
	}
	return t
}

// lengthOf returns the code of a length table's entry.
func lengthOf(first int, least uint32, base []uint32) func(fseBaselineEntry) int {
	return func(e fseBaselineEntry) int {
		c, _, _ := lengthCode(e.baseline, first, least, base)
		return int(c)
	}
}

var (
	literalCodes = newCodeTable(6, predefinedLiteralTable[:], 36, lengthOf(literalLengthOffset, 0, literalLengthBase))
	matchCodes   = newCodeTable(6, predefinedMatchTable[:], 53, lengthOf(matchLengthOffset, 3, matchLengthBase))
	// An offset's code is how many extra bits it has.
	offsetCodes = newCodeTable(5, predefinedOffsetTable[:], 29, func(e fseBaselineEntry) int { return int(e.basebits) })
)
