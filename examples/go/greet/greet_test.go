package greet

import (
	"os"
	"strings"
	"testing"
)

func TestGreet(t *testing.T) {
	names, err := os.ReadFile("testdata/names.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range strings.Fields(string(names)) {
		if got := Greet(n); got != "Hello, "+n {
			t.Errorf("Greet(%q) = %q", n, got)
		}
	}
}
