package oar

import (
	"os"
	"path/filepath"
	"testing"
)

// A write path on a friend (host:/path) lets scp and ssh write there,
// and nowhere else on the friend.
func TestGuardFriendPaths(t *testing.T) {
	work := t.TempDir()
	_ = os.WriteFile(filepath.Join(work, "f"), []byte("x"), 0o644)
	g := Guard{Root: work, Write: []string{work, "vant@vant:/home/vant/.local/bin/**"}}
	for _, c := range []struct {
		cmd  string
		pass bool
	}{
		{"scp f vant@vant:/home/vant/.local/bin/vessel.new", true},
		{"ssh vant@vant mv /home/vant/.local/bin/vessel.new /home/vant/.local/bin/vessel", true},
		{"ssh vant@vant cp /home/vant/.local/bin/vessel /home/vant/.local/bin/vessel.old-1614", true},
		{"ssh vant@vant 'cat > /home/vant/.local/bin/vessel.new' < f", true},
		{"ssh vant@vant touch /home/vant/.local/bin/x", true},
		{"ssh vant@vant ls /home/vant > list.txt 2>&1", true},
		{"scp vant@vant:/home/vant/.bashrc f", true},
		{"ssh vant@vant rm -rf /home/vant", false},
		{"scp f vant@vant:/home/vant/.bashrc", false},
		{"scp f vant@vant:/home/vant/.local/bin/../../.bashrc", false},
		{"scp f other@vant:/home/vant/.local/bin/vessel", false},
		{"ssh vant@vant mv /home/vant/.local/bin/vessel /home/vant/vessel", false},
		{"ssh vant@vant touch /home/vant/.maren/harbor-vant/run/live.stop", false},
		{"ssh vant@vant 'cat > /home/vant/.bashrc' < f", false},
	} {
		if why := g.Command(c.cmd); (why == "") != c.pass {
			t.Errorf("%q: pass %v, want %v (%s)", c.cmd, why == "", c.pass, why)
		}
	}
	g.Write = []string{work} // no friend path: nothing on the friend is written
	if why := g.Command("scp f vant@vant:/home/vant/.local/bin/vessel.new"); why == "" {
		t.Errorf("scp to a friend without a friend path not refused")
	}
}
