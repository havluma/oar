package oar

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Read-only tools (Config.ReadOnly): an agent that only looks. read, ls,
// grep and git (log, status, diff) inside the guard's folders; no shell,
// no writing, nothing on the network (a small local model runs well on them).

// ReadOnlyMax is how much one tool result of a read-only agent holds at
// most (a small local model has a small context).
const ReadOnlyMax = 8 << 10

// ReadOnlyNames are the read-only tools, in the order they are offered.
var ReadOnlyNames = []string{"read", "ls", "grep", "git"}

// ReadOnlyTools are the tools of an agent that only looks: read, ls, grep
// and git (log, status, diff), all through g (paths outside its folders
// and secrets files are refused). None of them writes, runs a shell or
// reaches the network.
func ReadOnlyTools(g Guard) []Tool {
	return []Tool{noBash(readTool(g)), lsTool(g), grepTool(g), gitTool(g)}
}

// noBash points read's hints at the read-only tools (there is no bash),
// with a short description (no pictures: a small model sees words).
func noBash(t Tool) Tool {
	t.Def.Description = "Read a text file; offset/limit (lines) for a part."
	t.Def.InputSchema = schema(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"number"},"limit":{"type":"number"}},"required":["path"]}`)
	run := t.Run
	hint := strings.NewReplacer("(use bash ls)", "(use ls)", "with bash (head, sed -n, grep)", "with offset/limit, or grep")
	t.Run = func(ctx context.Context, input json.RawMessage) (string, error) {
		out, err := run(ctx, input)
		if err != nil {
			err = errors.New(hint.Replace(err.Error()))
		}
		return out, err
	}
	return t
}

// clipped keeps a tool's result within max bytes.
func clipped(t Tool, max int) Tool {
	run := t.Run
	t.See = nil // a small model sees words, not pictures
	t.Run = func(ctx context.Context, input json.RawMessage) (string, error) {
		out, err := run(ctx, input)
		if len(out) > max {
			out = out[:runeStart(out, max)] + "\n[cut: ask for less (a section, offset/limit, a narrower pattern)]"
		}
		return out, err
	}
	return t
}

func lsTool(g Guard) Tool {
	return Tool{
		Def: ToolDef{Name: "ls", Description: "List a folder (default: the working folder). Folders end with /.",
			InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			var in struct{ Path string }
			if len(input) > 0 {
				if err := decode(input, &in); err != nil {
					return "", err
				}
			}
			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			p, err := g.Path(in.Path, false)
			if err != nil {
				return "", err
			}
			entries, err := os.ReadDir(p)
			if err != nil {
				return "", err
			}
			var b strings.Builder
			n := 0
			for _, e := range entries {
				if g.secret(filepath.Join(p, e.Name())) {
					continue
				}
				if n == 500 {
					fmt.Fprintf(&b, "[and %d more]\n", len(entries)-n)
					break
				}
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				b.WriteString(name + "\n")
				n++
			}
			if b.Len() == 0 {
				return "(empty)", nil
			}
			return strings.TrimRight(b.String(), "\n"), nil
		},
	}
}

// grepSkip are folders grep never walks into.
var grepSkip = map[string]bool{".git": true, "node_modules": true, "vendor": true, "bin": true, "obj": true, "dist": true}

func grepTool(g Guard) Tool {
	return Tool{
		Def: ToolDef{Name: "grep", Description: "Search files for a regular expression in a file or folder (default: the working folder); path:line: text.",
			InputSchema: schema(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"}},"required":["pattern"]}`)},
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			var in struct{ Pattern, Path string }
			if err := decode(input, &in); err != nil {
				return "", err
			}
			if in.Pattern == "" {
				return "", errors.New("no pattern given")
			}
			re, err := regexp.Compile(in.Pattern)
			if err != nil {
				return "", fmt.Errorf("the pattern is not valid: %v", err)
			}
			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			root, err := g.Path(in.Path, false)
			if err != nil {
				return "", err
			}
			const most, files = 50, 5000
			var hits []string
			seen := 0
			stop := errors.New("enough")
			err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil { // a folder it may not read: on with the rest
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
				if !d.Type().IsRegular() || g.secret(p) {
					return nil
				}
				if _, err := g.Path(p, false); err != nil { // a link pointing out
					return nil
				}
				if info, err := d.Info(); err != nil || info.Size() > 2<<20 {
					return nil
				}
				for _, h := range grepFile(p, re, most-len(hits)) {
					hits = append(hits, g.rel(p)+":"+h)
				}
				if len(hits) >= most {
					return stop
				}
				return nil
			})
			if err != nil && err != stop {
				return strings.Join(hits, "\n"), err
			}
			if len(hits) == 0 {
				return "(no matches)", nil
			}
			out := strings.Join(hits, "\n")
			if len(hits) >= most || seen > files {
				out += "\n[stopped there: narrow the pattern or the path]"
			}
			return out, nil
		},
	}
}

// grepFile is up to n matching lines of a text file, as "line: text".
func grepFile(p string, re *regexp.Regexp, n int) []string {
	b, err := os.ReadFile(p)
	if err != nil || bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 { // binary
		return nil
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for i := 1; sc.Scan() && len(out) < n; i++ {
		if l := sc.Text(); re.MatchString(l) {
			l = strings.TrimSpace(l)
			if len(l) > 200 {
				l = l[:runeStart(l, 200)] + "…"
			}
			out = append(out, fmt.Sprintf("%d: %s", i, l))
		}
	}
	return out
}

// rel is p relative to the working folder when it is inside it.
func (g Guard) rel(p string) string {
	if r, err := filepath.Rel(g.Root, p); err == nil && !strings.HasPrefix(r, "..") {
		return filepath.ToSlash(r)
	}
	return p
}

// gitLooks are the git commands the git tool runs: they only look.
var gitLooks = map[string]bool{"log": true, "status": true, "diff": true}

// gitNever are options that would make a looking git write a file, run
// another program or look outside the repository.
var gitNever = regexp.MustCompile(`^(--output|--ext-diff|--textconv|--no-index|--exec|--upload-pack|--receive-pack|--git-dir|--work-tree|--config|-c$|-O)`)

func gitTool(g Guard) Tool {
	return Tool{
		Def: ToolDef{Name: "git", Description: "git log, status or diff in dir (default: the working folder), args e.g. [\"--oneline\", \"-n\", \"5\"].",
			InputSchema: schema(`{"type":"object","properties":{"command":{"type":"string","enum":["log","status","diff"]},"dir":{"type":"string"},"args":{"type":"array","items":{"type":"string"}}},"required":["command"]}`)},
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Command, Dir string
				Args         []string
			}
			if err := decode(input, &in); err != nil {
				return "", err
			}
			if why := gitRefuse(in.Command, in.Args); why != "" {
				return "", errors.New(why)
			}
			if strings.TrimSpace(in.Dir) == "" {
				in.Dir = "."
			}
			dir, err := g.Path(in.Dir, false)
			if err != nil {
				return "", err
			}
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				return "", fmt.Errorf("%s is not a folder", in.Dir)
			}
			for _, a := range in.Args {
				if p := gitPath(a); p != "" {
					if p := g.abs(filepath.Join(dir, p)); g.secret(resolve(p)) || g.secret(p) {
						return "", fmt.Errorf("refused: %s holds secrets; the tools never read or change it", a)
					}
				}
			}
			args := gitArgs(in.Command, in.Args)
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			c := exec.CommandContext(ctx, "git", args...)
			c.WaitDelay = 2 * time.Second // a child git started does not hold the call past its timeout
			c.Dir = dir
			// no lock taken (status would refresh the index), no pager, no
			// password asked, nothing of the agent's keys
			c.Env = append(WithoutKeys(os.Environ()), "GIT_OPTIONAL_LOCKS=0", "GIT_PAGER=cat", "PAGER=cat", "GIT_TERMINAL_PROMPT=0",
				"GIT_CEILING_DIRECTORIES="+g.ceilings()) // a folder that is no repository is not looked at as part of one above it
			var out bytes.Buffer
			c.Stdout, c.Stderr = &out, &out
			err = c.Run()
			s, _ := head(strings.Split(strings.TrimRight(out.String(), "\n"), "\n"))
			if err != nil {
				return s, fmt.Errorf("git %s: %v\n%s", in.Command, err, s)
			}
			if strings.TrimSpace(s) == "" {
				s = "(no output)"
			}
			return s, nil
		},
	}
}

// gitPath is the path an argument of git may name ("" for an option):
// the argument itself, or the path after rev: (HEAD:config/secrets.json).
func gitPath(a string) string {
	if a == "" || strings.HasPrefix(a, "-") {
		return ""
	}
	if _, p, ok := strings.Cut(a, ":"); ok && filepath.VolumeName(a) == "" {
		return p
	}
	return a
}

// ceilings are the folders above the guard's folders, as
// GIT_CEILING_DIRECTORIES takes them: git finds no repository above the
// folders it may look in.
func (g Guard) ceilings() string {
	var out []string
	for _, r := range append(append([]string{g.Root}, g.Read...), g.Write...) {
		if r != "" {
			out = append(out, filepath.Dir(filepath.Clean(r)))
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// gitRefuse says why the git tool does not run a command ("" when it may).
func gitRefuse(command string, args []string) string {
	if !gitLooks[command] {
		known := make([]string, 0, len(gitLooks))
		for k := range gitLooks {
			known = append(known, k)
		}
		sort.Strings(known)
		return fmt.Sprintf("refused: git %s; the git tool only looks (%s)", command, strings.Join(known, ", "))
	}
	for _, a := range args {
		if gitNever.MatchString(a) {
			return "refused: git's " + a + " is not for a tool that only looks"
		}
	}
	return ""
}

// gitArgs is the git command line of a looking command: no pager, no
// filesystem monitor, no external diff or text conversion, and log at
// most 20 commits unless it says how many.
func gitArgs(command string, args []string) []string {
	out := []string{"--no-pager", "-c", "core.fsmonitor=false", "-c", "core.pager=cat", command}
	switch command {
	case "diff":
		out = append(out, "--no-ext-diff", "--no-textconv")
	case "log":
		out = append(out, "--no-ext-diff", "--no-textconv")
		counted := false
		for _, a := range args {
			if a == "-n" || strings.HasPrefix(a, "--max-count") || (len(a) > 1 && a[0] == '-' && a[1] >= '0' && a[1] <= '9') || (strings.HasPrefix(a, "-n") && len(a) > 2) {
				counted = true
			}
		}
		if !counted {
			out = append(out, "-n", "20")
		}
	}
	return append(out, args...)
}
