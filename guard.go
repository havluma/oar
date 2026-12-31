package oar

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Guard keeps the tools inside the working folder: the
// stay-in-your-worktree rule, enforced by the tools themselves. It also
// holds the vessel's own lines: folders that are never changed (Protect,
// except what Allow names), and files with secrets that are never read
// (IsSecret, Secrets).
type Guard struct {
	Root string // the working folder: paths are relative to it
	// Write lists the folders that may be changed; nil: Root only. Read
	// lists the folders that may be read besides Root and Write.
	Write []string
	Read  []string
	// Protect lists folders the tools never change (a program's own
	// state), even when a write folder holds them;
	// only a write folder inside one of them, and Allow, may be changed.
	// Reading them is fine.
	Protect []string
	// Allow lists files or folders that may be changed even inside
	// Protect or outside the write folders (the few files a caller lets
	// the agent keep).
	Allow []string
	// Secrets lists more files or folders (besides what IsSecret knows)
	// that are never read or changed.
	Secrets []string
	// Look lists folders inside Protect that may be looked into. Every
	// protected folder may be looked into now (looking is free, only
	// touching is refused): kept for callers that still name them.
	Look []string
	// Trusted are more commands that count as only looking there (a
	// program's own command, which changes its state only the way its
	// own rules allow), by name ("tool" or "tool.exe").
	Trusted []string
	// Env is the environment commands run with (nil: this process's):
	// Command reads the variables a command names in it ($APP_HOME/x).
	Env []string
	// Program is the caller's command ("maren"): refusals name its
	// commands as the better way (stop <name>).
	Program string
}

// Path resolves p (relative to Root) and refuses it outside the folders
// the guard allows; write asks for a folder that may be changed. Links
// are followed, so a link inside pointing outside is refused too. A
// secret file is refused either way.
func (g Guard) Path(p string, write bool) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("no path given")
	}
	p = g.abs(p)
	real := resolve(p)
	if g.secret(real) || g.secret(p) {
		return "", fmt.Errorf("refused: %s holds secrets; the tools never read or change it (ask the user for what you need from it, or read its .example)", p)
	}
	if write {
		if why := g.unwritable(real); why != "" {
			return "", fmt.Errorf("refused: %s is %s", p, why)
		}
		return p, nil
	}
	roots := append(append([]string{g.Root}, g.writeRoots()...), g.Read...)
	roots = append(roots, g.Allow...)
	for _, r := range roots {
		if r != "" && within(resolveRoot(r), real) {
			return p, nil
		}
	}
	return "", fmt.Errorf("refused: %s is outside the working folder %s; the read tool reads only there (look elsewhere with bash: cat, head, grep)", p, g.Root)
}

// abs is p as a clean absolute path: ~ is the home folder, a relative
// path is in Root.
func (g Guard) abs(p string) string {
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) || p == "~" {
		home, _ := os.UserHomeDir()
		p = filepath.Join(home, p[1:])
	}
	if filepath.Separator == '\\' && len(p) > 1 && p[0] == '/' && (len(p) == 2 || p[2] == '/') && strings.ContainsRune("abcdefghijklmnopqrstuvwxyz", rune(p[1])) {
		p = p[1:2] + ":" + p[2:] // Git Bash: /c/x is C:/x
	}
	if !filepath.IsAbs(p) && filepath.VolumeName(p) == "" && (strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`)) {
		// Windows: rooted without a drive is the root of the current
		// drive, as Windows reads it (not a path in the folder)
		p = filepath.VolumeName(g.Root) + p
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(g.Root, p)
	}
	return filepath.Clean(p)
}

func (g Guard) writeRoots() []string {
	if g.Write == nil {
		return []string{g.Root}
	}
	return g.Write
}

// unwritable says why the resolved path real may not be changed ("" when
// it may): it is outside the write folders, or in a protected folder that
// neither Allow nor a write folder inside it opens.
func (g Guard) unwritable(real string) string {
	if g.allowed(real) {
		return ""
	}
	if pr := g.protected(real); pr != "" {
		return "in " + pr + ", which is never changed by hand: " + g.better()
	}
	if g.innerWrite(real) == "" {
		what := "outside the working folder " + g.Root
		if g.Write != nil {
			what = "outside the folders you may change (" + strings.Join(g.Write, ", ") + ")"
		}
		return what + "; work in " + g.ownFolder() + " instead"
	}
	return ""
}

func (g Guard) allowed(real string) bool {
	for _, a := range g.Allow {
		if a != "" && within(resolveRoot(a), real) {
			return true
		}
	}
	return false
}

// innerWrite is the innermost write folder that holds real ("": none).
func (g Guard) innerWrite(real string) string {
	in := ""
	for _, r := range g.writeRoots() {
		if r == "" {
			continue
		}
		if rr := resolveRoot(r); within(rr, real) && len(rr) > len(in) {
			in = rr
		}
	}
	return in
}

// protected is the protected folder that holds real and that neither
// Allow nor a write folder inside it opens ("": none).
func (g Guard) protected(real string) string {
	if g.allowed(real) {
		return ""
	}
	in := g.innerWrite(real)
	for _, pr := range g.Protect {
		if pr == "" {
			continue
		}
		if prr := resolveRoot(pr); within(prr, real) && (in == "" || !within(prr, in)) {
			return pr
		}
	}
	return ""
}

// Secret reports whether p (relative to Root; links followed) holds
// secrets: a file IsSecret knows, or one in Secrets.
func (g Guard) Secret(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	p = g.abs(p)
	return g.secret(p) || g.secret(resolve(p))
}

// secret reports whether the clean path p is a secrets file: one IsSecret
// knows, or in Secrets.
func (g Guard) secret(p string) bool {
	if IsSecret(p) {
		return true
	}
	for _, s := range g.Secrets {
		if s != "" && within(resolveRoot(s), p) {
			return true
		}
	}
	return false
}

// secretName are file names that hold secrets (keys, tokens, passwords).
var secretName = regexp.MustCompile(`(?i)^(\.env(\..+)?|.*\.(pem|key|p12|pfx|jks|keystore|kdbx|ppk|asc|gpg)|id_(rsa|dsa|ecdsa|ed25519)(_sk)?|\.netrc|_netrc|\.pgpass|\.git-credentials|\.npmrc|\.pypirc|credentials(\.json|\.ya?ml)?|secrets?(\.json|\.ya?ml|\.toml|\.env)?|auth\.json|server-token|.*\.secret)$`)

// notSecret are names that look like secrets but are examples of them.
var notSecret = regexp.MustCompile(`(?i)\.(example|sample|template|dist|tmpl|defaults?)$|\.pub$`)

// IsSecret reports whether the file at p holds secrets by its name or
// place: .env files, private keys and certificates, credential and token
// files, anything in .ssh, .gnupg, .aws or gh's config. Examples
// (.env.example) and public keys are not secrets.
func IsSecret(p string) bool {
	slash := filepath.ToSlash(p)
	base := slash[strings.LastIndex(slash, "/")+1:]
	if notSecret.MatchString(base) {
		return false
	}
	if secretName.MatchString(base) {
		return true
	}
	for _, d := range []string{"/.ssh/", "/.gnupg/", "/.aws/", "/.azure/", "/.config/gh/"} {
		if strings.Contains(slash, d) && base != "known_hosts" && base != "config" {
			return true
		}
	}
	for _, f := range []string{"/.docker/config.json", "/.kube/config"} {
		if strings.HasSuffix(slash, f) {
			return true
		}
	}
	return false
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// resolve follows the links of the longest part of p that exists.
func resolve(p string) string {
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// roots holds the resolved configured folders (Root, Write, Read,
// Allow, Protect, Secrets, Look), by their clean path: following links is
// slow on Windows (milliseconds a call, more with a virus scanner), and
// every check asked again for the same few folders.
var roots sync.Map

// resolveRoot is resolve for a configured folder, remembered once it
// exists whole: one that is not there yet is resolved again each time,
// so it is right once it is made. A relative one depends on the current
// folder, so it is not remembered.
func resolveRoot(p string) string {
	p = filepath.Clean(p)
	if r, ok := roots.Load(p); ok {
		return r.(string)
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return resolve(p)
	}
	if !filepath.IsAbs(p) {
		return r
	}
	roots.Store(p, r)
	return r
}

// within reports whether p is root or below it.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// killByName is a command that kills processes by their name (any
// program): taskkill /IM, Stop-Process -Name, pkill, killall. By PID is
// fine: a name hits every agent and program of that name, not only yours.
var killByName = regexp.MustCompile(`(?i)\btaskkill(\.exe)?\b[^;&|]*([/-]+IM\s+|IMAGENAME\s+eq\s+)` +
	`|\b(Stop-Process|spps)\b[^;&|]*\s-Name\b|(^|[\s;&|(])kill\s[^;&|]*-Name\b` +
	`|(^|[\s;&|(])(pkill|killall)(\.exe)?\s`)

// neverRun are shell commands that are refused outright (a first
// guard in the tool, not a sandbox: the guide says the rest). Each says
// the better way.
var neverRun = []struct {
	re, unless *regexp.Regexp
	why        string
}{
	{re: regexp.MustCompile(`\brm\s+(-[a-zA-Z]*[rR][a-zA-Z]*f|-[a-zA-Z]*f[a-zA-Z]*[rR]|-[rR]\s+-f|-f\s+-[rR]|--recursive\s+--force|--force\s+--recursive)\b`), why: "rm -rf is never used: delete files one by one (rm a b, rmdir an empty folder) in your own work folder, or leave them and say so"},
	{re: regexp.MustCompile(`(?i)\bRemove-Item\b[^;&|]*-Recurse\b[^;&|]*-Force\b|\bRemove-Item\b[^;&|]*-Force\b[^;&|]*-Recurse\b|\b(rd|rmdir)\s+/s\b[^;&|]*/q\b|\b(rd|rmdir)\s+/q\b[^;&|]*/s\b`), why: "rm -rf is never used (nor its Windows forms): delete files one by one in your own work folder, or leave them and say so"},
	{re: regexp.MustCompile(`\bgit\s+push\b[^;&|]*(\s--force\b|\s--force-with-lease\b|\s-f\b|\s\+\S)`), why: "no force-push: rebase onto the remote branch and push normally, or push a new branch"},
	{re: regexp.MustCompile(`\bgit\s+config\s+--global\b`), why: "global git config is not changed: set it in the repo (git config without --global) or for one command (git -c key=value)"},
	{re: regexp.MustCompile(`(?i)(^|[;&|(])\s*(printenv|env|set|export|export\s+-p|declare\s+-[px]|typeset\s+-x|Get-ChildItem\s+env:|gci\s+env:|ls\s+env:|dir\s+env:)\s*($|[;&|)>])`), why: "the environment holds secrets: it is never printed whole (ask for the one variable you need, or list names only: env | cut -d= -f1)"},
	{re: regexp.MustCompile(`\b(?i:echo|printf|print|Write-Output|Write-Host)\b[^;&|]*(\$\{?|%|\$env:)[A-Z0-9_]*(KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL)[A-Z0-9_]*|\bprintenv\s+[A-Z0-9_]*(KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL)`), why: "secrets are never printed: check that one is set with test -n \"$NAME\" && echo set"},
	{re: regexp.MustCompile(`(?i)(^|[\s;&|(])go(\.exe)?\s+clean\b[^;&|]*\s-(cache|modcache|testcache|fuzzcache)\b`), why: "the Go caches are shared and warm, never cleaned: for a clean build set GOCACHE to a folder in your own work folder, or use go build -a"},
}

// envNames lists the environment's names only (no values): env | cut -d= -f1.
var envNames = regexp.MustCompile(`(?i)\b(env|printenv|set|export\s+-p)\s*\|\s*(cut\s+-d\s*['"]?=['"]?\s+-f\s*['"]?1['"]?|sed\s+(-e\s+)?['"]?s/=\.\*//g?['"]?|awk\s+-F\s*['"]?=['"]?\s+['"]?\{\s*print\s+\$1\s*\}['"]?)\s*($|[;&|)])`)

// gitRm is git's own rm (git rm -rf only removes tracked files).
var gitRm = regexp.MustCompile(`\bgit(\.exe)?\s+rm\b`)

// killHow is what refusing a kill by name says; program is the
// caller's (Guard.Program), whose own command stops its vessels.
func killHow(program string) string {
	how := "refused: no process is killed by its name (every agent and program of that name would stop, not only yours): " +
		"stop your own process by its PID (find it with tasklist, Get-Process or ps; then taskkill /PID n, Stop-Process -Id n or kill n)"
	if program != "" {
		how += ", and a vessel or session with " + program + " stop <name>"
	}
	return how
}

// Refuse reports why a shell command may not run ("" when it may): the
// commands the rules forbid outright, whatever the folders.
func Refuse(command string) string { return refuse(command, "") }

// refuse is Refuse naming program's own commands as the better way.
func refuse(command, program string) string {
	plain := plainText(envNames.ReplaceAllString(gitRm.ReplaceAllString(command, "git_rm"), "true"))
	for _, n := range neverRun {
		if n.re.MatchString(plain) && (n.unless == nil || !n.unless.MatchString(command)) {
			return "refused: " + n.why
		}
	}
	if killByName.MatchString(command) {
		return killHow(program)
	}
	if goWrite.MatchString(plain) || pythonGo.MatchString(command) {
		return "refused: change Go files with the edit or write tool, not the shell (sed/heredoc/python breaks them)"
	}
	return ""
}

// goWrite is a shell write to a .go file: sed -i or perl -i, a redirection or tee into it.
var goWrite = regexp.MustCompile(`(?i)\b(sed|perl)\s+(-\S+\s+)*-\S*i\S*\s[^;&|\n]*\.go(["'\s;&|)]|$)|(>>?|\btee\s+(-\S+\s+)*)\s*["']?[^\s;&|<>()"']*\.go(["'\s;&|)]|$)`)

// pythonGo is python -c or a python heredoc (raw: its body counts) naming a .go file.
var pythonGo = regexp.MustCompile(`(?is)\bpython[0-9.]*(\.exe)?\s+(-c\b|-?\s*<<).*\.go\b`)

// writeVerb are commands that change files (shell and PowerShell), so a
// protected folder named with one of them is refused.
var writeVerb = regexp.MustCompile(`(?i)(^|[\s;&|(` + "`" + `])(rm|rmdir|rd|del|erase|mv|move|ren|rename|cp|copy|xcopy|robocopy|tee|touch|mkdir|md|truncate|chmod|chown|ln|dd|install|rsync|unlink|shred|sed\s+(-[a-z]*\s+)*-[a-z]*i|perl\s+(-[a-z]*\s+)*-[a-z]*i|git|cd|pushd|Set-Content|Add-Content|Out-File|Remove-Item|New-Item|Copy-Item|Move-Item|Rename-Item|Clear-Content)\b`)

// redirect is a shell redirection into a file (>, >>, 2>), its target.
var redirect = regexp.MustCompile(`\d*>>?\|?\s*([^\s;&|<>()]+)`)

// word splits a command into its words: whitespace and shell punctuation
// separate them, quotes are taken off.
var word = regexp.MustCompile(`[^\s;&|<>()` + "`" + `]+`)

// words are the words of a command, and of a NAME=value word its value
// too (FILE=~/.app/x), as paths it may name.
func words(command string) []string {
	var out []string
	for _, w := range word.FindAllString(command, -1) {
		out = append(out, w)
		if _, v, ok := strings.Cut(w, "="); ok && v != "" {
			out = append(out, v)
		}
	}
	return out
}

// varRef is a variable named in a command: $NAME, ${NAME}, %NAME% or
// PowerShell's $env:NAME.
var varRef = regexp.MustCompile(`\$env:([A-Za-z_][A-Za-z0-9_]*)|\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)|%([A-Za-z_][A-Za-z0-9_]*)%`)

// expand puts the values of the variables w names in it (set before in
// the command, local; else from Env; HOME and USERPROFILE are the home
// folder when unset), so a path given as $APP_HOME/state is seen for
// what it is. An unknown one stays.
func (g Guard) expand(w string, local map[string]string) string {
	env := envOf(g.Env)
	return varRef.ReplaceAllStringFunc(w, func(m string) string {
		sub := varRef.FindStringSubmatch(m)
		name := sub[1] + sub[2] + sub[3] + sub[4]
		if v, ok := local[name]; ok {
			return v
		}
		if v := env(name); v != "" {
			return v
		}
		if strings.EqualFold(name, "HOME") || strings.EqualFold(name, "USERPROFILE") {
			if h, err := os.UserHomeDir(); err == nil {
				return h
			}
		}
		return m
	})
}

// Command reports why the guard refuses a shell command ("" when it may
// run): Refuse, a secrets file it names, a protected folder it would
// change (a command that changes files naming it), or a clear write
// (a redirection, mkdir, cp ... to its target) outside the folders that
// may be changed. It is a guard on what the command says, not a sandbox.
func (g Guard) Command(command string) string {
	if why := refuse(command, g.Program); why != "" {
		return why
	}
	command = plainText(command) // judge the command words: not a heredoc body, a quoted text or regex
	local := map[string]string{} // NAME=value set in the command; one the guard can't see stays $NAME
	for _, w := range word.FindAllString(command, -1) {
		if n, v, ok := strings.Cut(w, "="); ok && varName.MatchString(n) {
			if local[n] = g.expand(strings.Trim(v, `"'`), local); strings.ContainsAny(local[n], "$%`") {
				local[n] = "$" + n
			}
		}
	}
	expand := func(w string) string { return g.expand(strings.Trim(w, `"'`), local) }
	for _, w := range words(command) {
		w = expand(w)
		if w == "" || strings.HasPrefix(w, "-") || strings.Contains(w, "://") {
			continue
		}
		if !strings.ContainsAny(w, `/\`) && !strings.HasPrefix(w, "~") && !exists(g.abs(w)) && (!strings.Contains(w, ".") || codeLike(w)) {
			// a word, not a file that is there: a commit message's
			// "secrets", a template's {{.Key}}, code's opts.Key
			continue
		}
		if p := g.abs(w); g.secret(resolve(p)) || g.secret(p) {
			return "refused: " + w + " holds secrets; they are never read or printed (ask the user for what you need from it, or read its .example)"
		}
	}
	return g.touches(command, expand)
}

// varName is a shell variable's name.
var varName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// outside is why w may not be written ("" when it may): it resolves
// outside the write folders or into a protected one (unwritable).
func (g Guard) outside(w string) string {
	if w == "" || strings.HasPrefix(w, "&") || strings.Contains(w, "://") || strings.HasPrefix(w, "/dev/") || strings.EqualFold(w, "nul") {
		return ""
	}
	if remote, ok := g.friend(w); ok {
		return ""
	} else if remote {
		return "on a friend, outside the friend paths you may change (" + strings.Join(g.Write, ", ") + ")"
	}
	return g.unwritable(resolve(g.abs(w)))
}

// friend reports whether w names a path on a friend (host:/path, as scp
// names it; not C:/x), and whether it is one of the friend paths in Write
// ("vant@vant:/home/vant/.local/bin/**": a glob of absolute paths there).
func (g Guard) friend(w string) (remote, ok bool) {
	host, p, found := strings.Cut(w, ":")
	if !found || len(host) < 2 || strings.ContainsAny(host, `/\`) {
		return false, false
	}
	for _, f := range g.Write {
		fh, fp, _ := strings.Cut(f, ":")
		if re, err := globRegexp(fp); fh == host && strings.HasPrefix(p, "/") && err == nil && re.MatchString(path.Clean(p)) {
			return true, true
		}
	}
	return true, false
}

// dotdot is the hint for a path through .. (the work folder sits inside
// a program's state, so .. lands in it) or a variable the guard can't see.
func dotdot(w string) string {
	if strings.ContainsAny(w, "$%`") {
		return " (the guard can't see what the variable holds here: write the literal absolute path, or use the write tool)"
	}
	if strings.Contains(filepath.ToSlash(w), "..") {
		return " (use an absolute path inside your work folder, not ../)"
	}
	return ""
}

// ownFolder is where the agent's own files go: its first write folder.
func (g Guard) ownFolder() string {
	if r := g.writeRoots(); len(r) > 0 && r[0] != "" {
		return r[0]
	}
	return g.Root
}

// better is the better way a refused change of a protected folder says.
func (g Guard) better() string {
	how := "it is a program's own state, changed only with its own commands"
	if g.Program != "" {
		how = "it is " + g.Program + "'s own state, changed only with " + g.Program + "'s commands (" + g.Program + " stop <name>, " + g.Program + " say ...)"
	}
	return how + "; write, move or delete your files one by one in your own work folder " + g.ownFolder() + " (reading anywhere is fine)"
}

// codeLike reports whether a word that names no file is code, not a file
// name: a template's {{.Key}}, a Go field opts.Key (what follows the last
// dot starts with a capital), a call or a variable.
func codeLike(w string) bool {
	if strings.ContainsAny(w, "{}()$[]") {
		return true
	}
	ext := w[strings.LastIndex(w, ".")+1:]
	return ext != "" && ext[0] >= 'A' && ext[0] <= 'Z'
}
