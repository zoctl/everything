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
		{"symlinks", (&Directory{Symlinks: []SymlinkNode{{Name: "l", Target: "f"}}}).Marshal(), "1a060a016c120166"},
		{"output symlinks", (&ActionResult{OutputSymlinks: []OutputSymlink{{Path: "l", Target: "f"}}}).Marshal(), "62060a016c120166"},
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
		OutputSymlinks: []OutputSymlink{{Path: "l", Target: "bin/x"}, {Path: "to/dir", Target: "../bin"}},
		ExitCode:       3,
		StdoutDigest:   DigestOf([]byte("out")),
		StderrDigest:   DigestOf([]byte("err")),
	}
	got, err := UnmarshalActionResult(r.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, r) {
		t.Errorf("round trip = %+v, want %+v", got, r)
	}
	// What older servers send instead: output_file_symlinks and
	// output_directory_symlinks. Beside output_symlinks they're the
	// same links again.
	old := []byte{0x52, 0x06, 0x0a, 0x01, 'a', 0x12, 0x01, 'f', 0x5a, 0x06, 0x0a, 0x01, 'b', 0x12, 0x01, 'd'}
	if got, err := UnmarshalActionResult(old); err != nil || !reflect.DeepEqual(got.OutputSymlinks, []OutputSymlink{{Path: "a", Target: "f"}, {Path: "b", Target: "d"}}) {
		t.Errorf("the older symlink fields = %+v, %v", got, err)
	}
	both := append(old, 0x62, 0x06, 0x0a, 0x01, 'a', 0x12, 0x01, 'f')
	if got, err := UnmarshalActionResult(both); err != nil || !reflect.DeepEqual(got.OutputSymlinks, []OutputSymlink{{Path: "a", Target: "f"}}) {
		t.Errorf("both symlink fields = %+v, %v", got, err)
	}
	if _, err := UnmarshalActionResult([]byte{0x12, 0x05, 0x0a}); err == nil {
		t.Error("truncated message decoded")
	}
}

func TestDecode(t *testing.T) {
	d := DigestOf([]byte("x"))
	dir := &Directory{
		Files:       []FileNode{{Name: "a", Digest: d}, {Name: "b", Digest: d, Executable: true}},
		Directories: []DirectoryNode{{Name: "sub", Digest: d}},
		Symlinks:    []SymlinkNode{{Name: "l", Target: "sub/x"}},
	}
	gotDir, err := UnmarshalDirectory(dir.Marshal())
	if err != nil || !reflect.DeepEqual(gotDir, dir) {
		t.Errorf("directory = %+v, %v; want %+v", gotDir, err, dir)
	}
	cmd := &Command{
		Arguments:        []string{"/bin/sh", "-c", "x"},
		Env:              []EnvVar{{Name: "A", Value: "1"}, {Name: "B", Value: ""}},
		Platform:         Platform{{Name: "ISA", Value: "arm-a64"}, {Name: "OSFamily", Value: "linux"}},
		WorkingDirectory: "pkg",
		OutputPaths:      []string{"a", "b"},
	}
	gotCmd, err := UnmarshalCommand(cmd.Marshal())
	if err != nil || !reflect.DeepEqual(gotCmd, cmd) {
		t.Errorf("command = %+v, %v; want %+v", gotCmd, err, cmd)
	}
	act := &Action{CommandDigest: d, InputRootDigest: d, Timeout: 90*time.Second + 5, DoNotCache: true, Platform: cmd.Platform}
	gotAct, err := UnmarshalAction(act.Marshal())
	if err != nil || !reflect.DeepEqual(gotAct, act) {
		t.Errorf("action = %+v, %v; want %+v", gotAct, err, act)
	}
}

func TestTree(t *testing.T) {
	x, y := DigestOf([]byte("x")), DigestOf([]byte("y"))
	deep := &Directory{Files: []FileNode{{Name: "y", Digest: y, Executable: true}}, Symlinks: []SymlinkNode{{Name: "l", Target: "y"}}}
	sub := &Directory{Directories: []DirectoryNode{{Name: "deep", Digest: DigestOf(deep.Marshal())}}}
	tree := &Tree{
		Root: &Directory{
			Files:       []FileNode{{Name: "x", Digest: x}},
			Directories: []DirectoryNode{{Name: "sub", Digest: DigestOf(sub.Marshal())}, {Name: "gone", Digest: x}},
		},
		Children: []*Directory{sub, deep},
	}
	got, err := UnmarshalTree(tree.Marshal())
	if err != nil || !reflect.DeepEqual(got, tree) {
		t.Fatalf("tree = %+v, %v", got, err)
	}
	files := map[string]bool{}
	got.Walk(func(p string, n FileNode) { files[p] = n.Executable }, func(string, SymlinkNode) {})
	if want := map[string]bool{"x": false, "sub/deep/y": true}; !reflect.DeepEqual(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
	links := map[string]string{}
	got.Walk(func(string, FileNode) {}, func(p string, n SymlinkNode) { links[p] = n.Target })
	if want := map[string]string{"sub/deep/l": "y"}; !reflect.DeepEqual(links, want) {
		t.Errorf("symlinks = %v, want %v", links, want)
	}
	r := &ActionResult{OutputDirectories: []OutputDirectory{{Path: "d", Tree: x}}}
	back, err := UnmarshalActionResult(r.Marshal())
	if err != nil || !reflect.DeepEqual(back, r) {
		t.Errorf("result = %+v, %v", back, err)
	}
}

// A tree is laid out on disk from its names, by whoever a cache or a
// worker hands it to: Walk refuses the ones that wouldn't stay where
// they're put, and the one that's small and walks out without end.
func TestTreeRefused(t *testing.T) {
	x := DigestOf([]byte("x"))
	for name, root := range map[string]*Directory{
		"dots":       {Files: []FileNode{{Name: "..", Digest: x}}},
		"a path":     {Files: []FileNode{{Name: "../../x", Digest: x}}},
		"no name":    {Symlinks: []SymlinkNode{{Name: "", Target: "x"}}},
		"a dir path": {Directories: []DirectoryNode{{Name: "a/b", Digest: x}}},
		"twice":      {Files: []FileNode{{Name: "a", Digest: x}}, Symlinks: []SymlinkNode{{Name: "a", Target: "x"}}},
		"link, dir":  {Symlinks: []SymlinkNode{{Name: "a", Target: ".."}}, Directories: []DirectoryNode{{Name: "a", Digest: x}}},
	} {
		tree := &Tree{Root: root}
		if err := tree.Walk(func(string, FileNode) {}, func(string, SymlinkNode) {}); err == nil {
			t.Errorf("%s: walked", name)
		}
	}
	// Forty levels of the same directory under two names: 2^40 files
	// in a few kilobytes.
	dir := &Directory{Files: []FileNode{{Name: "f", Digest: x}}}
	tree := &Tree{}
	for i := 0; i < 40; i++ {
		tree.Children = append(tree.Children, dir)
		d := DigestOf(dir.Marshal())
		dir = &Directory{Directories: []DirectoryNode{{Name: "a", Digest: d}, {Name: "b", Digest: d}}}
	}
	tree.Root = dir
	n := 0
	err := tree.Walk(func(string, FileNode) { n++ }, func(string, SymlinkNode) {})
	if err == nil || n > MaxTreeFiles {
		t.Errorf("walked %d files: %v", n, err)
	}
	dirs := 0
	tree.Dirs(func(*Directory) { dirs++ })
	if dirs != 41 {
		t.Errorf("Dirs called %d times, want 41", dirs)
	}
}
