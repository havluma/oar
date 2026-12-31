package oar

import (
	"os"
	"path/filepath"
	"testing"
)

// benchGuard is a guard shaped like a real session's: a checkout, a
// work folder, a read folder, a protected home with an allowed file in
// it and a secrets file.
func benchGuard(b *testing.B) Guard {
	b.Helper()
	home := b.TempDir()
	work := filepath.Join(home, "worktrees", "repo", "issue-1")
	read := filepath.Join(home, "repos", "repo", "tools")
	for _, d := range []string{work, read} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			b.Fatal(err)
		}
	}
	words := filepath.Join(home, "WORDS.md")
	token := filepath.Join(home, "token")
	_ = os.WriteFile(words, []byte("w"), 0o644)
	_ = os.WriteFile(token, []byte("t"), 0o644)
	_ = os.WriteFile(filepath.Join(work, "a.go"), []byte("package a"), 0o644)
	return Guard{Root: work, Write: []string{work}, Read: []string{read}, Protect: []string{home}, Allow: []string{words}, Secrets: []string{token}}
}

// One check, as each tool call makes: reading a file, changing one, and
// a shell command naming a path.
func BenchmarkGuardPath(b *testing.B) {
	g := benchGuard(b)
	b.Run("read", func(b *testing.B) {
		for b.Loop() {
			if _, err := g.Path("a.go", false); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("write", func(b *testing.B) {
		for b.Loop() {
			if _, err := g.Path("new/b.go", true); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("command", func(b *testing.B) {
		for b.Loop() {
			if why := g.Command("cat ./a.go > out.txt"); why != "" {
				b.Fatal(why)
			}
		}
	})
}
