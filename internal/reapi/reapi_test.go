package reapi

import (
	"encoding/hex"
	"reflect"
	"testing"
	"time"
)

func TestEmptyDirectory(t *testing.T) {
	// REAPI's empty directory is the empty blob.
	d := DigestOf((&Directory{}).Marshal())
	if want := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855/0"; d.String() != want {
		t.Errorf("empty directory = %s, want %s", d, want)
	}
}

func TestWire(t *testing.T) {
	d := Digest{Hash: "ab", Size: 300}
	tests := []struct {
		name string
		got  []byte
		want string
	}{
		{"digest", d.Marshal(), "0a02616210ac02"},
		{"directory", (&Directory{
			Files:       []FileNode{{Name: "f", Digest: d, Executable: true}},
			Directories: []DirectoryNode{{Name: "d", Digest: d}},
		}).Marshal(), "0a0e0a016612070a026162" + "10ac022001" + "120c0a016412070a026162" + "10ac02"},
		{"command", (&Command{
			Arguments:        []string{"sh", ""},
			Env:              []EnvVar{{Name: "A", Value: ""}},
			WorkingDirectory: "pkg",
			OutputPaths:      []string{"out"},
		}).Marshal(), "0a0273680a00" + "12030a0141" + "3203706b67" + "3a036f7574"},
		{"platform", (&Command{Platform: Platform{{Name: "OSFamily", Value: "linux"}}}).Marshal(),
			"2a13" + "0a11" + "0a084f5346616d696c79" + "12056c696e7578"},
		{"action", (&Action{CommandDigest: d, InputRootDigest: d, Timeout: 1500 * time.Millisecond}).Marshal(),
			"0a07" + "0a02616210ac02" + "1207" + "0a02616210ac02" + "3208" + "0801" + "1080cab5ee01"},
	}
	for _, tt := range tests {
		if got := hex.EncodeToString(tt.got); got != tt.want {
			t.Errorf("%s = %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestActionResultRoundTrip(t *testing.T) {
	r := &ActionResult{
		OutputFiles: []OutputFile{
			{Path: "bin/x", Digest: DigestOf([]byte("x")), Executable: true},
			{Path: "y.txt", Digest: DigestOf(nil)},
		},
		ExitCode:     3,
		StdoutDigest: DigestOf([]byte("out")),
		StderrDigest: DigestOf([]byte("err")),
	}
	got, err := UnmarshalActionResult(r.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, r) {
		t.Errorf("round trip = %+v, want %+v", got, r)
	}
	if _, err := UnmarshalActionResult([]byte{0x12, 0x05, 0x0a}); err == nil {
		t.Error("truncated message decoded")
	}
}
