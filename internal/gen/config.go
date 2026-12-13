package gen

import (
	"sort"

	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/gc"
)

const (
	configHeader = "# This repo's root for everything, which made this file. everything's\n# docs/workspace.md has the format.\n\n"
	lockedHeader = "# This repo's root for everything, which made this file. everything's\n# docs/workspace.md has the format; " + build.LockFile + " holds the\n# toolchains' sums.\n\n"
)

// cacheComment goes over the cache block Config writes.
const cacheComment = "# The cache's limits; dir moves it out of the user cache directory. The\n# environment wins over each: EVERYTHING_CACHE_SIZE, EVERYTHING_CACHE_AGE\n# and EVERYTHING_CACHE.\n"

// Config returns a new everything.hcl: required_version for the running
// everything's minor version, when it has one, a cache block with the
// default limits, there to be changed, and a toolchain block for each
// of toolchains, name to version ("" for none, which for go means the
// newest).
func Config(toolchains map[string]string) []byte {
	f := hclwrite.NewEmptyFile()
	body := f.Body()
	if rv := build.RequiredVersion(); rv != "" {
		body.SetAttributeValue("required_version", cty.StringVal(rv))
		body.AppendNewline()
	}
	body.AppendUnstructuredTokens(hclwrite.Tokens{{Type: hclsyntax.TokenComment, Bytes: []byte(cacheComment)}})
	c := body.AppendNewBlock("cache", nil).Body()
	c.SetAttributeValue("size", cty.StringVal(gc.DefaultSize))
	c.SetAttributeValue("age", cty.StringVal(gc.DefaultAge))
	var names []string
	for n := range toolchains {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		body.AppendNewline()
		b := body.AppendNewBlock("toolchain", []string{n}).Body()
		if v := toolchains[n]; v != "" {
			b.SetAttributeValue("version", cty.StringVal(v))
		}
	}
	header := configHeader
	if len(names) > 0 {
		header = lockedHeader
	}
	return hclwrite.Format(append([]byte(header), f.Bytes()...))
}
