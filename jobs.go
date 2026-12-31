package oar

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// Jobs lets a long tool call go on away from the turn (#151): every
// command runs in a runner process of its own; the call waits for it up to
// After, and past that the turn gets a handle at once and goes on (the
// agent answers the user) while the job runs on. The runner (RunJob) says
// whether the job went away when it ends, so the caller can bring its
// result back (as news, in a turn that listens).
//
// A job lives in a folder of its own in Dir: job.json (what runs), in (its
// standard input), out (its output as it comes), done.json (how it ended)
// and claim (who reports it: "turn" when the call got its result, "away"
// when it went on without it). A runner that outlives the turn's process
// (the console stopped it) still ends and writes done.json; nobody
// reports it then, as before.
type Jobs struct {
	// Dir holds the jobs' folders.
	Dir string
	// After is how long a call waits for its job before the job goes on
	// away (0: AwayAfter; <0: it never goes away, the call waits).
	After time.Duration
	// Runner is the command that runs one job: Runner + the job's folder
	// (a program that calls RunJob with it).
	Runner []string
}

// AwayAfter is how long a call waits before its job goes on away.
const AwayAfter = time.Minute

// Job is one command to run.
type Job struct {
	ID string `json:"id"`
	// Tool is the tool that runs it, About a few words of what it does
	// (the command).
	Tool  string `json:"tool"`
	About string `json:"about"`
	// Argv is the command, Dir where it runs; Env its environment (nil:
	// the runner's).
	Argv []string `json:"argv"`
	Dir  string   `json:"dir"`
	Env  []string `json:"-"`
	// Timeout stops it (0: none).
	Timeout time.Duration `json:"timeout"`
	Started time.Time     `json:"started"`
}

// JobEnd is how a job ended (done.json).
type JobEnd struct {
	Code  int       `json:"code"`            // its exit code; -1 when it did not end by itself
	Error string    `json:"error,omitempty"` // why it did not run or was stopped
	Ended time.Time `json:"ended"`
}

// JobResult is what a call gets of its job.
type JobResult struct {
	Job    Job
	Folder string
	// Output is the end of its output (within the tools' limits).
	Output string
	End    JobEnd
	// Away: it runs on, away from the turn (End and Output are not known
	// yet; Output is what it said so far).
	Away bool
}

// The files of a job's folder.
const (
	jobFile   = "job.json"
	jobIn     = "in"
	jobOut    = "out"
	jobDone   = "done.json"
	jobClaim  = "claim"
	jobStop   = "stop"
	jobRunLog = "runner.log"
)

// jobsKeep is how long finished jobs' folders are kept.
const jobsKeep = 7 * 24 * time.Hour

// Run runs job through a runner, with stdin as its input, and waits for it
// up to j.After. Cancelling ctx before then stops it.
func (j *Jobs) Run(ctx context.Context, job Job, stdin string) (JobResult, error) {
	if len(j.Runner) == 0 || j.Dir == "" {
		return JobResult{}, errors.New("jobs need a folder and a runner")
	}
	j.sweep()
	if job.ID == "" {
		job.ID = jobID(job.Tool)
	}
	job.Started = time.Now()
	dir := filepath.Join(j.Dir, job.ID)
	res := JobResult{Job: job, Folder: dir}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, err
	}
	b, _ := json.MarshalIndent(job, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, jobFile), b, 0o644); err != nil {
		return res, err
	}
	if stdin != "" {
		if err := os.WriteFile(filepath.Join(dir, jobIn), []byte(stdin), 0o644); err != nil {
			return res, err
		}
	}
	logf, err := os.Create(filepath.Join(dir, jobRunLog))
	if err != nil {
		return res, err
	}
	defer logf.Close()
	c := exec.Command(j.Runner[0], append(append([]string{}, j.Runner[1:]...), dir)...)
	c.Dir, c.Env = job.Dir, job.Env
	c.Stdout, c.Stderr = logf, logf
	detach(c) // it may outlive this process
	if err := c.Start(); err != nil {
		return res, fmt.Errorf("the job's runner did not start: %w", err)
	}
	exited := make(chan struct{})
	go func() { _ = c.Wait(); close(exited) }()

	after := j.After
	if after == 0 {
		after = AwayAfter
	}
	var away <-chan time.Time
	if after > 0 {
		t := time.NewTimer(after)
		defer t.Stop()
		away = t.C
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			// stopped with the turn: the runner stops its command
			_ = os.WriteFile(filepath.Join(dir, jobStop), nil, 0o644)
			select {
			case <-exited:
			case <-time.After(3 * time.Second):
				_ = killTree(c.Process.Pid)
			}
			res.Output = readTail(filepath.Join(dir, jobOut))
			return res, ctx.Err()
		case <-away:
			if claim(dir, "away") {
				res.Away = true
				res.Output = readTail(filepath.Join(dir, jobOut))
				return res, nil
			}
			// it ended just now: its result is here
			return j.finish(res, exited)
		case <-tick.C:
			if exists(filepath.Join(dir, jobClaim)) {
				return j.finish(res, exited)
			}
		case <-exited:
			if exists(filepath.Join(dir, jobClaim)) {
				return j.finish(res, exited)
			}
			log := readTail(filepath.Join(dir, jobRunLog))
			return res, fmt.Errorf("the job's runner ended without a result: %s", strings.TrimSpace(log))
		}
	}
}

// finish reads a job's end, the turn's to report.
func (j *Jobs) finish(res JobResult, exited <-chan struct{}) (JobResult, error) {
	end, err := ReadJobEnd(res.Folder)
	if err != nil {
		return res, err
	}
	select { // the runner exits right after it claimed
	case <-exited:
	case <-time.After(2 * time.Second):
	}
	res.End = end
	res.Output = readTail(filepath.Join(res.Folder, jobOut))
	return res, nil
}

// sweep removes folders of jobs that ended long ago.
func (j *Jobs) sweep() {
	es, err := os.ReadDir(j.Dir)
	if err != nil {
		return
	}
	for _, e := range es {
		if !e.IsDir() {
			continue
		}
		d := filepath.Join(j.Dir, e.Name())
		if fi, err := os.Stat(filepath.Join(d, jobDone)); err == nil && time.Since(fi.ModTime()) > jobsKeep {
			_ = os.RemoveAll(d)
		}
	}
}

// claim says who reports a job; only the first claim counts.
func claim(dir, who string) bool {
	f, err := os.OpenFile(filepath.Join(dir, jobClaim), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false
	}
	_, _ = f.WriteString(who)
	return f.Close() == nil
}

// RunJob runs the job in its folder (the runner's part): its command to
// the end, its timeout, or until the call that started it stops it. away
// says that the job went on away from the turn: nobody waits for its
// result, the caller of RunJob brings it back.
func RunJob(dir string) (job Job, end JobEnd, away bool, err error) {
	b, err := os.ReadFile(filepath.Join(dir, jobFile))
	if err != nil {
		return job, end, false, err
	}
	if err := json.Unmarshal(b, &job); err != nil {
		return job, end, false, err
	}
	end = runJob(dir, job)
	end.Ended = time.Now()
	_ = os.Remove(filepath.Join(dir, jobIn)) // its text was for the command only
	b, _ = json.MarshalIndent(end, "", "  ")
	tmp := filepath.Join(dir, jobDone+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return job, end, false, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, jobDone)); err != nil {
		return job, end, false, err
	}
	return job, end, !claim(dir, "turn"), nil
}

func runJob(dir string, job Job) JobEnd {
	if len(job.Argv) == 0 {
		return JobEnd{Code: -1, Error: "the job names no command"}
	}
	out, err := os.Create(filepath.Join(dir, jobOut))
	if err != nil {
		return JobEnd{Code: -1, Error: err.Error()}
	}
	defer out.Close()
	c := exec.Command(job.Argv[0], job.Argv[1:]...)
	c.Dir = job.Dir
	c.Stdout, c.Stderr = out, out
	if in, err := os.Open(filepath.Join(dir, jobIn)); err == nil {
		defer in.Close()
		c.Stdin = in
	}
	detach(c) // its own group: stopped with all it started
	if err := c.Start(); err != nil {
		return JobEnd{Code: -1, Error: err.Error()}
	}
	contain(c)
	defer release(c.Process.Pid)
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()
	var limit <-chan time.Time
	if job.Timeout > 0 {
		t := time.NewTimer(job.Timeout)
		defer t.Stop()
		limit = t.C
	}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	stop := func(why string) JobEnd {
		_ = killTree(c.Process.Pid)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
		return JobEnd{Code: -1, Error: why}
	}
	for {
		select {
		case err := <-exited:
			if err == nil {
				return JobEnd{}
			}
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return JobEnd{Code: ee.ExitCode()}
			}
			return JobEnd{Code: -1, Error: err.Error()}
		case <-limit:
			return stop(killedAfter(job.Timeout))
		case <-tick.C:
			if exists(filepath.Join(dir, jobStop)) {
				return stop("stopped with the turn")
			}
		}
	}
}

// ReadJobEnd reads how a job ended.
func ReadJobEnd(dir string) (JobEnd, error) {
	var end JobEnd
	b, err := os.ReadFile(filepath.Join(dir, jobDone))
	if err != nil {
		return end, err
	}
	return end, json.Unmarshal(b, &end)
}

// JobOutput is the end of a job's output, within the tools' limits.
func JobOutput(dir string) string { return readTail(filepath.Join(dir, jobOut)) }

// readTail is the end of a file, within the tools' limits.
func readTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > 2*maxBytes {
		_, _ = f.Seek(fi.Size()-2*maxBytes, io.SeekStart)
	}
	b, _ := io.ReadAll(f)
	s := string(b)
	return tail(s[firstRune(s):])
}

// firstRune is where the first whole character of s starts (a read from
// the middle of a file may begin inside one).
func firstRune(s string) int {
	i := 0
	for i < len(s) && i < 4 && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

// AwayText is what the turn gets of a job that went on away.
func AwayText(r JobResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Still running after %s, so it goes on away from this turn as job %s, on its own in the background: answer now, do not wait for it.\n", time.Since(r.Job.Started).Round(time.Second), r.Job.ID)
	b.WriteString("Its result comes back to you as news when it ends. Its output as it comes: " + filepath.Join(r.Folder, jobOut))
	if s := strings.TrimSpace(r.Output); s != "" {
		lines := strings.Split(s, "\n")
		if len(lines) > 15 {
			lines = lines[len(lines)-15:]
		}
		b.WriteString("\nSo far:\n" + strings.Join(lines, "\n"))
	}
	return b.String()
}

// Words says how a job ended in a few words.
func (e JobEnd) Words() string {
	switch {
	case e.Error != "":
		return e.Error
	case e.Code == 0:
		return "done"
	}
	return fmt.Sprintf("failed (exit code %d)", e.Code)
}

func jobID(tool string) string {
	var r [3]byte
	_, _ = rand.Read(r[:])
	if tool == "" {
		tool = "job"
	}
	return time.Now().Format("0102-150405") + "-" + tool + "-" + hex.EncodeToString(r[:])
}
