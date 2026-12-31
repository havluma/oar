package oar

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Looking into a protected folder: looking is free, touching is refused.
// Any agent may go into a protected folder and look (cd, read, read-only
// git, the commands it trusts), never change it. While a command has gone into such
// a folder, only commands that only read may follow, and nothing is
// written into a file. A guard on what the command says, not a sandbox.

// segments splits a command into its simple commands: at ;, &, |,
// newlines, ( and backquotes, but not at the & of a redirection
// (2>&1, &>file); what follows a ) stays with the command before it
// ($(pwd)/home is one word).
func segments(command string) []string {
	var out []string
	start := 0
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch c {
		case '&':
			if (i > 0 && (command[i-1] == '>' || command[i-1] == '<')) || (i+1 < len(command) && command[i+1] == '>') {
				continue
			}
		case ';', '|', '\n', '(', '`':
		default:
			continue
		}
		out = append(out, command[start:i])
		start = i + 1
	}
	return append(out, command[start:])
}

// readOnly are the commands that only read (Guard.Trusted adds more).
var readOnly = map[string]bool{
	"ls": true, "dir": true, "cat": true, "type": true, "head": true, "tail": true, "grep": true, "egrep": true,
	"fgrep": true, "rg": true, "wc": true, "stat": true, "pwd": true, "echo": true, "printf": true, "tree": true,
	"sort": true, "uniq": true, "cut": true, "less": true, "more": true, "file": true, "du": true, "diff": true,
	"test": true, "[": true, "true": true, "false": true, "basename": true, "dirname": true, "realpath": true,
	"readlink": true, "find": true, "sed": true, "git": true, "gh": true, "date": true, "sleep": true, "seq": true,
	"tr": true, "jq": true, "which": true, "[[": true, ":": true, "read": true, "export": true, "unset": true,
	"local": true, "continue": true, "break": true, "cd": true, "pushd": true, "popd": true,
}

// keyword are the shell's words before a command (do, if, {): skipped;
// false: the segment is a loop's or case's head (for d in */), no command.
var keyword = map[string]bool{"do": true, "then": true, "else": true, "elif": true, "if": true, "while": true,
	"until": true, "!": true, "{": true, "}": true, "done": true, "fi": true, "esac": true, "time": true,
	"for": false, "case": false, "select": false}

// gitRead are git's subcommands that only read.
var gitRead = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true, "blame": true, "rev-parse": true, "ls-files": true,
	"grep": true, "describe": true, "shortlog": true, "rev-list": true, "cat-file": true, "ls-tree": true,
	"merge-base": true, "name-rev": true, "whatchanged": true,
}

// ghRead are gh's commands that only read ("pr view" ...).
var ghRead = map[string]bool{
	"pr view": true, "pr diff": true, "pr checks": true, "pr list": true, "pr status": true,
	"issue view": true, "issue list": true, "run view": true, "run list": true, "repo view": true,
}

// unquoted are a segment's words with their quotes taken off.
func unquoted(seg string) []string {
	var out []string
	for _, w := range word.FindAllString(seg, -1) {
		out = append(out, strings.Trim(w, `"'`))
	}
	return out
}

// verbOf is the command a segment runs and its arguments (variables set
// and shell keywords before it skipped; "git.exe" is "git").
func verbOf(seg string) (string, []string) {
	ws := unquoted(seg)
	for len(ws) > 0 && (strings.Contains(ws[0], "=") && !strings.HasPrefix(ws[0], "-") || keyword[ws[0]]) {
		ws = ws[1:]
	}
	if _, head := keyword[strings.Join(ws[:min(1, len(ws))], "")]; head {
		return "", nil // for, case: a head
	}
	if len(ws) == 0 {
		return "", nil
	}
	v := strings.ToLower(ws[0])
	if i := strings.LastIndexAny(v, `/\`); i >= 0 {
		v = v[i+1:]
	}
	return strings.TrimSuffix(v, ".exe"), ws[1:]
}

// gitSub is git's subcommand among args (its global options skipped).
func gitSub(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}

// vesselAct are the vessel command's own acts, which check their rules
// themselves (parent or child, _all only from the harbor): vessel install
// passes the guard, any other write into a vessel's folder does not.
var vesselAct = map[string]bool{"install": true, "say": true, "wake": true, "end": true, "stop": true}

// onlyReads is why a segment may change something ("": it only reads,
// or runs a command the guard trusts, or a vessel act).
func (g Guard) onlyReads(seg string) string {
	v, args := verbOf(seg)
	if v == "" || g.trusted(v) || v == "vessel" && len(args) > 0 && vesselAct[args[0]] {
		return ""
	}
	if !readOnly[v] {
		return v + " may change files"
	}
	for _, a := range args {
		if strings.HasPrefix(a, "--output") || strings.HasPrefix(a, "--in-place") {
			return v + " " + a + " writes a file"
		}
	}
	switch v {
	case "git":
		if sub := gitSub(args); !gitRead[sub] {
			return "git " + sub + " may change the repository"
		}
	case "gh":
		if len(args) < 2 || !ghRead[args[0]+" "+args[1]] {
			return "gh " + strings.Join(args[:min(2, len(args))], " ") + " may change something"
		}
	case "sed":
		for _, a := range args {
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "i") {
				return "sed -i changes files"
			}
		}
	case "find":
		for _, a := range args {
			switch a {
			case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprintf", "-fls":
				return "find " + a + " may change files"
			}
		}
	}
	return ""
}

// cmdSwitch is a cmd switch (/E, /MT:8), not a path.
var cmdSwitch = regexp.MustCompile(`^/[A-Za-z?]+(:[^/\\]*)?$`)

// writeTargets are the paths a clear writer writes to; none for any other
// command or when unclear (git -C x clone y: y is in x).
func writeTargets(v string, args []string) []string {
	var paths []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case v == "git" && (a == "-C" || a == "-c" || a == "-b" || a == "--branch" || a == "--depth" || a == "-o" || a == "--origin"):
			if a == "-C" {
				return nil
			}
			i++
		case !strings.HasPrefix(a, "-") && !cmdSwitch.MatchString(a):
			paths = append(paths, a)
		}
	}
	switch v {
	case "mkdir", "md", "touch", "tee", "rm", "rmdir", "rd", "del", "erase", "new-item", "ni", "set-content", "add-content", "out-file", "remove-item":
		return paths
	case "cp", "mv", "copy", "move", "xcopy", "copy-item", "move-item", "scp":
		if len(paths) > 1 {
			return paths[len(paths)-1:]
		}
	case "robocopy":
		return paths[min(1, len(paths)):min(2, len(paths))]
	case "git":
		if len(paths) > 2 && (paths[0] == "clone" || paths[0] == "worktree" && paths[1] == "add") {
			return paths[2:3]
		}
	}
	return nil
}

// trusted reports whether the command v (as verbOf gives it) is one of
// Guard.Trusted.
func (g Guard) trusted(v string) bool {
	for _, t := range g.Trusted {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" && strings.TrimSuffix(t, ".exe") == v {
			return true
		}
	}
	return false
}

// touches is Command's check of what a command does in protected
// folders: "" when it may run. Looking is free: cd into one, and
// commands that only read (onlyReads) anywhere, are fine; what may
// change files is refused when it names a protected folder, or runs
// after the command went into one; a clear writer (writeTargets) or a
// redirection is refused when its target is outside the write folders.
// A relative path is in the folder the command went into (cd).
func (g Guard) touches(command string, expand func(string) string) string {
	looking, h := "", g
	h.Write = g.writeRoots()
	protected := func(w string) bool { // a path that names a protected folder
		w = expand(w)
		if w == "" || strings.HasPrefix(w, "-") || strings.HasPrefix(w, "&") || strings.Contains(w, "://") {
			return false
		}
		p := h.abs(w)
		if !filepath.IsAbs(w) && !strings.HasPrefix(w, "/") && !strings.HasPrefix(w, `\`) && !strings.HasPrefix(w, "~") &&
			!exists(p) && (!strings.ContainsAny(w, `/\`) || !exists(filepath.Dir(p))) {
			return false // a word, or a path in no folder that is there (origin/main)
		}
		return h.protected(resolve(p)) != ""
	}
	for _, seg := range segments(command) {
		host := "" // ssh host cmd: cmd runs on a friend, what it writes is host:path
		if v, args := verbOf(seg); v == "ssh" && len(args) > 1 && !strings.HasPrefix(args[0], "-") {
			host, seg = args[0]+":", seg[strings.Index(seg, args[0])+len(args[0]):]
		}
		for _, m := range redirect.FindAllStringSubmatch(seg, -1) { // ssh h 'cat > f' writes f there, ssh h ls > f here
			if why := h.outside(expand(m[1])); why != "" && h.outside(host+expand(m[1])) != "" {
				return "refused: the command writes into " + expand(m[1]) + ", which is " + why + dotdot(expand(m[1]))
			}
		}
		v, args := verbOf(seg)
		if v == "" {
			continue
		}
		if v == "cd" || v == "pushd" {
			for _, a := range args {
				if !strings.HasPrefix(a, "-") {
					h.Root = h.abs(expand(a))
					break
				}
			}
			looking = ""
			if g.protected(resolve(h.Root)) != "" {
				looking = filepath.ToSlash(h.Root)
			}
			continue
		}
		why := g.onlyReads(seg)
		if looking != "" && why != "" {
			return "refused: in " + looking + " you only look (" + why + "): " + g.better()
		}
		for _, t := range writeTargets(v, args) {
			if out := h.outside(host + expand(t)); out != "" {
				return "refused: " + v + " writes to " + host + expand(t) + ", which is " + out + dotdot(expand(t))
			}
		}
		if why == "" || !writeVerb.MatchString(seg) || strings.Contains(" cp copy xcopy robocopy copy-item ", " "+v+" ") {
			continue // a copy only reads what it copies (its target is checked above)
		}
		for _, w := range words(seg) { // MEM=<path> touch x: its value too
			if protected(w) {
				return "refused: " + v + " changes " + expand(w) + ", which is never changed by hand" + dotdot(expand(w)) + ": " + g.better()
			}
		}
	}
	return ""
}

// heredoc is the start of a heredoc (<<EOF, <<-'EOF', <<"EOF"): its word.
var heredoc = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)

// shellIn is a command that runs its quoted argument or its input as
// shell commands (bash -c '...', eval, ssh host '...'): its quoted text
// and heredoc are judged too.
var shellIn = regexp.MustCompile(`(?i)(^|[;&|(\n` + "`" + `]|-exec(dir)?\s)\s*(sudo\s+|time\s+|nohup\s+)?((ba|z|da)?sh|pwsh|powershell|cmd|ssh|eval|xargs|source|\.)(\.exe)?(\s|$)`)

// dataQuote is a quoted text that is data, not a path: it holds a space,
// a regex's marks or the shell's ("a|b").
var dataQuote = regexp.MustCompile(`\s|\\[|.bsdw()]|\.\*|[\^\[;&|<>()]`)

// plainText is the command as its words: a heredoc's body taken out and
// a quoted text or regex blanked (its $variables kept), unless the
// command runs them as shell commands.
func plainText(command string) string {
	all := command
	var b strings.Builder
	for len(command) > 0 {
		m := heredoc.FindStringSubmatchIndex(command)
		nl := -1
		if m != nil {
			nl = strings.IndexByte(command[m[1]:], '\n')
		}
		if nl < 0 {
			b.WriteString(command)
			break
		}
		b.WriteString(command[:m[1]+nl+1])
		rest, end := command[m[1]+nl+1:], command[m[2]:m[3]]
		command = ""
		for i := 0; i < len(rest); {
			j := strings.IndexByte(rest[i:], '\n')
			line := rest[i:]
			if j >= 0 {
				line = rest[i : i+j]
			}
			if strings.TrimLeft(strings.TrimRight(line, "\r"), "\t") == end {
				command = rest[i:]
				break
			}
			if j < 0 {
				break
			}
			i += j + 1
		}
	}
	if shellIn.MatchString(heredoc.ReplaceAllString(b.String(), "")) {
		return all // a shell runs it (bash <<EOF, bash -c '...'): all is judged
	}
	return quoted.ReplaceAllStringFunc(b.String(), func(q string) string {
		if !dataQuote.MatchString(q[1 : len(q)-1]) {
			return q
		}
		return strings.Join(varRef.FindAllString(q, -1), " ")
	})
}

// quoted is a quoted text: '...' or "..." (without escaped quotes).
var quoted = regexp.MustCompile(`'[^']*'|"(\\.|[^"\\])*"`)
