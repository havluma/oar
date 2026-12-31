package oar

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecall(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, text string) {
		p := filepath.Join(dir, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("journal/2026-11-10.md", "- 09:12 Ada: storefront shows wrong prices; filed #170.\n- 13:20 Answered Anvilholt: past months stay refused.\n")
	write("journal/2026-11-11.md", "- 15:42 Ada decided: a simple Prices page on the existing API, the shipping fee waits.\n  It replaces #942's first plan.\n")
	write("memory.md", "# Memory\n\n## Acme (5 Nov 2026)\n- Prices are read-only in the storefront.\n- Checkout sends the price it showed.\n\nA paragraph about the sea.\n")
	write("ideas.md", "- 3 maybe: prices per region, 2 decisions pending\n")
	write(".hidden/x.md", "- prices hidden\n")
	write("notes.txt", "prices in a txt\n")

	ps, err := Recall(context.Background(), "what did we decide about Prices?", []string{dir}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := FormatPassages(ps, 0)
	for _, want := range []string{
		"2026-11-11 15:42 · journal/2026-11-11.md\n- 15:42 Ada decided: a simple Prices page on the existing API, the shipping fee waits. It replaces #942's first plan.",
		"2026-11-10 09:12 · journal/2026-11-10.md",
		"2026-11-05 · memory.md (Acme (5 Nov 2026))\n- Prices are read-only in the storefront.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "hidden") || strings.Contains(got, "txt") || strings.Contains(got, "Anvilholt") {
		t.Errorf("found too much:\n%s", got)
	}
	if !strings.Contains(got, "undated · ideas.md\n- 3 maybe") {
		t.Errorf("a number before a word read as a date:\n%s", got)
	}
	// rarer words count more: "storefront" is in two passages, "wrong" in one
	ps, _ = Recall(context.Background(), "wrong storefront", []string{dir}, 1)
	if len(ps) != 1 || !strings.Contains(ps[0].Text, "wrong prices") {
		t.Errorf("best: %+v", ps)
	}
	if _, err := Recall(context.Background(), "what did we", []string{dir}, 0); err == nil {
		t.Error("a question of stop words searched")
	}
}

// The history keeps what the files no longer say.
func TestRecallGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	git := func(args ...string) {
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	_ = os.WriteFile(filepath.Join(dir, "memory.md"), []byte("- Lagoon rule: siblings wait for the first to merge.\n"), 0o644)
	git("add", ".")
	git("commit", "-q", "-m", "memory: the lagoon rule")
	_ = os.WriteFile(filepath.Join(dir, "memory.md"), []byte("- Something else now.\n"), 0o644)
	git("commit", "-q", "-am", "memory: drop it")

	ps, err := Recall(context.Background(), "lagoon", []string{dir}, 5)
	if err != nil {
		t.Fatal(err)
	}
	got := FormatPassages(ps, 0)
	if !strings.Contains(got, ", an earlier line of memory.md\n- Lagoon rule: siblings wait") || !strings.Contains(got, "message\nmemory: the lagoon rule") {
		t.Errorf("history:\n%s", got)
	}
}
