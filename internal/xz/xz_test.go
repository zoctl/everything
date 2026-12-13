package xz

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

// The files in testdata come from Python's lzma module, which is
// liblzma: text and noise long enough for several chunks, plain ones
// among them, each kind of check, two streams with padding between,
// and a 4 KiB dictionary with other literal and position bits.
func TestReader(t *testing.T) {
	small := strings.Repeat("hello, xz\n", 20)
	sum := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	for _, tc := range []struct {
		file string
		size int
		sum  string
	}{
		{"big.xz", 5767939, "38ffb9420a3bbf6208771e16d3180fcb2e4a25d1ff0e627a45b157c2ec60013a"},
		{"smalldict.xz", 260000, "8bea8888411b7004150c9f05554648f6a8a6b359321ea3800d2327109e9ddf6f"},
		{"crc32.xz", 200, sum([]byte(small))},
		{"sha256.xz", 200, sum([]byte(small))},
		{"none.xz", 200, sum([]byte(small))},
		{"two.xz", 215, sum([]byte(small + small[:15]))},
		{"empty.xz", 0, sum(nil)},
	} {
		src, err := os.ReadFile(filepath.Join("testdata", tc.file))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(NewReader(bytes.NewReader(src)))
		if err != nil {
			t.Errorf("%s: %v", tc.file, err)
			continue
		}
		if len(got) != tc.size || sum(got) != tc.sum {
			t.Errorf("%s: %d bytes with sha256 %s, want %d with %s", tc.file, len(got), sum(got), tc.size, tc.sum)
		}
		// A byte at a time, the same.
		if len(src) < 1000 {
			slow, err := io.ReadAll(iotest.OneByteReader(NewReader(iotest.OneByteReader(bytes.NewReader(src)))))
			if err != nil || !bytes.Equal(slow, got) {
				t.Errorf("%s a byte at a time: %d bytes, %v", tc.file, len(slow), err)
			}
		}
	}
}

func TestBadInput(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("testdata", "crc32.xz"))
	if err != nil {
		t.Fatal(err)
	}
	read := func(b []byte) error {
		_, err := io.ReadAll(NewReader(bytes.NewReader(b)))
		return err
	}
	// Cut short anywhere, it's an error and never a short read.
	for n := 0; n < len(src); n++ {
		if err := read(src[:n]); err == nil {
			t.Errorf("the first %d of %d bytes read without an error", n, len(src))
		}
	}
	// So is any byte changed: the header, the data, the check, the
	// index and the footer are all summed.
	for i := range src {
		bad := append([]byte(nil), src...)
		bad[i] ^= 0x40
		if err := read(bad); err == nil {
			t.Errorf("byte %d of %d changed and it read without an error", i, len(src))
		}
	}
	if err := read([]byte("not an xz file at all")); err == nil || !strings.Contains(err.Error(), "not an xz file") {
		t.Errorf("text: %v", err)
	}
	delta, err := os.ReadFile(filepath.Join("testdata", "delta.xz"))
	if err != nil {
		t.Fatal(err)
	}
	if err := read(delta); err == nil || !strings.Contains(err.Error(), "filter besides LZMA2") {
		t.Errorf("a delta filter: %v", err)
	}
}

func FuzzReader(f *testing.F) {
	for _, name := range []string{"crc32.xz", "two.xz", "empty.xz"} {
		src, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(src)
	}
	f.Fuzz(func(t *testing.T, src []byte) {
		io.Copy(io.Discard, io.LimitReader(NewReader(bytes.NewReader(src)), 1<<22))
	})
}
