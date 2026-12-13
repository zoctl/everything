package gen

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/label"
)

// protoRules adds a proto_library for each directory with .proto files,
// in the repos that don't turn proto off: its srcs are the files, its
// deps the proto_library of each file they import that's in the
// workspace. An import is looked for from its repo's root, as protoc
// reads one with -I at the root, then beside the file that imports it,
// then from the other repos' roots. One found nowhere, like
// google/protobuf/any.proto, is protoc's to find.
func protoRules(w *build.Workspace, inf *build.Inference, c *scanCache) error {
	type protoDir struct {
		repo  *build.Repo
		dir   string
		files []string
	}
	var dirs []*protoDir
	// where finds a file's directory by repo and slash path from its
	// root.
	where := map[*build.Repo]map[string]*protoDir{}
	for _, r := range w.Repos {
		if !r.Lang("proto") {
			continue
		}
		protos, err := w.Protos(r)
		if err != nil {
			return err
		}
		where[r] = map[string]*protoDir{}
		var names []string
		for d := range protos {
			names = append(names, d)
		}
		sort.Strings(names)
		for _, d := range names {
			// Not where Go keeps what isn't code: a package there
			// would take testdata's files from the test that reads
			// them.
			if goSkip(d) || label.ValidPkg(d) != nil {
				continue
			}
			pd := &protoDir{repo: r, dir: d, files: protos[d]}
			dirs = append(dirs, pd)
			for _, f := range pd.files {
				where[r][path.Join(d, f)] = pd
			}
		}
	}
	find := func(from *protoDir, imp string) *protoDir {
		imp = path.Clean(imp)
		if pd := where[from.repo][imp]; pd != nil {
			return pd
		}
		if pd := where[from.repo][path.Join(from.dir, imp)]; pd != nil {
			return pd
		}
		for _, r := range w.Repos {
			if pd := where[r][imp]; pd != nil && r != from.repo {
				return pd
			}
		}
		return nil
	}
	for _, pd := range dirs {
		from := label.Label{Repo: pd.repo.Name, Pkg: pd.dir}
		var deps []string
		for _, f := range pd.files {
			name := filepath.Join(pd.repo.Dir, filepath.FromSlash(pd.dir), f)
			imports, err := c.readProto(name)
			if err != nil {
				inf.Warnings[pd.repo] = append(inf.Warnings[pd.repo], err.Error())
				continue
			}
			for _, imp := range imports {
				if dep := find(pd, imp); dep != nil && dep != pd {
					deps = append(deps, Rel(label.Label{Repo: dep.repo.Name, Pkg: dep.dir, Name: protoName(dep.dir)}, from))
				}
			}
		}
		if inf.Targets[pd.repo] == nil {
			inf.Targets[pd.repo] = map[string][]Rule{}
		}
		inf.Targets[pd.repo][pd.dir] = append(inf.Targets[pd.repo][pd.dir], Rule{
			Kind: build.KindProtoLibrary,
			Name: protoName(pd.dir),
			Srcs: pd.files,
			Deps: sortLabels(deps),
		})
	}
	return nil
}

// protoName names a directory's proto_library: api/v1 has v1_proto, and
// the repo's root proto.
func protoName(dir string) string {
	if dir == "" {
		return "proto"
	}
	return targetName(dir) + "_proto"
}

// protoImports lists the files a .proto file imports.
func protoImports(name string) ([]string, error) {
	src, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var out []string
	toks := protoTokens(src)
	for i := 0; i < len(toks); i++ {
		// A statement starts the file or follows ; or }: import is a
		// fine name for a field otherwise.
		if toks[i] != "import" || (i > 0 && toks[i-1] != ";" && toks[i-1] != "}") {
			continue
		}
		j := i + 1
		if j < len(toks) && (toks[j] == "public" || toks[j] == "weak") {
			j++
		}
		if j >= len(toks) || len(toks[j]) < 2 || (toks[j][0] != '"' && toks[j][0] != '\'') {
			return nil, fmt.Errorf("%s: an import without a file name", name)
		}
		out = append(out, toks[j][1:len(toks[j])-1])
	}
	return out, nil
}

// protoTokens splits proto source into words, strings (with their
// quotes) and single punctuation, without comments.
func protoTokens(src []byte) []string {
	var out []string
	s := string(src)
	for i := 0; i < len(s); {
		ch := s[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			i++
		case strings.HasPrefix(s[i:], "//"):
			if n := strings.IndexByte(s[i:], '\n'); n >= 0 {
				i += n
			} else {
				i = len(s)
			}
		case strings.HasPrefix(s[i:], "/*"):
			if n := strings.Index(s[i+2:], "*/"); n >= 0 {
				i += n + 4
			} else {
				i = len(s)
			}
		case ch == '"' || ch == '\'':
			j := i + 1
			for j < len(s) && s[j] != ch && s[j] != '\n' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				j = len(s) - 1
			}
			out = append(out, s[i:j]+string(ch))
			i = j + 1
		case isWord(ch):
			j := i
			for j < len(s) && isWord(s[j]) {
				j++
			}
			out = append(out, s[i:j])
			i = j
		default:
			out = append(out, s[i:i+1])
			i++
		}
	}
	return out
}

func isWord(ch byte) bool {
	return ch == '_' || ch == '.' || ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}
