package oar

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Search tools (Config.Search): grep and glob beside bash, read, edit and
// write, for an agent that works in a repo. Both go through
// the guard: folders outside it and secrets files are never listed.

// globMost is how many paths glob gives at most.
const globMost = 200

func globTool(g Guard) Tool {
	return Tool{
		Def: ToolDef{Name: "glob", Description: "Find files by name pattern in a folder (default: the working folder): * and ? within a name, ** for any folders, {a,b} for either (\"**/*.go\", \"cmd/*_test.go\"). A pattern without / matches file names in any folder. Paths come relative to the working folder, sorted.",
			InputSchema: schema(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"}},"required":["pattern"]}`)},
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			var in struct{ Pattern, Path string }
			if err := decode(input, &in); err != nil {
				return "", err
			}
			pat := strings.TrimSpace(filepath.ToSlash(in.Pattern))
			if pat == "" {
				return "", errors.New("no pattern given")
			}
			re, err := globRegexp(pat)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			root, err := g.Path(in.Path, false)
			if err != nil {
				return "", err
			}
			const files = 50000
			var hits []string
			seen := 0
			stop := errors.New("enough")
			err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil {
					return nil
				}
				if d.IsDir() {
					if p != root && (grepSkip[d.Name()] || g.secret(p)) {
						return filepath.SkipDir
					}
					return nil
				}
				if seen++; seen > files {
					return stop
				}
				if g.secret(p) {
					return nil
				}
				rel, rerr := filepath.Rel(root, p)
				if rerr != nil {
					return nil
				}
				if re.MatchString(filepath.ToSlash(rel)) {
					hits = append(hits, g.rel(p))
					if len(hits) >= globMost {
						return stop
					}
				}
				return nil
			})
			if err != nil && err != stop {
				return strings.Join(hits, "\n"), err
			}
			if len(hits) == 0 {
				return "(no files match)", nil
			}
			sort.Strings(hits)
			out := strings.Join(hits, "\n")
			if len(hits) >= globMost || seen > files {
				out += "\n[stopped there: narrow the pattern or the path]"
			}
			return out, nil
		},
	}
}

// globRegexp is a glob pattern as a regular expression over a slash path:
// ** any folders, * and ? within one name, {a,b} either. A pattern without
// a slash matches the name in any folder.
func globRegexp(pat string) (*regexp.Regexp, error) {
	if !strings.Contains(pat, "/") {
		pat = "**/" + pat
	}
	pat = strings.TrimPrefix(pat, "./")
	var b strings.Builder
	b.WriteString("^")
	depth := 0
	for i := 0; i < len(pat); i++ {
		c := pat[i]
		switch {
		case c == '*' && strings.HasPrefix(pat[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case c == '*' && strings.HasPrefix(pat[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '{':
			depth++
			b.WriteString("(?:")
		case c == '}' && depth > 0:
			depth--
			b.WriteString(")")
		case c == ',' && depth > 0:
			b.WriteString("|")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if depth > 0 {
		return nil, errors.New("the pattern is not valid: a { is not closed")
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
