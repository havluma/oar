package oar

import (
	"os"
	"path/filepath"
	"testing"
)

// A SKILL.md the system prompt lists is readable through the guard, though
// its folder is neither Root nor in ReadDirs; it stays read only.
func TestGuardReadsSkillFolders(t *testing.T) {
	skill := filepath.Join(t.TempDir(), "craft")
	_ = os.MkdirAll(skill, 0o755)
	file := filepath.Join(skill, "SKILL.md")
	_ = os.WriteFile(file, []byte("# craft"), 0o644)
	g := guardOf(Config{Skills: []string{skill}}, t.TempDir())
	if _, err := g.Path(file, false); err != nil {
		t.Errorf("skill file refused: %v", err)
	}
	if _, err := g.Path(file, true); err == nil {
		t.Error("skill file may be written")
	}
}
