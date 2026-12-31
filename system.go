package oar

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// System is the oar's system prompt for cfg in dir: who it is and its
// tools, then cfg's guide, the skills and the project's own context files
// (AGENTS.md or CLAUDE.md of dir and the folders above it).
func System(cfg Config, dir string) string {
	var b strings.Builder
	intro := strings.TrimSpace(cfg.Intro)
	if intro == "" {
		intro = "You are the oar, a coding agent."
	}
	if cfg.ReadOnly {
		return readOnlySystem(cfg, intro, dir)
	}
	var own []string
	for _, n := range ToolNames {
		switch {
		case cfg.Only != nil && !slices.Contains(cfg.Only, n):
		case (n == "grep" || n == "glob") && !cfg.Search && cfg.Only == nil:
		case n == "question" && cfg.Ask == nil:
		default:
			own = append(own, n+toolBlurb[n])
		}
	}
	if len(own) == 0 {
		for _, t := range cfg.Tools {
			own = append(own, t.Def.Name)
		}
	}
	if markStoreOf(cfg) != nil {
		own = append(own, keepName+toolBlurb[keepName])
	}
	if len(own) == 0 {
		own = []string{"none"}
	}
	fmt.Fprintf(&b, `%s You work in %s.

Tools: %s`, intro, dir, strings.Join(own, ", "))
	b.WriteString(`.
The tools refuse paths outside the folders you may use: do not try to get around that.
Work step by step and check what you did. Be concise. Your last message is your answer.
`)
	fmt.Fprintf(&b, "Today is %s.\n", time.Now().Format("2006-01-02"))
	if liveOffered(cfg) {
		b.WriteString(liveNote(cfg.ToolDirs))
	}
	if cfg.Guide != "" {
		if g, err := os.ReadFile(cfg.Guide); err == nil && strings.TrimSpace(string(g)) != "" {
			b.WriteString("\n" + strings.TrimSpace(string(g)) + "\n")
		}
	}
	if s := skillList(cfg.Skills); s != "" {
		b.WriteString("\n" + s)
	}
	for _, c := range contextFiles(dir) {
		fmt.Fprintf(&b, "\n# Project context (%s)\n%s\n", c[0], c[1])
	}
	return b.String()
}

// liveNote tells the agent where live tools come from and how to make one.
func liveNote(dirs []string) string {
	return "Live tools come from " + strings.Join(dirs, ", ") + `: a tool file (name.md) written there is offered as a tool from the next turn on. ` +
		`Its front matter (between --- lines) has name, description and parameters (a JSON schema of an object); after it comes the command, ` +
		`run like bash's, with each parameter in $ARG_<NAME> (upper case) and the input as JSON on stdin (or "script: x.sh" for a script beside it). ` +
		"Built-in names are never taken; a broken file is skipped.\n"
}

// toolBlurb is what the system prompt says of each of the oar's own tools.
var toolBlurb = map[string]string{
	"bash":     " (a shell in the working folder)",
	"read":     " (text files and pictures)",
	"edit":     " (exact text replacement)",
	"grep":     " (search file contents)",
	"glob":     " (find files by name)",
	"question": " (ask the user a decision; never ask it in your answer only)",
	keepName:   " (mark what you must keep when the conversation is compacted: decisions and why, promises, open threads)",
}

// readOnlySystem is the short system prompt of an agent that only looks
// (Config.ReadOnly): who it is, where, its tools, and the guide.
func readOnlySystem(cfg Config, intro, dir string) string {
	var b strings.Builder
	names := append([]string{}, ReadOnlyNames...)
	for _, t := range cfg.Tools {
		names = append(names, t.Def.Name)
	}
	fmt.Fprintf(&b, "%s\n\nYou look in %s. Your tools (%s) only look; they refuse paths outside your folders and secrets.\n", intro, dir, strings.Join(names, ", "))
	fmt.Fprintf(&b, "Today is %s.\n", time.Now().Format("2006-01-02"))
	if cfg.Guide != "" {
		if g, err := os.ReadFile(cfg.Guide); err == nil && strings.TrimSpace(string(g)) != "" {
			b.WriteString("\n" + strings.TrimSpace(string(g)) + "\n")
		}
	}
	return b.String()
}

// skillList lists the skills (name, description, where) so the agent
// reads one when its task matches.
func skillList(dirs []string) string {
	var b strings.Builder
	for _, d := range dirs {
		file := filepath.Join(d, "SKILL.md")
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		name, desc := frontmatter(string(raw))
		if name == "" {
			name = filepath.Base(d)
		}
		fmt.Fprintf(&b, "  <skill>\n    <name>%s</name>\n    <description>%s</description>\n    <location>%s</location>\n  </skill>\n", name, desc, file)
	}
	if b.Len() == 0 {
		return ""
	}
	return "The skills below give instructions for special tasks: read a skill's file with the read tool when the task matches its description.\n<available_skills>\n" + b.String() + "</available_skills>\n"
}

// frontmatter reads name and description from a skill's front matter.
func frontmatter(s string) (name, desc string) {
	rest, ok := strings.CutPrefix(strings.TrimLeft(s, "\ufeff"), "---")
	if !ok {
		return "", ""
	}
	fm, _, _ := strings.Cut(rest, "\n---")
	for _, l := range strings.Split(fm, "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.TrimSpace(k) {
		case "name":
			name = v
		case "description":
			desc = v
		}
	}
	return name, desc
}

// contextFiles are the AGENTS.md (or CLAUDE.md) files of dir and its
// parents, the outermost first.
func contextFiles(dir string) [][2]string {
	var out [][2]string
	for d := dir; ; {
		for _, n := range []string{"AGENTS.md", "CLAUDE.md"} {
			if b, err := os.ReadFile(filepath.Join(d, n)); err == nil {
				out = append([][2]string{{filepath.Join(d, n), strings.TrimSpace(string(b))}}, out...)
				break
			}
		}
		p := filepath.Dir(d)
		if p == d {
			return out
		}
		d = p
	}
}

// SkillList is the skills of dirs as the oar's system prompt lists them
// ("" when there are none), for another vessel's instructions.
func SkillList(dirs []string) string { return skillList(dirs) }
