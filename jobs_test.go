package oar

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary is the jobs' runner when OAR_TEST_RUNNER is set: it runs
// the job and, when it went away, leaves a file "reported" (as a caller
// brings the result back as news).
func TestMain(m *testing.M) {
	if os.Getenv("OAR_TEST_RUNNER") == "1" {
		dir := os.Args[len(os.Args)-1]
		_, end, away, err := RunJob(dir)
		if err != nil {
			os.Exit(2)
		}
		if away {
			_ = os.WriteFile(filepath.Join(dir, "reported"), []byte(end.Words()), 0o644)
		}
		os.Exit(0)
	}
	if os.Getenv("OAR_TEST_CHECK") == "nokey" { // refuses when it sees a model key
		if os.Getenv("ANTHROPIC_API_KEY") != "" {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if c := os.Getenv("OAR_TEST_CHECK"); c != "" { // the check program of check_test.go
		fmt.Print("no rm")
		os.Exit(int(c[0] - '0'))
	}
	os.Exit(m.Run())
}

func testJobs(t *testing.T, after time.Duration) (*Jobs, []string) {
	t.Helper()
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("no sleep here")
	}
	return &Jobs{Dir: t.TempDir(), After: after, Runner: []string{os.Args[0]}}, append(os.Environ(), "OAR_TEST_RUNNER=1")
}

func waitFile(t *testing.T, p string) string {
	t.Helper()
	for start := time.Now(); time.Since(start) < 10*time.Second; time.Sleep(50 * time.Millisecond) {
		if b, err := os.ReadFile(p); err == nil {
			return string(b)
		}
	}
	t.Fatalf("%s never came", p)
	return ""
}

// A short command gives its result in the turn, as bash always did.
func TestBashJobShort(t *testing.T) {
	jobs, env := testJobs(t, 5*time.Second)
	tools := tools(Guard{Root: t.TempDir()}, env, nil, "", jobs)
	out, err := run(t, tools, "bash", map[string]any{"command": "echo hej ⚓"})
	if err != nil || strings.TrimSpace(out) != "hej ⚓" {
		t.Fatalf("out %q err %v", out, err)
	}
	out, err = run(t, tools, "bash", map[string]any{"command": "echo nope; exit 3"})
	if err == nil || !strings.Contains(err.Error(), "[exit code 3]") || !strings.Contains(out, "nope") {
		t.Errorf("a failing command: %q %v", out, err)
	}
	es, _ := os.ReadDir(jobs.Dir)
	for _, e := range es {
		if b, _ := os.ReadFile(filepath.Join(jobs.Dir, e.Name(), jobClaim)); string(b) != "turn" {
			t.Errorf("job %s claimed by %q, want the turn", e.Name(), b)
		}
	}
}

// A long command goes on away: the turn gets a handle at once, and the
// runner brings the result back when it ends.
func TestBashJobGoesAway(t *testing.T) {
	jobs, env := testJobs(t, 300*time.Millisecond)
	tools := tools(Guard{Root: t.TempDir()}, env, nil, "", jobs)
	start := time.Now()
	out, err := run(t, tools, "bash", map[string]any{"command": "echo begun; sleep 2; echo ended"})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 1800*time.Millisecond {
		t.Errorf("the turn waited %s", time.Since(start))
	}
	if !strings.Contains(out, "goes on away") || !strings.Contains(out, "-bash-") {
		t.Errorf("no handle: %q", out)
	}
	es, _ := os.ReadDir(jobs.Dir)
	if len(es) != 1 {
		t.Fatalf("%d jobs", len(es))
	}
	dir := filepath.Join(jobs.Dir, es[0].Name())
	if got := waitFile(t, filepath.Join(dir, "reported")); got != "done" {
		t.Errorf("reported %q", got)
	}
	if o := JobOutput(dir); !strings.Contains(o, "begun") || !strings.Contains(o, "ended") {
		t.Errorf("output %q", o)
	}
}

// Stopping the turn stops its job (it has not gone away yet); a job's own
// timeout stops it too.
func TestJobStops(t *testing.T) {
	jobs, env := testJobs(t, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	r, err := jobs.Run(ctx, Job{Tool: "bash", Argv: append(shell(), "sleep 30"), Env: env}, "")
	if err == nil {
		t.Fatal("a stopped turn's job gave no error")
	}
	if end, err := ReadJobEnd(r.Folder); err != nil || !strings.Contains(end.Error, "stopped with the turn") {
		t.Errorf("end %+v %v", end, err)
	}
	r, err = jobs.Run(context.Background(), Job{Tool: "bash", Argv: append(shell(), "sleep 30"), Env: env, Timeout: 300 * time.Millisecond}, "")
	if err != nil || !strings.Contains(r.End.Error, "killed after 0.3s: timeout") {
		t.Errorf("timeout: %+v %v", r.End, err)
	}
}

// A job's input comes from a field, never through a shell.
func TestJobStdin(t *testing.T) {
	jobs, env := testJobs(t, 5*time.Second)
	text := "it's \"quoted\" $HOME `x` ⚓\nline two"
	r, err := jobs.Run(context.Background(), Job{Tool: "t", Argv: []string{"cat"}, Env: env}, text)
	if err != nil || r.Output != text {
		t.Errorf("got %q %v", r.Output, err)
	}
	if _, err := os.Stat(filepath.Join(r.Folder, jobIn)); err == nil {
		t.Error("its text is kept after it ran")
	}
}
