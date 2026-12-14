// Copyright 2026 Zoxobit LLC
// SPDX-License-Identifier: Apache-2.0

package zstd

import (
	"bytes"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func compress(t testing.TB, data []byte, piece int) []byte {
	t.Helper()
	var out bytes.Buffer
	w := NewWriter(&out)
	for len(data) > 0 {
		n := min(piece, len(data))
		if _, err := w.Write(data[:n]); err != nil {
			t.Fatal(err)
		}
		data = data[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// samples are data of every kind the writer treats differently: none,
// too little to match, runs, text, noise, matches a long way back, and
// more than two windows so the history slides.
func samples() map[string][]byte {
	r := rand.New(rand.NewSource(1))
	noise := func(n int) []byte {
		b := make([]byte, n)
		r.Read(b)
		return b
	}
	text := []byte(strings.Repeat("the quick brown fox jumps over the lazy dog, and again: ", 9000))
	far := append(noise(300<<10), make([]byte, 0, 1<<20)...)
	far = append(far, far[:200<<10]...)
	far = append(far, noise(900<<10)...)
	far = append(far, far[100<<10:300<<10]...)
	var mixed []byte
	for len(mixed) < 3<<20 {
		switch r.Intn(4) {
		case 0:
			mixed = append(mixed, noise(r.Intn(5000))...)
		case 1:
			mixed = append(mixed, bytes.Repeat([]byte{byte(r.Intn(256))}, r.Intn(70000))...)
		case 2:
			at := r.Intn(len(mixed) + 1)
			mixed = append(mixed, mixed[at:min(len(mixed), at+r.Intn(200000))]...)
		case 3:
			mixed = append(mixed, text[:r.Intn(3000)]...)
		}
	}
	return map[string][]byte{
		"nothing": nil,
		"a byte":  {7},
		"three":   []byte("abc"),
		"short":   []byte("abcabcabcabcabcabc"),
		"zeros":   make([]byte, 400<<10),
		"a block": bytes.Repeat([]byte("0123456789abcdef"), blockSize/16),
		"text":    text,
		"noise":   noise(300 << 10),
		"far":     far,
		"mixed":   mixed,
	}
}

func TestWriter(t *testing.T) {
	for name, data := range samples() {
		for _, piece := range []int{1 << 30, 4097} {
			z := compress(t, data, piece)
			got, err := io.ReadAll(NewReader(bytes.NewReader(z)))
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("%s in pieces of %d: %d bytes came back as %d: %v", name, piece, len(data), len(got), err)
			}
			if len(z) > len(data)+len(data)/1000+16 {
				t.Errorf("%s: %d bytes grew to %d", name, len(data), len(z))
			}
		}
	}
	for _, name := range []string{"zeros", "text", "a block"} {
		data := samples()[name]
		if z := compress(t, data, 1<<30); len(z) > len(data)/20 {
			t.Errorf("%s: %d bytes only shrank to %d", name, len(data), len(z))
		}
	}
	w := NewWriter(io.Discard)
	w.Close()
	if _, err := w.Write([]byte("x")); err == nil {
		t.Error("a write after Close worked")
	}
}

// TestZstd checks both ways against the zstd command, where there is
// one: its frames have what the Writer's don't.
func TestZstd(t *testing.T) {
	zstd, err := exec.LookPath("zstd")
	if err != nil {
		t.Skip("no zstd command")
	}
	dir := t.TempDir()
	for name, data := range samples() {
		name = strings.ReplaceAll(name, " ", "-")
		raw, z := filepath.Join(dir, name), filepath.Join(dir, name+".zst")
		if err := os.WriteFile(z, compress(t, data, 1<<30), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(zstd, "-d", "-q", "-o", raw, z).CombinedOutput(); err != nil {
			t.Errorf("%s: zstd -d: %v\n%s", name, err, out)
			continue
		}
		if got, err := os.ReadFile(raw); err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s: zstd read %d bytes back as %d: %v", name, len(data), len(got), err)
		}
		for _, level := range []string{"-1", "-19"} {
			os.Remove(z)
			if out, err := exec.Command(zstd, level, "-q", "-o", z, raw).CombinedOutput(); err != nil {
				t.Fatalf("%s: zstd %s: %v\n%s", name, level, err, out)
			}
			f, err := os.Open(z)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(NewReader(f))
			f.Close()
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("%s from zstd %s: %d bytes came back as %d: %v", name, level, len(data), len(got), err)
			}
		}
	}
}

// TestReader reads a frame the zstd command made at its highest level,
// kept here for where there's no command.
func TestReader(t *testing.T) {
	want, err := os.ReadFile("testdata/license.txt")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("testdata/license.txt.zst")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := io.ReadAll(NewReader(f))
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("%d bytes came back as %d: %v", len(want), len(got), err)
	}
	if _, err := io.ReadAll(NewReader(strings.NewReader("not zstd at all"))); err == nil {
		t.Error("what isn't zstd was read")
	}
	z := compress(t, want, 1<<30)
	if _, err := io.ReadAll(NewReader(bytes.NewReader(z[:len(z)/2]))); err == nil {
		t.Error("half a frame was read")
	}
}

func BenchmarkWriter(b *testing.B) {
	data := samples()["mixed"]
	b.SetBytes(int64(len(data)))
	for i := 0; i < b.N; i++ {
		w := NewWriter(io.Discard)
		w.Write(data)
		w.Close()
	}
}

// FuzzWriter checks that whatever goes in comes back out of the
// Reader, in one piece and in small ones, repeated so matches reach
// back across blocks.
func FuzzWriter(f *testing.F) {
	f.Add([]byte(nil), uint8(0), uint16(0))
	f.Add([]byte("a"), uint8(1), uint16(1))
	f.Add([]byte("abcabcabcabcabcabcabd"), uint8(200), uint16(7))
	f.Add(bytes.Repeat([]byte{0}, 5000), uint8(60), uint16(4097))
	f.Fuzz(func(t *testing.T, data []byte, repeat uint8, piece uint16) {
		in := bytes.Repeat(data, int(repeat)+1)
		if len(in) > 3<<20 {
			in = in[:3<<20]
		}
		var z bytes.Buffer
		w := NewWriter(&z)
		for rest := in; len(rest) > 0; {
			n := len(rest)
			if piece > 0 {
				n = min(n, int(piece))
			}
			if _, err := w.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(NewReader(&z))
		if err != nil || !bytes.Equal(got, in) {
			t.Fatalf("%d bytes came back as %d: %v", len(in), len(got), err)
		}
	})
}
