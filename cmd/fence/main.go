// Command fence is a check program for the oar (Config.Check, --check): it
// runs oar.Guard on each tool call. Usage: fence <policy.json|dir>, the file
// (or each *.json in dir, in name order) {"vessels":[{"root": dir or glob, <policy fields>}, ...]}: the entry whose
// root holds the call's dir wins (the deepest root of several; an exact tie
// refuses). In a dir a bad file is skipped: a call no entry holds is then
// refused naming it. The oar
// gives it {"tool","input","dir"} on stdin, and "live" {"command",
// "script","env"} for a live tool; exit 0 allows the call, exit 1
// refuses it with the reason on stdout, exit 2 is a broken check (bad
// policy or stdin): refused too (fail closed).
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/havluma/oar"
)

// policy is the guard's fields but Root (the call's dir).
type policy struct {
	Write   []string `json:"write"`
	Read    []string `json:"read"`
	Protect []string `json:"protect"`
	Allow   []string `json:"allow"`
	Secrets []string `json:"secrets"`
	Look    []string `json:"look"`
	Trusted []string `json:"trusted"`
	Program string   `json:"program"`
	Tools   []string `json:"tools"` // allowed without a check; other unknown tools are refused
}

// vessel is a policy for the calls in Root (may hold * segments).
type vessel struct {
	Root string `json:"root"`
	policy
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout))
}

// run checks the call on stdin against the policy file in args and
// returns the exit code, the reason of a refusal written to out.
func run(args []string, stdin io.Reader, out io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(out, "fence: usage: fence <policy.json|dir>")
		return 2
	}
	var file struct{ Vessels []vessel }
	skipped, err := readPolicy(args[0], &file.Vessels)
	if err != nil {
		fmt.Fprintln(out, "fence: policy:", err)
		return 2
	}
	if len(file.Vessels) == 0 {
		fmt.Fprintln(out, "fence: policy: no vessels")
		return 2
	}
	var call struct {
		Tool  string          `json:"tool"`
		Input json.RawMessage `json:"input"`
		Dir   string          `json:"dir"`
		Live  *struct {
			Command, Script string
			Env             []string
		} `json:"live"`
	}
	var in struct{ Path, Dir, Command string }
	var liveArgs map[string]json.RawMessage
	err = json.NewDecoder(stdin).Decode(&call)
	if err == nil && call.Live != nil {
		err = json.Unmarshal(call.Input, &liveArgs)
	} else if err == nil && len(call.Input) > 0 {
		err = json.Unmarshal(call.Input, &in)
	}
	if err != nil || call.Dir == "" {
		fmt.Fprintln(out, "fence: bad call on stdin:", cmpErr(err))
		return 2
	}
	p, ok := pick(file.Vessels, call.Dir)
	if !ok {
		if len(skipped) > 0 {
			fmt.Fprintf(out, "fence: no policy for %s (skipped: %s)\n", call.Dir, strings.Join(skipped, ", "))
		} else {
			fmt.Fprintln(out, "fence: no policy for", call.Dir)
		}
		return 1
	}
	if len(p.Write) == 0 {
		p.Write = nil // as a Config without WriteDirs: Root only
	}
	g := oar.Guard{Root: call.Dir, Write: p.Write, Read: p.Read, Protect: p.Protect, Allow: p.Allow,
		Secrets: p.Secrets, Look: p.Look, Trusted: p.Trusted, Program: p.Program}
	if call.Live != nil {
		g.Env = append(os.Environ(), call.Live.Env...)
		d := oar.LiveTool{Name: call.Tool, Command: call.Live.Command, Script: call.Live.Script}
		if err := oar.CheckLive(g, d, liveArgs); err != nil {
			fmt.Fprintln(out, err)
			return 1
		}
		return 0
	}
	if why := judge(g, call.Tool, in.Path, in.Dir, in.Command, p.Tools); why != "" {
		fmt.Fprintln(out, why)
		return 1
	}
	return 0
}

// readPolicy appends the vessels of the policy file at path, or of each
// *.json file in it if a dir (name order, *.tmp skipped). A bad file is
// an error, but in a dir it is skipped and its base name returned: its
// roots then refuse while the other files' still work.
func readPolicy(path string, vs *[]vessel) (skipped []string, err error) {
	files, named := []string{path}, false
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		ents, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		files, named = nil, true
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
	}
	for _, f := range files {
		var file struct{ Vessels []vessel }
		b, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(b, &file)
		}
		if err != nil && named {
			skipped = append(skipped, filepath.Base(f))
			continue
		} else if err != nil {
			return nil, err
		}
		*vs = append(*vs, file.Vessels...)
	}
	return skipped, nil
}

// judge is why g refuses the tool call ("" to allow), mapped the way the
// oar's own tools ask their guard. A tool it doesn't know is refused
// unless listed in tools.
func judge(g oar.Guard, tool, path, dir, command string, tools []string) string {
	var err error
	switch tool {
	case "read", "ls", "grep", "glob", "image", "git":
		p := path
		if tool == "git" {
			p = dir
		}
		if strings.TrimSpace(p) == "" {
			p = "." // the tools' default: the working folder
		}
		_, err = g.Path(p, false)
	case "write", "edit":
		_, err = g.Path(path, true)
	case "bash":
		return g.Command(command)
	default:
		if !slices.Contains(tools, tool) {
			return "fence: tool " + tool + " is not in the policy"
		}
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// pick is the policy of the vessel whose root holds dir, the deepest root
// of several (on a tie the one with fewer glob segments); false when none
// does or the best is an exact tie (same depth and globs): ambiguous.
func pick(vessels []vessel, dir string) (policy, bool) {
	d, err := filepath.Abs(dir)
	if err != nil {
		return policy{}, false
	}
	if e, err := filepath.EvalSymlinks(d); err == nil {
		d = e
	}
	var p policy
	best, bestGlobs, tie := -1, 0, false
	for _, v := range vessels {
		if r, err := filepath.Abs(v.Root); err == nil && v.Root != "" && inside(r, d) {
			segs := strings.Split(strings.TrimSuffix(filepath.ToSlash(r), "/"), "/")
			globs := 0
			for _, s := range segs {
				if strings.ContainsAny(s, "*?[") {
					globs++
				}
			}
			if len(segs) > best || len(segs) == best && globs < bestGlobs {
				p, best, bestGlobs, tie = v.policy, len(segs), globs, false
			} else if len(segs) == best && globs == bestGlobs {
				tie = true
			}
		}
	}
	return p, best >= 0 && !tie
}

// inside is whether d is root or below, root's segments matched as globs.
func inside(root, d string) bool {
	if runtime.GOOS == "windows" {
		root, d = strings.ToLower(root), strings.ToLower(d)
	}
	rs := strings.Split(strings.TrimSuffix(filepath.ToSlash(root), "/"), "/")
	ds := strings.Split(filepath.ToSlash(d), "/")
	if len(ds) < len(rs) {
		return false
	}
	for i, r := range rs {
		if ok, _ := filepath.Match(r, ds[i]); !ok {
			return false
		}
	}
	return true
}

func cmpErr(err error) string {
	if err == nil {
		return "no dir"
	}
	return err.Error()
}
