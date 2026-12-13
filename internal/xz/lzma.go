package xz

import (
	"encoding/binary"
)

// lzma2 decodes a block's LZMA2 data: chunks of LZMA or of plain
// bytes, over one dictionary.
type lzma2 struct {
	d         dict
	s         lzma
	rc        rangeDec
	needDict  bool // the next chunk has to reset the dictionary
	needProps bool // the next LZMA chunk has to bring its properties
	in, out   []byte
}

func (z *lzma2) start(dictSize int64) {
	if dictSize < 4096 {
		dictSize = 4096
	}
	z.d = dict{buf: z.d.buf[:0], size: int(dictSize)}
	z.needDict, z.needProps = true, true
}

// chunk decodes the next chunk and returns what it holds, nil at the
// end of the data. The bytes are good until the next call.
func (z *lzma2) chunk(in *input) ([]byte, error) {
	ctl, err := in.byte()
	if err != nil {
		return nil, err
	}
	if ctl == 0 {
		return nil, nil
	}
	if ctl >= 0xe0 || ctl == 1 {
		z.needProps, z.needDict = true, false
		z.d.reset()
	} else if z.needDict {
		return nil, errCorrupt
	}
	var hdr [4]byte
	if ctl < 0x80 {
		if ctl > 2 {
			return nil, errCorrupt
		}
		if err := in.full(hdr[:2]); err != nil {
			return nil, err
		}
		z.out = grow(z.out, int(binary.BigEndian.Uint16(hdr[:2]))+1)
		if err := in.full(z.out); err != nil {
			return nil, err
		}
		for _, b := range z.out {
			z.d.put(b)
		}
		return z.out, nil
	}
	if err := in.full(hdr[:]); err != nil {
		return nil, err
	}
	size := int(ctl&0x1f)<<16 | int(binary.BigEndian.Uint16(hdr[:2])) + 1
	comp := int(binary.BigEndian.Uint16(hdr[2:])) + 1
	switch {
	case ctl >= 0xc0:
		p, err := in.byte()
		if err != nil {
			return nil, err
		}
		if !z.s.props(p) {
			return nil, errCorrupt
		}
		z.needProps = false
		z.s.reset()
	case z.needProps:
		return nil, errCorrupt
	case ctl >= 0xa0:
		z.s.reset()
	}
	z.in = grow(z.in, comp)
	if err := in.full(z.in); err != nil {
		return nil, err
	}
	z.out = grow(z.out, size)
	if !z.rc.init(z.in) || !z.s.decode(&z.rc, &z.d, z.out) {
		return nil, errCorrupt
	}
	return z.out, nil
}

func grow(b []byte, n int) []byte {
	if cap(b) < n {
		return make([]byte, n)
	}
	return b[:n]
}

// dict is the dictionary: the last size bytes written, in a ring that
// grows to size as it fills.
type dict struct {
	buf   []byte
	size  int
	pos   int
	full  int    // how far back a match can reach
	total uint32 // written since the last reset, for the position bits
}

func (d *dict) reset() { d.pos, d.full, d.total = 0, 0, 0 }

func (d *dict) put(b byte) {
	if d.pos == len(d.buf) {
		if len(d.buf) < d.size {
			n := max(2*len(d.buf), 1<<16)
			if n > d.size {
				n = d.size
			}
			if n <= cap(d.buf) {
				d.buf = d.buf[:n]
			} else {
				nb := make([]byte, n)
				copy(nb, d.buf)
				d.buf = nb
			}
		} else {
			d.pos = 0
		}
	}
	d.buf[d.pos] = b
	d.pos++
	if d.full < d.size {
		d.full++
	}
	d.total++
}

// get returns the byte dist back, 1 being the last one written.
func (d *dict) get(dist uint32) byte {
	i := d.pos - int(dist)
	if i < 0 {
		i += len(d.buf)
	}
	return d.buf[i]
}

// rangeDec is LZMA's range decoder over one chunk's bytes.
type rangeDec struct {
	in        []byte
	pos       int
	rng, code uint32
	over      bool // it read past the end
}

func (r *rangeDec) init(in []byte) bool {
	if len(in) < 5 || in[0] != 0 {
		return false
	}
	r.in, r.pos, r.rng, r.over = in, 5, 0xffffffff, false
	r.code = binary.BigEndian.Uint32(in[1:5])
	return true
}

func (r *rangeDec) normalize() {
	if r.rng < 1<<24 {
		r.rng <<= 8
		var b byte
		if r.pos < len(r.in) {
			b = r.in[r.pos]
		} else {
			r.over = true
		}
		r.pos++
		r.code = r.code<<8 | uint32(b)
	}
}

func (r *rangeDec) bit(p *uint16) uint32 {
	bound := (r.rng >> 11) * uint32(*p)
	if r.code < bound {
		r.rng = bound
		*p += (2048 - *p) >> 5
		r.normalize()
		return 0
	}
	r.rng -= bound
	r.code -= bound
	*p -= *p >> 5
	r.normalize()
	return 1
}

func (r *rangeDec) direct(n uint32) uint32 {
	var res uint32
	for ; n > 0; n-- {
		r.rng >>= 1
		r.code -= r.rng
		t := 0 - (r.code >> 31)
		r.code += r.rng & t
		r.normalize()
		res = res<<1 + t + 1
	}
	return res
}

func (r *rangeDec) tree(probs []uint16, n uint) uint32 {
	m := uint32(1)
	for i := uint(0); i < n; i++ {
		m = m<<1 | r.bit(&probs[m])
	}
	return m - 1<<n
}

func (r *rangeDec) reverse(probs []uint16, n uint32) uint32 {
	m, sym := uint32(1), uint32(0)
	for i := uint32(0); i < n; i++ {
		b := r.bit(&probs[m])
		m = m<<1 | b
		sym |= b << i
	}
	return sym
}

type lenDec struct {
	choice, choice2 uint16
	low, mid        [16][8]uint16
	high            [256]uint16
}

func (l *lenDec) reset() {
	l.choice, l.choice2 = 1024, 1024
	for i := range l.low {
		fill(l.low[i][:])
		fill(l.mid[i][:])
	}
	fill(l.high[:])
}

func (l *lenDec) decode(r *rangeDec, posState uint32) uint32 {
	if r.bit(&l.choice) == 0 {
		return r.tree(l.low[posState][:], 3)
	}
	if r.bit(&l.choice2) == 0 {
		return 8 + r.tree(l.mid[posState][:], 3)
	}
	return 16 + r.tree(l.high[:], 8)
}

func fill(p []uint16) {
	for i := range p {
		p[i] = 1024
	}
}

// lzma is the LZMA decoder's state between chunks.
type lzma struct {
	lc, lp, pb uint32
	state      uint32
	rep        [4]uint32
	isMatch    [12 << 4]uint16
	isRep      [12]uint16
	isRepG0    [12]uint16
	isRepG1    [12]uint16
	isRepG2    [12]uint16
	isRep0Long [12 << 4]uint16
	posSlot    [4][64]uint16
	posSpecial [115]uint16
	align      [16]uint16
	length     lenDec
	repLength  lenDec
	lit        []uint16
}

func (s *lzma) props(p byte) bool {
	if p > 4*5*9+4*9+8 {
		return false
	}
	s.lc = uint32(p % 9)
	p /= 9
	s.lp, s.pb = uint32(p%5), uint32(p/5)
	return s.lc+s.lp <= 4
}

func (s *lzma) reset() {
	s.state, s.rep = 0, [4]uint32{}
	fill(s.isMatch[:])
	fill(s.isRep[:])
	fill(s.isRepG0[:])
	fill(s.isRepG1[:])
	fill(s.isRepG2[:])
	fill(s.isRep0Long[:])
	for i := range s.posSlot {
		fill(s.posSlot[i][:])
	}
	fill(s.posSpecial[:])
	fill(s.align[:])
	s.length.reset()
	s.repLength.reset()
	n := 0x300 << (s.lc + s.lp)
	if cap(s.lit) < n {
		s.lit = make([]uint16, n)
	}
	s.lit = s.lit[:n]
	fill(s.lit)
}

// decode fills out from r, false when the chunk isn't LZMA that ends
// where out and its own bytes do.
func (s *lzma) decode(r *rangeDec, d *dict, out []byte) bool {
	posMask, lpMask := uint32(1)<<s.pb-1, uint32(1)<<s.lp-1
	n := 0
	for n < len(out) {
		posState := d.total & posMask
		if r.bit(&s.isMatch[s.state<<4+posState]) == 0 {
			var prev byte
			if d.full > 0 {
				prev = d.get(1)
			}
			probs := s.lit[0x300*((d.total&lpMask)<<s.lc+uint32(prev)>>(8-s.lc)):]
			sym := uint32(1)
			if s.state >= 7 {
				if int64(s.rep[0]) >= int64(d.full) {
					return false
				}
				match := uint32(d.get(s.rep[0] + 1))
				for sym < 0x100 {
					mbit := match >> 7 & 1
					match <<= 1
					bit := r.bit(&probs[(1+mbit)<<8+sym])
					sym = sym<<1 | bit
					if mbit != bit {
						break
					}
				}
			}
			for sym < 0x100 {
				sym = sym<<1 | r.bit(&probs[sym])
			}
			d.put(byte(sym))
			out[n] = byte(sym)
			n++
			switch {
			case s.state < 4:
				s.state = 0
			case s.state < 10:
				s.state -= 3
			default:
				s.state -= 6
			}
			continue
		}
		var length uint32
		if r.bit(&s.isRep[s.state]) != 0 {
			if r.bit(&s.isRepG0[s.state]) == 0 {
				if r.bit(&s.isRep0Long[s.state<<4+posState]) == 0 {
					s.state = after(s.state, 9)
					if int64(s.rep[0]) >= int64(d.full) {
						return false
					}
					b := d.get(s.rep[0] + 1)
					d.put(b)
					out[n] = b
					n++
					continue
				}
			} else {
				var dist uint32
				if r.bit(&s.isRepG1[s.state]) == 0 {
					dist = s.rep[1]
				} else {
					if r.bit(&s.isRepG2[s.state]) == 0 {
						dist = s.rep[2]
					} else {
						dist, s.rep[3] = s.rep[3], s.rep[2]
					}
					s.rep[2] = s.rep[1]
				}
				s.rep[1], s.rep[0] = s.rep[0], dist
			}
			length = s.repLength.decode(r, posState)
			s.state = after(s.state, 8)
		} else {
			s.rep[3], s.rep[2], s.rep[1] = s.rep[2], s.rep[1], s.rep[0]
			length = s.length.decode(r, posState)
			s.state = after(s.state, 7)
			s.rep[0] = s.distance(r, length)
		}
		length += 2
		// A distance of all ones is LZMA's end marker, which LZMA2
		// doesn't use; it's too far back like any other.
		if int64(s.rep[0]) >= int64(d.full) || int(length) > len(out)-n {
			return false
		}
		for ; length > 0; length-- {
			b := d.get(s.rep[0] + 1)
			d.put(b)
			out[n] = b
			n++
		}
	}
	return !r.over && r.pos == len(r.in) && r.code == 0
}

// after is the state after a match (7), a rep (8) or a short rep (9).
func after(state, to uint32) uint32 {
	if state < 7 {
		return to
	}
	if to == 7 {
		return 10
	}
	return 11
}

func (s *lzma) distance(r *rangeDec, length uint32) uint32 {
	if length > 3 {
		length = 3
	}
	slot := r.tree(s.posSlot[length][:], 6)
	if slot < 4 {
		return slot
	}
	bits := slot>>1 - 1
	dist := (2 | slot&1) << bits
	if slot < 14 {
		return dist + r.reverse(s.posSpecial[dist-slot:], bits)
	}
	dist += r.direct(bits-4) << 4
	return dist + r.reverse(s.align[:], 4)
}
