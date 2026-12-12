package build

import (
	"strings"
	"testing"
)

func TestRequiredVersion(t *testing.T) {
	defer func(v string) { Version = v }(Version)
	for _, c := range []struct {
		have, need string
		err        string // "" for none
	}{
		{"v0.5.0", ">= 0.5.0", ""},
		{"v0.5.0", "0.5", ""},
		{"v0.4.0-3-gabc1234", ">= 0.4.0, < 0.5", ""},
		{"v0.4.9", ">= 0.5.0", "needs everything >= 0.5.0, and this one is v0.4.9"},
		{"v0.5.2", "~> 0.5", ""},
		{"v1.0.0", "~> 0.5", "Wrong everything version"},
		{"v0.5.2", "~> 0.5.1", ""},
		{"v0.6.0", "~> 0.5.1", "Wrong everything version"},
		{"v0.5.0", "!= 0.5.0", "Wrong everything version"},
		{"v0.5.0", "> 0.4, <= 0.5.0", ""},
		{"dev", ">= 9", ""},
		{"abc1234", ">= 9", ""},
		{"v0.5.0", "latest", "isn't a version constraint"},
		{"dev", ">= 0.x", "isn't a version constraint"},
		{"v0.5.0", "~> 1", "needs a minor version"},
	} {
		Version = c.have
		dir := writeTree(t, map[string]string{"everything.hcl": `required_version = "` + c.need + `"`})
		w, diags := Load(dir)
		got := ""
		if diags.HasErrors() {
			got = diagText(w, diags)
		}
		if (c.err == "") != (got == "") || !strings.Contains(got, c.err) {
			t.Errorf("%s with %q: %q, want %q", c.have, c.need, got, c.err)
		}
	}
}
