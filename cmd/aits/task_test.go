package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// taskRecord is the task JSON of show and work; decoding rejects any field
// not listed here, so the shape is checked too (P5).
type taskRecord struct {
	ID         string   `json:"id"`
	Status     string   `json:"status"`
	Agent      string   `json:"agent"`
	Cwd        string   `json:"cwd"`
	Prompt     string   `json:"prompt"`
	TimeoutMS  int64    `json:"timeout_ms"`
	Env        []string `json:"env"`
	After      string   `json:"after"`
	Session    string   `json:"session"`
	Model      string   `json:"model"`
	Label      string   `json:"label"`
	AllowTools []string `json:"allow_tools"`
	Write      bool     `json:"write"`
	Report     bool     `json:"report"`
	RunDir     string   `json:"run_dir"`
	Worktree   bool     `json:"worktree"`
	CreatedAt  string   `json:"created_at"`
	Lease      *struct {
		Token     string `json:"token"`
		PGID      int    `json:"pgid"`
		StartedAt string `json:"started_at"`
		ActiveAt  string `json:"active_at"`
	} `json:"lease"`
	Run *struct {
		Status      string       `json:"status"`
		Agent       string       `json:"agent"`
		SessionID   string       `json:"session_id"`
		Answer      string       `json:"answer"`
		ExitCode    int          `json:"exit_code"`
		DurationMS  int64        `json:"duration_ms"`
		StderrTail  string       `json:"stderr_tail"`
		Message     string       `json:"message"`
		DeniedTools []string     `json:"denied_tools"`
		DeniedCalls []deniedCall `json:"denied_calls"`
		Usage       *usage       `json:"usage"`
		Report      any          `json:"report"`
		ReportError string       `json:"report_error"`
		Dir         string       `json:"dir"`
		StartedAt   string       `json:"started_at"`
		FinishedAt  string       `json:"finished_at"`
	} `json:"run"`
}

// taskList is the --json output of task list; decoding rejects any field not
// listed here (P5).
type taskList struct {
	Tasks   []taskListItem `json:"tasks"`
	Skipped []string       `json:"skipped"`
}

type taskListItem struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Agent     string `json:"agent"`
	Cwd       string `json:"cwd"`
	CreatedAt string `json:"created_at"`
	After     string `json:"after"`
	Session   string `json:"session"`
	Label     string `json:"label"`
	ActiveAt  string `json:"active_at"`
	Run       *struct {
		Status     string `json:"status"`
		SessionID  string `json:"session_id"`
		StartedAt  string `json:"started_at"`
		FinishedAt string `json:"finished_at"`
		Message    string `json:"message"`
	} `json:"run"`
}

// queue is a shared AITS_HOME and fake-agent PATH for one test.
type queue struct {
	t          *testing.T
	home, path string
	env        []string // extra KEY=VALUE entries for every run
}

// newQueue makes a queue whose PATH holds the fake agent set to scenario, or
// no agent when scenario is "".
func newQueue(t *testing.T, scenario string) queue {
	q := queue{t: t, home: t.TempDir()}
	if scenario != "" {
		q.path = vendor(t, scenario)
	}
	return q
}

func (q queue) run(args ...string) output {
	q.t.Helper()
	return call{path: q.path, env: append([]string{"AITS_HOME=" + q.home}, q.env...), args: append([]string{"task"}, args...)}.run(q.t)
}

// writeTaskFile writes body as the task file of id, as something other than
// aits would.
func (q queue) writeTaskFile(id, body string, mode os.FileMode) string {
	q.t.Helper()
	file := q.taskFile(id)
	if err := os.WriteFile(file, []byte(body), mode); err != nil {
		q.t.Fatal(err)
	}
	return file
}

// taskFile is the path of task id's record.
func (q queue) taskFile(id string) string { return filepath.Join(q.home, "task", id+".json") }

// lockFile is the path of task id's lock file.
func (q queue) lockFile(id string) string { return filepath.Join(q.home, "task", id+".lock") }

// writeLockFile leaves the lock file of id as a claim does, unlocked.
func (q queue) writeLockFile(id string) {
	q.t.Helper()
	if err := os.WriteFile(q.lockFile(id), nil, 0o600); err != nil {
		q.t.Fatal(err)
	}
}

// setRunning rewrites task id as running with lease, as a worker (or an
// earlier aits) would have left it, and returns the bytes written.
func (q queue) setRunning(id string, lease map[string]any) []byte {
	q.t.Helper()
	return q.patch(id, map[string]any{"status": "running", "lease": lease})
}

// patch sets fields of task id's record on disk and returns the bytes written.
func (q queue) patch(id string, fields map[string]any) []byte {
	q.t.Helper()
	file := q.taskFile(id)
	var rec map[string]any
	b, err := os.ReadFile(file)
	if err == nil {
		err = json.Unmarshal(b, &rec)
	}
	if err != nil {
		q.t.Fatal(err)
	}
	maps.Copy(rec, fields)
	b, _ = json.Marshal(rec)
	if err := os.WriteFile(file, b, 0o600); err != nil {
		q.t.Fatal(err)
	}
	return b
}

// waitLease waits until task id records the agent's process group pgid.
func (q queue) waitLease(id string, pgid int) {
	q.t.Helper()
	q.waitShow(id, func(r taskRecord) bool { return r.Lease != nil && r.Lease.PGID == pgid })
}

// waitShow waits until task id, as show prints it, satisfies ok.
func (q queue) waitShow(id string, ok func(taskRecord) bool) {
	q.t.Helper()
	var r taskRecord
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if r = decodeOne[taskRecord](q.t, q.run("show", id, "--json").stdout); ok(r) {
			return
		}
	}
	q.t.Fatalf("task %s never matched; last %+v", id, r)
}

// queuedAny reports whether any task record exists.
func (q queue) queuedAny() bool { return q.count() > 0 }

// count returns how many task records exist.
func (q queue) count() int {
	m, _ := filepath.Glob(q.taskFile("*"))
	return len(m)
}

func (q queue) create(prompt string, flags ...string) string {
	q.t.Helper()
	return created(q.t, q.run(append(append([]string{"create", "--agent", "claude", "--cwd", q.t.TempDir(), "--json"}, flags...), prompt)...))
}

// after queues a follow-up of parent with flags and returns its id.
func (q queue) after(parent, prompt string, flags ...string) string {
	q.t.Helper()
	return created(q.t, q.run(append(append([]string{"create", "--after", parent, "--json"}, flags...), prompt)...))
}

// created returns the id that a successful create --json printed.
func created(t *testing.T, out output) string {
	t.Helper()
	if out.code != 0 {
		t.Fatalf("create: code=%d stdout=%q", out.code, out.stdout)
	}
	r := decodeOne[struct{ ID, Status string }](t, out.stdout)
	if r.Status != "queued" {
		t.Fatalf("create: stdout=%q", out.stdout)
	}
	return r.ID
}

func TestTaskFlow(t *testing.T) {
	q := newQueue(t, "ok")
	id := q.create("Review the code")
	if out := q.run("list", "--json"); !strings.Contains(out.stdout, id) || !strings.Contains(out.stdout, `"queued"`) {
		t.Fatalf("list: %q", out.stdout)
	}
	out := q.run("work", "--json")
	w := decodeOne[taskRecord](t, out.stdout)
	if out.code != 0 || w.ID != id || w.Status != "done" || w.Run == nil || w.Run.Answer != "fake answer" ||
		w.Run.SessionID != "sess-fake-1" || w.Run.StartedAt == "" || w.Lease != nil {
		t.Fatalf("work: code=%d %+v", out.code, w)
	}
	if rec := readRecord(t, q.path); rec.Stdin != "Review the code" || slices.Contains(rec.Args, "Review the code") {
		t.Errorf("agent got stdin %q args %q", rec.Stdin, rec.Args)
	}
	if s := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); s.Status != "done" || s.Run.Answer != "fake answer" {
		t.Errorf("show: %+v", s)
	}
	if out := q.run("work", "--json"); out.code != 0 || out.stdout != `{"status":"empty"}`+"\n" {
		t.Errorf("empty queue: code=%d stdout=%q", out.code, out.stdout)
	}
	if out := q.run("work"); out.code != 0 || out.stdout != "" {
		t.Errorf("empty queue, text: code=%d stdout=%q", out.code, out.stdout)
	}
}

func TestTaskInvalidInput(t *testing.T) {
	q := newQueue(t, "ok")
	for name, args := range map[string][]string{
		"no agent":        {"create", "--cwd", t.TempDir(), "hi"},
		"write, no agent": {"create", "--cwd", t.TempDir(), "--write", "hi"},
		"empty prompt":    {"create", "--agent", "claude", "--cwd", t.TempDir(), " "},
		"missing cwd":     {"create", "--agent", "claude", "--cwd", "/nonexistent/aits", "hi"},
		"unknown id":      {"show", "20000101T000000-000000"},
		"two ids":         {"show", "a", "b"},
	} {
		out := q.run(append(args, "--json")...)
		if r := decode(t, out.stdout); out.code != 2 || r.Error == nil || r.Error.Code != "invalid_input" || out.stderr != "" {
			t.Errorf("%s: code=%d stdout=%q stderr=%q", name, out.code, out.stdout, out.stderr)
		}
	}
	if q.queuedAny() {
		t.Errorf("invalid input wrote a task")
	}
}

// A task stores its timeout in whole milliseconds: create refuses a value it
// cannot keep, quoting the value given, and keeps a whole one exactly (P6, #59).
func TestTaskCreateTimeoutMilliseconds(t *testing.T) {
	q := newQueue(t, "ok")
	for timeout, want := range map[string]string{
		"500us":   "a task's timeout must be a whole number of milliseconds, got 500µs",
		"1500us":  "a task's timeout must be a whole number of milliseconds, got 1.5ms",
		"-1500us": "timeout must be positive, got -1.5ms",
	} {
		out := q.run("create", "--agent", "claude", "--cwd", t.TempDir(), "--timeout", timeout, "--json", "hi")
		if r := decode(t, out.stdout); out.code != 2 || r.Error == nil || r.Error.Code != "invalid_input" || r.Error.Message != want {
			t.Errorf("%s: code=%d stdout=%q; want message %q", timeout, out.code, out.stdout, want)
		}
	}
	if q.queuedAny() {
		t.Fatalf("a timeout that cannot be stored was queued")
	}
	id := q.create("hi", "--timeout", "2ms")
	if s := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); s.TimeoutMS != 2 {
		t.Errorf("timeout_ms = %d, want 2", s.TimeoutMS)
	}
}

// A task file that cannot even be checked for (here its path is too long,
// while the queue's lock file is not) fails create with internal at once,
// rather than retrying new ids forever under the lock (P6, P10, #80).
func TestTaskCreateCannotCheckID(t *testing.T) {
	pathMax := map[string]int{"darwin": 1024, "linux": 4096}[runtime.GOOS]
	if pathMax == 0 {
		t.Skipf("PATH_MAX unknown on %s", runtime.GOOS)
	}
	q := newQueue(t, "")
	for want := pathMax - len("/task/20060102T150405-000000.json"); len(q.home) < want; {
		q.home = filepath.Join(q.home, strings.Repeat("d", min(200, want-len(q.home)-1)))
	}
	s := call{env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "create", "--agent", "claude", "--cwd", t.TempDir(), "--json", "hi"}}.start(t)
	out := s.waitOrKill(t, 10*time.Second)
	if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" {
		t.Errorf("create: code=%d stdout=%q", out.code, out.stdout)
	}
	if out := q.run("list", "--json"); out.code != 0 {
		t.Errorf("list after create: code=%d stdout=%q", out.code, out.stdout)
	}
}

// task work and show print a failed run's message and session id escaped,
// as shell submit does (P5, #83).
func TestTaskEscapesAgentText(t *testing.T) {
	q := newQueue(t, "control_chars")
	id := q.create("hi")
	want := "session: " + ctrlSessionShown + "\naits: task " + id + " failed: agent_failed: the agent reported an error: " + ctrlErrorShown + "\n"
	if out := q.run("work"); out.code != 1 || out.stderr != want {
		t.Errorf("work: code=%d stderr=%q, want %q", out.code, out.stderr, want)
	}
	if out := q.run("show", id); out.stderr != want {
		t.Errorf("show: stderr=%q, want %q", out.stderr, want)
	}
}

// A task's run keeps the tool calls Claude Code refused (#100).
func TestTaskDeniedTools(t *testing.T) {
	q := newQueue(t, "denied")
	q.create("hi")
	out := q.run("work", "--json")
	if w := decodeOne[taskRecord](t, out.stdout); out.code != 0 || w.Status != "done" || w.Run == nil ||
		!slices.Equal(w.Run.DeniedTools, deniedTools()) || !slices.Equal(w.Run.DeniedCalls, deniedCalls) {
		t.Fatalf("work: code=%d %+v", out.code, w)
	}
}

// A task is stored as JSON text, which cannot hold bytes that are not UTF-8:
// create refuses them, naming which input, rather than store U+FFFD in their
// place and run the agent with a different prompt (P6, #84).
func TestTaskCreateRefusesInvalidUTF8(t *testing.T) {
	q := newQueue(t, "ok")
	bad := "caf\xe9"
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"prompt": {[]string{"--agent", "claude", "--cwd", t.TempDir(), bad}, "the prompt is not valid UTF-8"},
		"cwd":    {[]string{"--agent", "claude", "--cwd", "/tmp/" + bad, "hi"}, `working directory "/tmp/caf\xe9" is not valid UTF-8`},
		"env":    {[]string{"--agent", "claude", "--cwd", t.TempDir(), "--env", bad, "hi"}, `environment variable name "caf\xe9" is not valid UTF-8`},
	} {
		out := q.run(append([]string{"create", "--json"}, tt.args...)...)
		if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Code != "invalid_input" || e.Message != tt.want {
			t.Errorf("%s: code=%d stdout=%q, want invalid_input %q", name, out.code, out.stdout, tt.want)
		}
	}
	if q.queuedAny() {
		t.Errorf("a task with invalid UTF-8 was queued")
	}
}

// A recorded run without a status is refused rather than printed, in both
// modes (P6, #61).
func TestTaskShowRunWithoutStatus(t *testing.T) {
	q := newQueue(t, "")
	id := q.create("hi")
	q.patch(id, map[string]any{"status": "failed", "run": map[string]any{"agent": "claude"}})
	if out := q.run("show", id); out.code != 1 || out.stdout != "" || !strings.HasPrefix(out.stderr, "aits: ") {
		t.Errorf("text: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	out := q.run("show", id, "--json")
	if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" {
		t.Errorf("json: code=%d stdout=%q", out.code, out.stdout)
	}
}

// A run whose agent never started has no started_at (help, spec §4).
func TestTaskNotStartedHasNoStartedAt(t *testing.T) {
	q := newQueue(t, "ok")
	q.create("hi", "--env", "AITS_TEST_UNSET")
	out := q.run("work", "--json")
	if w := decodeOne[taskRecord](t, out.stdout); out.code != 1 || w.Run == nil || w.Run.Status != "not_started" {
		t.Fatalf("work: code=%d %+v", out.code, w)
	}
	// No exit code or duration: an agent that never ran has neither (P6, #57).
	if got := recordKeys(t, out.stdout, "run"); !slices.Equal(got, []string{"agent", "finished_at", "message", "status"}) {
		t.Errorf("run keys = %v", got)
	}
}

// recordKeys returns the sorted keys of field ("run" or "lease") of a task
// record.
func recordKeys(t *testing.T, stdout, field string) []string {
	t.Helper()
	var r map[string]json.RawMessage
	var f map[string]any
	err := json.Unmarshal([]byte(stdout), &r)
	if err == nil {
		err = json.Unmarshal(r[field], &f)
	}
	if err != nil {
		t.Fatal(err)
	}
	keys := slices.Collect(maps.Keys(f))
	slices.Sort(keys)
	return keys
}

// Claims are atomic: as many workers as tasks, started together, run each
// task exactly once.
func TestTaskConcurrentWorkers(t *testing.T) {
	q := newQueue(t, "ok")
	var ids []string
	for i := range 5 {
		ids = append(ids, q.create("task "+string(rune('a'+i))))
	}
	var mu sync.Mutex
	var worked []string
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			w := decodeOne[taskRecord](t, q.run("work", "--json").stdout)
			mu.Lock()
			worked = append(worked, w.ID)
			mu.Unlock()
		})
	}
	wg.Wait()
	slices.Sort(worked)
	slices.Sort(ids)
	if !slices.Equal(worked, ids) {
		t.Errorf("worked %q, want each of %q once", worked, ids)
	}
}

// A running task whose lock nobody holds is failed by the next list, even
// with an old lease whose pid is alive, and its leftover agent group is
// stopped (P10).
func TestTaskReclaim(t *testing.T) {
	q := newQueue(t, "ok")
	id := q.create("hi")
	sleeper := exec.Command("sleep", "60")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = sleeper.Wait() }()
	q.setRunning(id, map[string]any{"token": "dead", "worker_pid": os.Getpid(), "pgid": sleeper.Process.Pid,
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	q.writeLockFile(id)
	// An unreadable file next to it does not stop the reclaim.
	q.writeTaskFile("20261014T000000-bad000", "garbage", 0o600)
	if out := q.run("list"); out.code != 0 {
		t.Fatalf("list: code=%d stderr=%q", out.code, out.stderr)
	}
	if s := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); s.Status != "failed" || s.Run == nil || s.Run.Status != "worker_died" {
		t.Errorf("after reclaim: %+v", s)
	}
	assertGone(t, sleeper.Process.Pid)
}

// A signal to the worker stops the agent; the task keeps the run's session.
func TestTaskWorkStopped(t *testing.T) {
	q := newQueue(t, "sleep")
	id := q.create("hi")
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	waitFile(t, filepath.Join(q.path, "child.pid"))
	if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Lease == nil || r.Lease.PGID != readPID(t, filepath.Join(q.path, "child.pid")) {
		t.Errorf("running task lease = %+v, want the agent's process group", r.Lease)
	}
	if got := recordKeys(t, q.run("show", id, "--json").stdout, "lease"); !slices.Equal(got, []string{"active_at", "pgid", "started_at", "token"}) {
		t.Errorf("lease keys = %v", got)
	}
	if out := q.run("list", "--json"); out.code != 0 || decodeOne[taskList](t, out.stdout).Tasks[0].Status != "running" {
		t.Errorf("list while the worker runs: code=%d stdout=%q", out.code, out.stdout)
	}
	s.signal(t, syscall.SIGTERM)
	out := s.waitOrKill(t, 10*time.Second)
	if w := decodeOne[taskRecord](t, out.stdout); out.code != 1 || w.Status != "failed" || w.Run.Status != "stopped" || w.Run.SessionID != "sess-fake-1" {
		t.Fatalf("code=%d %+v", out.code, w)
	}
	// A run whose agent ran keeps every field of the shell result (#57).
	if got := recordKeys(t, out.stdout, "run"); !slices.Equal(got, []string{"agent", "duration_ms", "exit_code", "finished_at", "message", "session_id", "started_at", "status"}) {
		t.Errorf("run keys = %v", got)
	}
}

// A second signal kills a stopping worker's agent group at once (P10).
func TestTaskWorkSecondSignalKills(t *testing.T) {
	q := newQueue(t, "ignore_term")
	q.create("hi")
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	waitFile(t, filepath.Join(q.path, "child.pid"))
	s.signal(t, syscall.SIGINT, syscall.SIGTERM)
	out := s.waitOrKill(t, 3*time.Second)
	if w := decodeOne[taskRecord](t, out.stdout); out.code != 1 || w.Status != "failed" || w.Run.Status != "stopped" {
		t.Fatalf("code=%d %+v", out.code, w)
	}
	assertGone(t, readPID(t, filepath.Join(q.path, "child.pid")))
	assertGone(t, readPID(t, filepath.Join(q.path, "grandchild.pid")))
}

// A worker killed mid-run is found dead by the next list at once, not after
// the task's 30-minute timeout, and its agent, still running, is stopped: the
// agent does not keep the worker's lock (P10).
func TestTaskWorkerKilled(t *testing.T) {
	q := newQueue(t, "sleep")
	id := q.create("hi")
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	waitFile(t, filepath.Join(q.path, "child.pid"))
	pgid := readPID(t, filepath.Join(q.path, "child.pid"))
	q.waitLease(id, pgid)
	if err := s.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	s.waitOrKill(t, 10*time.Second)
	if out := q.run("list"); out.code != 0 {
		t.Fatalf("list: code=%d stderr=%q", out.code, out.stderr)
	}
	show := q.run("show", id, "--json").stdout
	if r := decodeOne[taskRecord](t, show); r.Status != "failed" || r.Run == nil || r.Run.Status != "worker_died" {
		t.Errorf("after the worker was killed: %+v", r)
	}
	// When its agent started is known; its exit code and duration are not
	// (P6, #57).
	if got := recordKeys(t, show, "run"); !slices.Equal(got, []string{"agent", "finished_at", "message", "started_at", "status"}) {
		t.Errorf("run keys = %v", got)
	}
	assertGone(t, pgid)
}

// A lock file removed by hand while its worker runs cannot be judged: list
// leaves the task running and says so, and the worker still records its run
// (P6).
func TestTaskLockFileRemoved(t *testing.T) {
	q := newQueue(t, "sleep")
	id := q.create("hi")
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	waitFile(t, filepath.Join(q.path, "child.pid"))
	q.waitLease(id, readPID(t, filepath.Join(q.path, "child.pid")))
	if err := os.Remove(q.lockFile(id)); err != nil {
		t.Fatal(err)
	}
	want := "aits: cannot tell whether the worker of task " + id + " is alive: its lock file is missing\n"
	for _, args := range [][]string{{"list"}, {"list", "--json"}} {
		if out := q.run(args...); out.code != 0 || out.stderr != want {
			t.Errorf("%v: code=%d stderr=%q, want %q", args, out.code, out.stderr, want)
		}
	}
	if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Status != "running" {
		t.Errorf("task = %+v, want still running", r)
	}
	s.signal(t, syscall.SIGTERM)
	out := s.waitOrKill(t, 10*time.Second)
	if w := decodeOne[taskRecord](t, out.stdout); out.code != 1 || w.Status != "failed" || w.Run == nil || w.Run.Status != "stopped" {
		t.Errorf("work after SIGTERM: code=%d %+v", out.code, w)
	}
}

// work reports a running task whose lock file is missing as list does, and
// still works the queue (#60).
func TestTaskWorkLockFileMissing(t *testing.T) {
	q := newQueue(t, "ok")
	stale := q.create("hi")
	q.setRunning(stale, map[string]any{"token": "w", "pgid": 0})
	want := "aits: cannot tell whether the worker of task " + stale + " is alive: its lock file is missing\n"
	for _, args := range [][]string{{"work"}, {"work", "--json"}} {
		id := q.create("hi")
		out := q.run(args...)
		if out.code != 0 || !strings.HasPrefix(out.stderr, want) {
			t.Errorf("%v: code=%d stderr=%q, want %q first", args, out.code, out.stderr, want)
		}
		if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Status != "done" {
			t.Errorf("%v: task = %+v, want done", args, r)
		}
	}
}

// A worker whose task was reclaimed before it recorded the run fails with
// internal and says so; the reclaim stopped its agent (#60).
func TestTaskWorkReclaimed(t *testing.T) {
	for _, mode := range []string{"text", "json"} {
		t.Run(mode, func(t *testing.T) {
			q := newQueue(t, "sleep")
			id := q.create("hi")
			args := []string{"task", "work"}
			if mode == "json" {
				args = append(args, "--json")
			}
			s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: args}.start(t)
			waitFile(t, filepath.Join(q.path, "child.pid"))
			agent := readPID(t, filepath.Join(q.path, "child.pid"))
			q.waitLease(id, agent)
			// A new lock file is not the one the worker holds, so list takes
			// the worker for dead.
			if err := os.Remove(q.lockFile(id)); err != nil {
				t.Fatal(err)
			}
			q.writeLockFile(id)
			if out := q.run("list"); out.code != 0 {
				t.Fatalf("list: code=%d stderr=%q", out.code, out.stderr)
			}
			out := s.waitOrKill(t, 10*time.Second)
			msg := "task " + id + " was reclaimed before its run was recorded"
			if mode == "text" {
				if out.code != 1 || out.stdout != "" || out.stderr != "aits: "+msg+"\n" {
					t.Errorf("work: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
				}
			} else if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" || e.Message != msg {
				t.Errorf("work: code=%d stdout=%q", out.code, out.stdout)
			}
			if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Status != "failed" || r.Run == nil || r.Run.Status != "worker_died" {
				t.Errorf("task = %+v, want failed by worker_died", r)
			}
			assertGone(t, agent)
			assertGone(t, readPID(t, filepath.Join(q.path, "grandchild.pid")))
		})
	}
}

// A lock that cannot be tried fails list and work with internal and changes
// no task (P6).
func TestTaskLockError(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		q := newQueue(t, "ok")
		id := q.create("hi")
		b := q.setRunning(id, map[string]any{"token": "w", "pgid": 0})
		if err := os.Mkdir(q.lockFile(id), 0o700); err != nil {
			t.Fatal(err)
		}
		out := q.run("list", "--json")
		if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" {
			t.Errorf("list: code=%d stdout=%q", out.code, out.stdout)
		}
		if after, _ := os.ReadFile(q.taskFile(id)); string(after) != string(b) {
			t.Errorf("record changed: %s", after)
		}
	})
	t.Run("queued", func(t *testing.T) {
		q := newQueue(t, "ok")
		id := q.create("hi")
		if err := os.Mkdir(q.lockFile(id), 0o700); err != nil {
			t.Fatal(err)
		}
		out := q.run("work", "--json")
		if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" {
			t.Errorf("work: code=%d stdout=%q", out.code, out.stdout)
		}
		if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Status != "queued" || r.Lease != nil {
			t.Errorf("task changed: %+v", r)
		}
	})
}

// Unreadable task files are skipped and reported by list and work, never
// changed, and the rest of the queue keeps working (P10); show of one says
// why (P6).
func TestTaskUnreadableFiles(t *testing.T) {
	const skip = "aits: skipped task %s that could not be read\n"

	t.Run("garbage", func(t *testing.T) {
		q := newQueue(t, "ok")
		a := q.create("hi")
		file := q.writeTaskFile("20261014T000000-bad000", "garbage", 0o600)
		out := q.run("list", "--json")
		l := decodeOne[taskList](t, out.stdout)
		if out.code != 0 || out.stderr != "" || len(l.Tasks) != 1 || l.Tasks[0].ID != a || !slices.Equal(l.Skipped, []string{"20261014T000000-bad000"}) {
			t.Errorf("list --json: code=%d %+v stderr=%q", out.code, l, out.stderr)
		}
		if out := q.run("list"); out.code != 0 || !strings.HasPrefix(out.stdout, a+"  queued") || strings.Count(out.stdout, "\n") != 1 ||
			out.stderr != fmt.Sprintf(skip, "20261014T000000-bad000") {
			t.Errorf("list: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
		}
		out = q.run("work", "--json")
		if w := decodeOne[taskRecord](t, out.stdout); out.code != 0 || w.ID != a || w.Status != "done" || out.stderr != fmt.Sprintf(skip, "20261014T000000-bad000") {
			t.Errorf("work --json: code=%d %+v stderr=%q", out.code, w, out.stderr)
		}
		if out := q.run("work", "--json"); out.code != 0 || out.stdout != `{"status":"empty"}`+"\n" {
			t.Errorf("work, empty: code=%d stdout=%q", out.code, out.stdout)
		}
		if b, err := os.ReadFile(file); err != nil || string(b) != "garbage" {
			t.Errorf("bad file changed: %q, %v", b, err)
		}
	})

	t.Run("empty and unreadable", func(t *testing.T) {
		q := newQueue(t, "ok")
		q.create("hi")
		q.writeTaskFile("20261014T000000-bad001", "", 0o600)
		want := []string{"20261014T000000-bad001"}
		if os.Geteuid() != 0 {
			q.writeTaskFile("20261014T000000-bad002", "{}", 0o000)
			want = append(want, "20261014T000000-bad002")
		}
		if l := decodeOne[taskList](t, q.run("list", "--json").stdout); !slices.Equal(l.Skipped, want) {
			t.Errorf("list --json skipped %q, want %q", l.Skipped, want)
		}
		var lines string
		for _, id := range want {
			lines += fmt.Sprintf(skip, id)
		}
		for _, args := range [][]string{{"list"}, {"work", "--json"}} {
			if out := q.run(args...); out.stderr != lines {
				t.Errorf("%v: stderr=%q, want %q", args, out.stderr, lines)
			}
		}
	})

	t.Run("newline in the name", func(t *testing.T) {
		q := newQueue(t, "ok")
		q.run("list") // makes the task directory
		q.writeTaskFile("20261014T000000-bad\naits: forged", "garbage", 0o600)
		if out := q.run("list"); out.stderr != fmt.Sprintf(skip, `20261014T000000-bad\naits: forged`) {
			t.Errorf("list: stderr=%q", out.stderr)
		}
	})

	t.Run("empty object", func(t *testing.T) {
		q := newQueue(t, "ok")
		q.run("list") // makes the task directory
		q.writeTaskFile("20261014T000000-bad003", "{}", 0o600)
		if l := decodeOne[taskList](t, q.run("list", "--json").stdout); len(l.Tasks) != 0 || !slices.Equal(l.Skipped, []string{"20261014T000000-bad003"}) {
			t.Errorf("list --json: %+v", l)
		}
	})

	t.Run("copied record", func(t *testing.T) {
		q := newQueue(t, "ok")
		a := q.create("hi")
		b, err := os.ReadFile(filepath.Join(q.home, "task", a+".json"))
		if err != nil {
			t.Fatal(err)
		}
		q.writeTaskFile("20261014T000000-c0ffee", string(b), 0o600)
		if w := decodeOne[taskRecord](t, q.run("work", "--json").stdout); w.ID != a || w.Status != "done" {
			t.Errorf("first work: %+v", w)
		}
		if out := q.run("work", "--json"); out.stdout != `{"status":"empty"}`+"\n" {
			t.Errorf("second work ran the copy: %q", out.stdout)
		}
		l := decodeOne[taskList](t, q.run("list", "--json").stdout)
		if len(l.Tasks) != 1 || l.Tasks[0].ID != a || l.Tasks[0].Status != "done" || !slices.Equal(l.Skipped, []string{"20261014T000000-c0ffee"}) {
			t.Errorf("list --json: %+v", l)
		}
	})

	t.Run("show", func(t *testing.T) {
		q := newQueue(t, "ok")
		q.create("hi") // makes the task directory
		for _, body := range []string{"garbage", "{}"} {
			q.writeTaskFile("20261014T000000-bad004", body, 0o600)
			prefix := "task 20261014T000000-bad004 could not be read: "
			out := q.run("show", "20261014T000000-bad004", "--json")
			if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" || !strings.HasPrefix(e.Message, prefix) {
				t.Errorf("show --json %s: code=%d stdout=%q", body, out.code, out.stdout)
			}
			if out := q.run("show", "20261014T000000-bad004"); out.code != 1 || out.stdout != "" || !strings.HasPrefix(out.stderr, "aits: "+prefix) {
				t.Errorf("show %s: code=%d stdout=%q stderr=%q", body, out.code, out.stdout, out.stderr)
			}
		}
	})
}

// lockDir takes the task directory's lock, as another aits command would.
func (q queue) lockDir() func() {
	q.t.Helper()
	f, err := os.OpenFile(filepath.Join(q.home, "task", ".lock"), os.O_RDWR, 0)
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		q.t.Fatal(err)
	}
	return func() { f.Close() }
}

// deadWorker makes task id running as a dead worker leaves it: unlocked, its
// pgid a leftover group running "sh -c script READY args...". The script sets
// its traps and then creates READY ($0); args are $1 and on. It returns the
// group.
func (q queue) deadWorker(id, script string, args ...string) int {
	q.t.Helper()
	ready := filepath.Join(q.t.TempDir(), "ready")
	g := exec.Command("sh", append([]string{"-c", script, ready}, args...)...)
	g.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := g.Start(); err != nil {
		q.t.Fatal(err)
	}
	go func() { _ = g.Wait() }()
	q.t.Cleanup(func() { _ = syscall.Kill(-g.Process.Pid, syscall.SIGKILL) })
	waitFile(q.t, ready) // a signal before the script's trap would end it at once
	q.setRunning(id, map[string]any{"token": "dead", "pgid": g.Process.Pid})
	q.writeLockFile(id)
	return g.Process.Pid
}

// claimThenHoldDir queues task a (with flags), oldest, and a dead worker's
// task whose leftover group ignores SIGTERM, so that work's claim, after
// marking a running, waits to stop that group before it starts a's agent. It
// starts work, waits for the claim, takes the directory lock, checks that a's
// agent has not started yet, and then kills the group so that the agent
// starts while the test holds the lock.
func claimThenHoldDir(t *testing.T, q queue, flags ...string) (string, *started, func()) {
	t.Helper()
	a := q.create("hi", flags...)
	g := q.deadWorker(q.create("dead"), `trap '' TERM; : > "$0"; exec sleep 60`)
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	q.waitLease(a, 0)
	unlock := q.lockDir()
	if r := decodeOne[taskRecord](t, q.run("show", a, "--json").stdout); r.Lease == nil || r.Lease.PGID != 0 {
		t.Fatalf("the agent started before the test held the directory lock: %+v", r.Lease)
	}
	if err := syscall.Kill(-g, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	return a, s, unlock
}

// A worker killed after its agent started, while another command holds the
// directory lock, has still recorded the agent's group: the next list stops
// it instead of leaving it to run unsupervised (P10, #44).
func TestTaskWorkerKilledBeforePgid(t *testing.T) {
	q := newQueue(t, "sleep")
	a, s, unlock := claimThenHoldDir(t, q)
	waitFile(t, filepath.Join(q.path, "child.pid"))
	agent := readPID(t, filepath.Join(q.path, "child.pid"))
	q.waitLease(a, agent) // recorded while the directory lock is held
	if err := s.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	s.waitOrKill(t, 10*time.Second)
	unlock()
	if out := q.run("list"); out.code != 0 {
		t.Fatalf("list: code=%d stderr=%q", out.code, out.stderr)
	}
	if r := decodeOne[taskRecord](t, q.run("show", a, "--json").stdout); r.Status != "failed" || r.Run == nil || r.Run.Status != "worker_died" {
		t.Errorf("after the worker was killed: %+v", r)
	}
	assertGone(t, agent)
	assertGone(t, readPID(t, filepath.Join(q.path, "grandchild.pid")))
}

// A worker that cannot record its agent's group kills the agent at once,
// grace or not, instead of leaving it unrecorded: had the worker died, no
// later command could have stopped it (P10, #56).
func TestTaskWorkPgidNotRecorded(t *testing.T) {
	q := newQueue(t, "ignore_term")
	t.Cleanup(func() { assertNoneRunning(t, q.path) }) // nothing from the agent survives, also when work hangs
	a := q.create("hi")
	dir := filepath.Join(q.home, "task")
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	// Stopped by work's claim once the claim is written, the leftover group
	// makes the task directory read-only.
	q.deadWorker(q.create("dead"), `trap 'chmod 500 "$1"; exit 0' TERM; : > "$0"; sleep 60 & wait`, dir)

	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	out := s.waitOrKill(t, 3*time.Second) // under the 5 s grace
	if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" || !strings.Contains(e.Message, a) {
		t.Errorf("work: code=%d stdout=%q", out.code, out.stdout)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if out := q.run("list"); out.code != 0 {
		t.Fatalf("list: code=%d stderr=%q", out.code, out.stderr)
	}
	if r := decodeOne[taskRecord](t, q.run("show", a, "--json").stdout); r.Status != "failed" || r.Run == nil || r.Run.Status != "worker_died" {
		t.Errorf("after the worker exited: %+v", r)
	}
}

// A run's timeout counts from its agent's start, however long another command
// holds the directory lock (#44).
func TestTaskTimeoutWhileDirLocked(t *testing.T) {
	q := newQueue(t, "sleep")
	_, s, unlock := claimThenHoldDir(t, q, "--timeout", "1s")
	waitFile(t, filepath.Join(q.path, "child.pid"))
	assertGone(t, readPID(t, filepath.Join(q.path, "child.pid")))
	assertGone(t, readPID(t, filepath.Join(q.path, "grandchild.pid")))
	unlock()
	out := s.waitOrKill(t, 15*time.Second)
	if w := decodeOne[taskRecord](t, out.stdout); out.code != 1 || w.Run == nil || w.Run.Status != "timeout" {
		t.Errorf("work: code=%d %+v", out.code, w)
	}
}

// task create reads "-" through the same bound: over 16 MiB is invalid input
// and nothing is queued (#7).
func TestTaskCreatePromptFromStdinBound(t *testing.T) {
	q := newQueue(t, "ok")
	out := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, stdin: strings.Repeat("p", 16<<20+1),
		args: []string{"task", "create", "--agent", "claude", "--cwd", t.TempDir(), "--json", "-"}}.run(t)
	if r := decode(t, out.stdout); out.code != 2 || r.Error == nil || r.Error.Code != "invalid_input" {
		t.Errorf("create: code=%d stdout=%q", out.code, out.stdout)
	}
	if q.queuedAny() {
		t.Errorf("an oversized prompt was queued")
	}
}

// A follow-up runs in its parent's session, with its agent and cwd, given
// neither (#63). The parent's session id is patched to a unique value: the
// fake always reports sess-fake-1.
func TestTaskFollowUpResumesParentSession(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		q := queue{t: t, home: t.TempDir(), path: vendorAs(t, agent, "ok")}
		p := created(t, q.run("create", "--agent", agent, "--cwd", t.TempDir(), "--json", "review"))
		if out := q.run("work"); out.code != 0 {
			t.Fatalf("work: code=%d stderr=%q", out.code, out.stderr)
		}
		parent := decodeOne[taskRecord](t, q.run("show", p, "--json").stdout)
		q.patch(p, map[string]any{"run": map[string]any{"status": "ok", "agent": agent, "session_id": "sess-parent-7", "answer": "a", "finished_at": parent.Run.FinishedAt}})
		f := q.after(p, "fix it")
		w := decodeOne[taskRecord](t, q.run("work", "--json").stdout)
		if w.ID != f || w.Status != "done" || w.After != p || w.Agent != agent || w.Cwd != parent.Cwd {
			t.Errorf("follow-up = %+v", w)
		}
		l := decodeOne[taskList](t, q.run("list", "--json").stdout)
		if i := slices.IndexFunc(l.Tasks, func(e taskListItem) bool { return e.ID == f }); i < 0 || l.Tasks[i].After != p {
			t.Errorf("list = %+v, want %s after %s", l.Tasks, f, p)
		}
		rec := readRecord(t, q.path)
		want := map[string][]string{"agy": {"--conversation", "sess-parent-7"}, "claude": {"--resume", "sess-parent-7"}, "codex": {"resume", "sess-parent-7"}}[agent]
		if i := slices.Index(rec.Args, want[0]); i < 0 || i+1 >= len(rec.Args) || rec.Args[i+1] != want[1] {
			t.Errorf("agent argv = %q, want %q", rec.Args, want)
		}
	})
}

// While a worker runs the parent, a second worker passes over its follow-up
// and claims a newer task; the follow-up stays queued. When the parent then
// fails, list fails the follow-up (#63).
func TestTaskFollowUpWaitsForParent(t *testing.T) {
	q := newQueue(t, "sleep")
	p := q.create("parent")
	f := q.after(p, "follow")
	x := q.create("other")
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	waitFile(t, filepath.Join(q.path, "child.pid"))
	q.waitLease(p, readPID(t, filepath.Join(q.path, "child.pid")))
	other := call{path: vendor(t, "ok"), env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.run(t)
	if w := decodeOne[taskRecord](t, other.stdout); w.ID != x {
		t.Errorf("second worker claimed %s, want %s (not the follow-up %s)", w.ID, x, f)
	}
	if r := decodeOne[taskRecord](t, q.run("show", f, "--json").stdout); r.Status != "queued" {
		t.Errorf("follow-up = %+v, want queued", r)
	}
	s.signal(t, syscall.SIGTERM)
	s.waitOrKill(t, 10*time.Second)
	q.run("list")
	if r := decodeOne[taskRecord](t, q.run("show", f, "--json").stdout); r.Status != "failed" || r.Run == nil ||
		r.Run.Status != "not_started" || r.Run.Message != "its parent task "+p+" failed" {
		t.Errorf("follow-up of a failed parent = %+v", r)
	}
}

// With neither AITS_HOME nor HOME set, every task command is invalid_input,
// says so in its help, and writes nothing; other root failures stay internal
// (#98).
func TestTaskNoRoot(t *testing.T) {
	const msg = "neither AITS_HOME nor HOME is set"
	wd := t.TempDir()
	for _, args := range [][]string{
		{"create", "--agent", "claude", "hi"},
		{"list"},
		{"show", "20000101T000000-000000"},
		{"work"},
	} {
		c := call{dir: wd, env: []string{"HOME=", "AITS_HOME="}, args: append([]string{"task"}, args...)}
		if out := c.run(t); out.code != 2 || out.stdout != "" || out.stderr != "aits: "+msg+"\n" {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, out.code, out.stdout, out.stderr)
		}
		c.args = append(c.args, "--json")
		out := c.run(t)
		if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Code != "invalid_input" || e.Message != msg {
			t.Errorf("%v --json: code=%d stdout=%q, want invalid_input %q", args, out.code, out.stdout, msg)
		}
		if !strings.Contains(helpLine(t, "task", args[0]), "neither AITS_HOME nor HOME set") {
			t.Errorf("task %s --help does not say what happens without AITS_HOME and HOME", args[0])
		}
	}
	if names, err := os.ReadDir(wd); err != nil || len(names) != 0 {
		t.Errorf("working directory holds %v, %v", names, err)
	}
	out := call{env: []string{"AITS_HOME=/dev/null"}, args: []string{"task", "list", "--json"}}.run(t)
	if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" {
		t.Errorf("AITS_HOME a file: code=%d stdout=%q, want internal", out.code, out.stdout)
	}
}

// One list fails every queued follow-up that can never run, a whole chain at
// once (#78, follow-up spec §4, §6).
func TestTaskFollowUpOrphans(t *testing.T) {
	for _, tt := range []struct {
		name   string
		parent func(q queue, p string)
		why    string
	}{
		{"failed", func(q queue, p string) {
			q.patch(p, map[string]any{"status": "failed", "run": map[string]any{"status": "agent_failed", "agent": "claude", "finished_at": time.Now().UTC()}})
		}, "failed"},
		{"gone", func(q queue, p string) {
			if err := os.Remove(q.taskFile(p)); err != nil {
				q.t.Fatal(err)
			}
		}, "does not exist"},
		{"done without a session id", func(q queue, p string) {
			q.patch(p, map[string]any{"status": "done", "run": map[string]any{"status": "ok", "agent": "claude", "answer": "a", "finished_at": time.Now().UTC()}})
		}, "has no session"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := newQueue(t, "ok")
			p := q.create("parent")
			f := q.after(p, "follow")
			g := q.after(f, "follow again")
			// g reads as older than f: the chain must not rely on created_at.
			q.patch(g, map[string]any{"created_at": "2000-01-01T00:00:00Z"})
			tt.parent(q, p)
			if out := q.run("list", "--json"); out.code != 0 {
				t.Fatalf("list: code=%d stdout=%q", out.code, out.stdout)
			}
			for id, msg := range map[string]string{f: "its parent task " + p + " " + tt.why, g: "its parent task " + f + " failed"} {
				if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Status != "failed" || r.Run == nil ||
					r.Run.Status != "not_started" || r.Run.Message != msg {
					t.Errorf("%s = %+v; want not_started %q", id, r, msg)
				}
			}
		})
	}
}

// A follow-up whose worker died does not count against its parent's one
// follow-up once failed, but only after its agent is gone: while list is
// still stopping that agent, a retry is refused, so two agents never resume
// the parent's session at once (P10, #76).
func TestTaskFollowUpRetryWaitsForStop(t *testing.T) {
	q := newQueue(t, "ok")
	p := q.create("parent")
	q.patch(p, map[string]any{"status": "done", "run": map[string]any{"status": "ok", "agent": "claude", "session_id": "sess-p", "answer": "a", "finished_at": time.Now().UTC()}})
	f := q.after(p, "first try")
	g := q.deadWorker(f, `trap '' TERM; : > "$0"; exec sleep 60`) // ignores TERM for the 5s grace
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "list", "--json"}}.start(t)
	q.waitShow(f, func(r taskRecord) bool { return r.Status == "failed" })
	out := q.run("create", "--after", p, "--json", "retry")
	if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Code != "invalid_input" || !strings.Contains(e.Message, f) {
		t.Errorf("retry while %s's agent is being stopped: code=%d stdout=%q", f, out.code, out.stdout)
	}
	_ = syscall.Kill(-g, syscall.SIGKILL) // end the grace period early
	if out := s.waitOrKill(t, 15*time.Second); out.code != 0 {
		t.Fatalf("list: code=%d stderr=%q", out.code, out.stderr)
	}
	q.after(p, "retry")
}

// create --after refuses what it cannot run as asked, and writes nothing
// (#63, spec §4).
func TestTaskCreateAfterInvalid(t *testing.T) {
	q := newQueue(t, "ok")
	p := q.create("parent")
	parent := decodeOne[taskRecord](t, q.run("show", p, "--json").stdout)
	first := q.after(p, "first")
	failed, nosession := q.create("failed"), q.create("no session")
	q.patch(failed, map[string]any{"status": "failed", "run": map[string]any{"status": "timeout", "agent": "claude", "finished_at": parent.CreatedAt}})
	q.patch(nosession, map[string]any{"status": "done", "run": map[string]any{"status": "ok", "agent": "claude", "finished_at": parent.CreatedAt}})
	other := t.TempDir()
	const only = "; only a done task with a session can be followed up"
	for _, tt := range []struct {
		name string
		args []string
		msg  string
	}{
		{"unknown parent", []string{"--after", "20000101T000000-000000"}, "no task 20000101T000000-000000"},
		{"not a task id", []string{"--after", "x"}, "no task x"},
		{"empty after", []string{"--after", ""}, `invalid value "" for flag -after: needs a task id`},
		{"failed parent", []string{"--after", failed}, "task " + failed + " failed" + only},
		{"parent without a session", []string{"--after", nosession}, "task " + nosession + " has no session" + only},
		{"other agent", []string{"--after", p, "--agent", "codex"}, "agent codex is not task " + p + "'s agent claude"},
		{"other cwd", []string{"--after", p, "--cwd", other}, fmt.Sprintf("working directory %q is not task %s's %q", other, p, parent.Cwd)},
		{"second follow-up", []string{"--after", p}, "task " + p + " already has a follow-up: " + first + "; follow up on " + first + " instead"},
	} {
		before := q.count()
		out := q.run(append(append([]string{"create"}, tt.args...), "--json", "x")...)
		if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Code != "invalid_input" || e.Message != tt.msg || q.count() != before {
			t.Errorf("%s: code=%d stdout=%q; want %q", tt.name, out.code, out.stdout, tt.msg)
		}
	}
	// Once the first follow-up has failed, the parent can be followed up again;
	// the same agent and cwd, spelled with a trailing slash, are the parent's.
	q.patch(first, map[string]any{"status": "failed", "run": map[string]any{"status": "not_started", "agent": "claude", "finished_at": parent.CreatedAt}})
	q.after(p, "again", "--cwd", parent.Cwd+"/", "--agent", "claude")
	// An unreadable task file could be another follow-up of the parent:
	// create fails closed, naming it, and writes nothing (P6).
	fresh := q.create("fresh")
	junk := "20000101T000000-00000a"
	q.writeTaskFile(junk, "not json", 0o600)
	before := q.count()
	out := q.run("create", "--after", fresh, "--json", "x")
	want := "cannot tell whether task " + fresh + " already has a follow-up: task " + junk + " could not be read"
	if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "internal" || e.Message != want || q.count() != before {
		t.Errorf("unreadable file: code=%d stdout=%q; want internal %q", out.code, out.stdout, want)
	}
	// A plain create does not look for follow-ups, so it still succeeds (#78).
	q.create("plain")
}

// A --session task runs as shell submit --session does: the agent resumes
// that session; it is claimable at once, shown in show and list, and can be
// followed up like any task (#123).
func TestTaskSessionResumes(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		q := queue{t: t, home: t.TempDir(), path: vendorAs(t, agent, "ok")}
		cwd := t.TempDir()
		id := created(t, q.run("create", "--agent", agent, "--cwd", cwd, "--session", "sess-old-3", "--json", "continue"))
		if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Session != "sess-old-3" || r.After != "" || r.Status != "queued" {
			t.Errorf("show = %+v", r)
		}
		l := decodeOne[taskList](t, q.run("list", "--json").stdout)
		if len(l.Tasks) != 1 || l.Tasks[0].Session != "sess-old-3" {
			t.Errorf("list = %+v", l.Tasks)
		}
		w := decodeOne[taskRecord](t, q.run("work", "--json").stdout)
		if w.ID != id || w.Status != "done" || w.Cwd != cwd {
			t.Errorf("work = %+v", w)
		}
		rec := readRecord(t, q.path)
		want := map[string][]string{"agy": {"--conversation", "sess-old-3"}, "claude": {"--resume", "sess-old-3"}, "codex": {"resume", "sess-old-3"}}[agent]
		if i := slices.Index(rec.Args, want[0]); i < 0 || i+1 >= len(rec.Args) || rec.Args[i+1] != want[1] {
			t.Errorf("agent argv = %q, want %q", rec.Args, want)
		}
		q.after(id, "and then")
	})
}

// create --session refuses what it cannot run as asked, and a second writer
// of one session in the queue, and writes nothing (#123).
func TestTaskCreateSessionInvalid(t *testing.T) {
	q := newQueue(t, "ok")
	done := func(id, session string) {
		q.patch(id, map[string]any{"status": "done", "run": map[string]any{"status": "ok", "agent": "claude", "session_id": session, "answer": "a", "finished_at": time.Now().UTC()}})
	}
	queued := q.create("queued", "--session", "s-queued")
	running := q.create("running", "--session", "s-running")
	q.setRunning(running, map[string]any{"token": "live", "pgid": 0}) // create never reclaims
	p := q.create("parent")
	done(p, "s-parent")
	f := q.after(p, "follow-up") // will continue s-parent
	finished := q.create("finished", "--session", "s-done")
	done(finished, "s-done")
	for _, tt := range []struct {
		name string
		args []string
		msg  string
	}{
		{"with --after", []string{"--agent", "claude", "--session", "s1", "--after", p}, "a task continues either a session or a task, not both: a follow-up continues its parent's session"},
		{"empty session", []string{"--agent", "claude", "--session", ""}, `invalid value "" for flag -session: needs a session id`},
		{"no agent", []string{"--session", "s1"}, "agent is required (one of: agy, claude, codex)"},
		{"bad session id", []string{"--agent", "claude", "--session", "-x"}, `session id "-x" must be letters, digits, '-', '_' or '.', and not start with '-'`},
		{"queued writer", []string{"--agent", "claude", "--session", "s-queued"}, "session s-queued is already continued by task " + queued + "; follow up on " + queued + " instead"},
		{"running writer", []string{"--agent", "claude", "--session", "s-running"}, "session s-running is already continued by task " + running + "; follow up on " + running + " instead"},
		{"queued follow-up", []string{"--agent", "claude", "--session", "s-parent"}, "session s-parent is already continued by task " + f + "; follow up on " + f + " instead"},
	} {
		before := q.count()
		out := q.run(append(append([]string{"create", "--cwd", t.TempDir()}, tt.args...), "--json", "x")...)
		if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Code != "invalid_input" || e.Message != tt.msg || q.count() != before {
			t.Errorf("%s: code=%d stdout=%q; want %q", tt.name, out.code, out.stdout, tt.msg)
		}
	}
	// --after is refused too while a --session task writes the parent's session.
	p2 := q.create("parent 2")
	done(p2, "s-queued")
	out := q.run("create", "--after", p2, "--json", "x")
	if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Message != "session s-queued is already continued by task "+queued+"; follow up on "+queued+" instead" {
		t.Errorf("--after into a queued session: code=%d stdout=%q", out.code, out.stdout)
	}
	// A done task no longer writes its session: it can be continued again.
	q.create("again", "--session", "s-done")
	// A failed one does not either, once its agent is stopped.
	q.patch(queued, map[string]any{"status": "failed", "run": map[string]any{"status": "timeout", "agent": "claude", "finished_at": time.Now().UTC()}})
	q.create("retry", "--session", "s-queued")
}

// A worker_died task's agent may still run until its reclaim has stopped it:
// until then its session cannot be continued (#123, #76).
func TestTaskSessionRetryWaitsForStop(t *testing.T) {
	q := newQueue(t, "ok")
	id := q.create("first try", "--session", "s-died")
	g := q.deadWorker(id, `trap '' TERM; : > "$0"; exec sleep 60`) // ignores TERM for the 5s grace
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "list", "--json"}}.start(t)
	q.waitShow(id, func(r taskRecord) bool { return r.Status == "failed" })
	out := q.run("create", "--agent", "claude", "--session", "s-died", "--json", "retry")
	want := "task " + id + ", which continued session s-died, failed but its agent is still being stopped; try again in a few seconds"
	if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Message != want {
		t.Errorf("retry while %s's agent is being stopped: code=%d stdout=%q", id, out.code, out.stdout)
	}
	_ = syscall.Kill(-g, syscall.SIGKILL) // end the grace period early
	if out := s.waitOrKill(t, 15*time.Second); out.code != 0 {
		t.Fatalf("list: code=%d stderr=%q", out.code, out.stderr)
	}
	q.create("retry", "--session", "s-died")
}

// list --status keeps the tasks with that status, after reclaim; each task
// carries its run without the answer, in JSON and text (#125).
func TestTaskListStatus(t *testing.T) {
	q := newQueue(t, "ok")
	done := q.create("done")
	if out := q.run("work"); out.code != 0 {
		t.Fatalf("work: code=%d stderr=%q", out.code, out.stderr)
	}
	queued := q.create("queued")
	failed := q.create("failed")
	q.patch(failed, map[string]any{"status": "failed", "run": map[string]any{"status": "timeout", "agent": "claude", "session_id": "s-f", "message": "the agent did not finish before the timeout", "answer": "partial", "started_at": "2026-10-28T08:00:00Z", "finished_at": "2026-10-28T08:30:00Z"}})
	dead := q.create("dead")
	q.setRunning(dead, map[string]any{"token": "dead", "pgid": 0})
	q.writeLockFile(dead) // no worker holds it: list reclaims it as worker_died
	junk := "20000101T000000-00000a"
	q.writeTaskFile(junk, "not json", 0o600)
	for status, want := range map[string][]string{
		"queued": {queued}, "running": nil, "done": {done}, "failed": {failed, dead},
	} {
		out := q.run("list", "--status", status, "--json")
		l := decodeOne[taskList](t, out.stdout)
		var ids []string
		for _, e := range l.Tasks {
			if e.Status != status {
				t.Errorf("--status %s listed %s %s", status, e.ID, e.Status)
			}
			ids = append(ids, e.ID)
		}
		if !slices.Equal(ids, want) || !slices.Equal(l.Skipped, []string{junk}) {
			t.Errorf("--status %s: tasks %q skipped %q; want %q and the unreadable file", status, ids, l.Skipped, want)
		}
	}
	l := decodeOne[taskList](t, q.run("list", "--json").stdout)
	byID := map[string]taskListItem{}
	for _, e := range l.Tasks {
		byID[e.ID] = e
	}
	if r := byID[failed].Run; r == nil || r.Status != "timeout" || r.SessionID != "s-f" || r.Message == "" ||
		r.StartedAt != "2026-10-28T08:00:00Z" || r.FinishedAt != "2026-10-28T08:30:00Z" {
		t.Errorf("failed task's run = %+v", r)
	}
	if r := byID[done].Run; r == nil || r.Status != "ok" || r.SessionID == "" || r.FinishedAt == "" {
		t.Errorf("done task's run = %+v", r)
	}
	if r := byID[dead].Run; r == nil || r.Status != "worker_died" || r.StartedAt != "" {
		t.Errorf("reclaimed task's run = %+v", r)
	}
	if byID[queued].Run != nil {
		t.Errorf("queued task has a run: %+v", byID[queued].Run)
	}
	out := q.run("list")
	for id, want := range map[string]string{done: "  done  ok  claude  ", queued: "  queued    claude  ", failed: "  failed  timeout  claude  "} {
		if !strings.Contains(out.stdout, id+want) {
			t.Errorf("text list: %q has no %q", out.stdout, id+want)
		}
	}
	if strings.Contains(q.run("list", "--json").stdout, "partial") {
		t.Errorf("list --json carries the answer")
	}
	bad := q.run("list", "--status", "cancelled", "--json")
	if e := decode(t, bad.stdout).Error; bad.code != 2 || e == nil || e.Code != "invalid_input" {
		t.Errorf("--status cancelled: code=%d stdout=%q", bad.code, bad.stdout)
	}
}

// cancel withdraws a queued task: show, list and wait see it failed with
// run status cancelled, its queued follow-up fails at once, and its session
// is free for a new task (#126).
func TestTaskCancel(t *testing.T) {
	q := newQueue(t, "ok")
	id := q.create("wrong", "--session", "s-123")
	f := q.after(id, "its follow-up")
	out := q.run("cancel", id, "--json")
	c := decodeOne[taskRecord](t, out.stdout)
	if out.code != 0 || c.ID != id || c.Status != "failed" || c.Run == nil || c.Run.Status != "cancelled" ||
		c.Run.FinishedAt == "" || c.Run.StartedAt != "" || c.Lease != nil {
		t.Fatalf("cancel: code=%d %+v", out.code, c)
	}
	if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Run == nil || r.Run.Status != "cancelled" {
		t.Errorf("show = %+v", r)
	}
	if w, ok := q.wait(id).wait(t, 5*time.Second); !ok || w.code != 0 || decodeOne[taskRecord](t, w.stdout).Run.Status != "cancelled" {
		t.Errorf("wait: ended=%v code=%d stdout=%q", ok, w.code, w.stdout)
	}
	if r := decodeOne[taskRecord](t, q.run("show", f, "--json").stdout); r.Status != "failed" || r.Run == nil ||
		r.Run.Status != "not_started" || r.Run.Message != "its parent task "+id+" failed" {
		t.Errorf("follow-up of a cancelled task = %+v", r)
	}
	l := decodeOne[taskList](t, q.run("list", "--status", "failed", "--json").stdout)
	if len(l.Tasks) != 2 || l.Tasks[0].Run == nil || l.Tasks[0].Run.Status != "cancelled" {
		t.Errorf("list = %+v", l.Tasks)
	}
	q.create("right", "--session", "s-123")
	if text := q.run("cancel", q.create("text")); text.code != 0 || !strings.Contains(text.stderr, "cancelled: withdrawn by task cancel") {
		t.Errorf("text cancel: code=%d stderr=%q", text.code, text.stderr)
	}
}

// cancel refuses a task that is not queued, and an unknown id, and changes
// nothing (#126).
func TestTaskCancelRefuses(t *testing.T) {
	q := newQueue(t, "ok")
	done, failed := q.create("done"), q.create("failed")
	q.patch(done, map[string]any{"status": "done", "run": map[string]any{"status": "ok", "agent": "claude", "answer": "a", "finished_at": time.Now().UTC()}})
	q.patch(failed, map[string]any{"status": "failed", "run": map[string]any{"status": "timeout", "agent": "claude", "finished_at": time.Now().UTC()}})
	for _, tt := range []struct{ name, id, msg string }{
		{"done", done, "task " + done + " is done; only a queued or running task can be cancelled"},
		{"failed", failed, "task " + failed + " is failed; only a queued or running task can be cancelled"},
		{"unknown", "20000101T000000-000000", "no task 20000101T000000-000000"},
		{"empty", "", "no task "},
	} {
		before, _ := os.ReadFile(q.taskFile(tt.id))
		out := q.run("cancel", tt.id, "--json")
		after, _ := os.ReadFile(q.taskFile(tt.id))
		if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Code != "invalid_input" || e.Message != tt.msg || string(before) != string(after) {
			t.Errorf("%s: code=%d stdout=%q; want %q, task unchanged", tt.name, out.code, out.stdout, tt.msg)
		}
	}
	if out := q.run("cancel", "--json"); out.code != 2 {
		t.Errorf("no id: code=%d", out.code)
	}
}

// A cancel racing a worker's claim of the same task: exactly one wins. Either
// the cancel withdraws it and the worker finds nothing, or the worker claims
// it and the cancel's stop request finds it running: the agent is stopped,
// or has already finished (#126, #149).
func TestTaskCancelRacesClaim(t *testing.T) {
	q := newQueue(t, "ok")
	for i := range 10 {
		id := q.create("race")
		var work, cancel output
		var wg sync.WaitGroup
		wg.Add(2)
		runWork := func() { defer wg.Done(); work = q.run("work", "--json") }
		runCancel := func() { defer wg.Done(); cancel = q.run("cancel", id, "--json") }
		if i%2 == 0 { // alternate which starts first, so each can win
			go runWork()
			runCancel()
		} else {
			go runCancel()
			runWork()
		}
		wg.Wait()
		r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout)
		worked := !strings.Contains(work.stdout, `"status":"empty"`)
		switch {
		case cancel.code == 0 && !worked && r.Run != nil && r.Run.Status == "cancelled":
		case cancel.code == 0 && worked && r.Status == "done": // the stop request came after the agent had finished
		case cancel.code == 0 && worked && r.Run != nil && r.Run.Status == "stopped":
		default:
			t.Fatalf("cancel code=%d stdout=%q; work stdout=%q; task %+v", cancel.code, cancel.stdout, work.stdout, r)
		}
	}
}

// wait starts "task wait --json" on id with extra flags.
func (q queue) wait(id string, flags ...string) *started {
	q.t.Helper()
	return call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: append([]string{"task", "wait", "--json", id}, flags...)}.start(q.t)
}

// wait blocks while a task is queued and running, and returns it once a
// worker has recorded its run, with exit 0 (#110).
func TestTaskWaitDone(t *testing.T) {
	q := newQueue(t, "ok")
	id := q.create("hi")
	w := q.wait(id)
	if out, ok := w.wait(t, time.Second); ok {
		t.Fatalf("wait returned before the task was worked: code=%d stdout=%q", out.code, out.stdout)
	}
	if out := q.run("work"); out.code != 0 {
		t.Fatalf("work: code=%d stderr=%q", out.code, out.stderr)
	}
	out := w.waitOrKill(t, 10*time.Second)
	if r := decodeOne[taskRecord](t, out.stdout); out.code != 0 || out.stderr != "" || r.ID != id || r.Status != "done" || r.Run == nil || r.Run.Status != "ok" {
		t.Errorf("wait: code=%d stderr=%q %+v", out.code, out.stderr, r)
	}
}

// A task whose worker was killed ends worker_died through wait's own reclaim,
// without waiting out the task's timeout, and its agent is stopped (#110).
func TestTaskWaitWorkerKilled(t *testing.T) {
	q := newQueue(t, "sleep")
	id := q.create("hi")
	s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	waitFile(t, filepath.Join(q.path, "child.pid"))
	pgid := readPID(t, filepath.Join(q.path, "child.pid"))
	q.waitLease(id, pgid)
	w := q.wait(id)
	if err := s.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	s.waitOrKill(t, 10*time.Second)
	out := w.waitOrKill(t, 10*time.Second)
	if r := decodeOne[taskRecord](t, out.stdout); out.code != 0 || r.Status != "failed" || r.Run == nil || r.Run.Status != "worker_died" {
		t.Errorf("wait: code=%d %+v", out.code, r)
	}
	assertGone(t, pgid)
}

// A follow-up whose parent fails ends not_started through wait's reclaim
// rather than being waited for (#110).
func TestTaskWaitFollowUpOfFailed(t *testing.T) {
	q := newQueue(t, "exit_nonzero")
	p := q.create("hi")
	f := q.after(p, "next")
	w := q.wait(f)
	if out := q.run("work"); out.code != 1 {
		t.Fatalf("work: code=%d stderr=%q", out.code, out.stderr)
	}
	out := w.waitOrKill(t, 10*time.Second)
	if r := decodeOne[taskRecord](t, out.stdout); out.code != 0 || r.ID != f || r.Status != "failed" || r.Run == nil || r.Run.Status != "not_started" {
		t.Errorf("wait: code=%d %+v", out.code, r)
	}
}

// --timeout gives up with the timeout error and leaves the task as it was;
// wait creates no lock file, so it cannot make a claim fail (#110).
func TestTaskWaitTimeout(t *testing.T) {
	q := newQueue(t, "ok")
	id := q.create("hi")
	out := q.wait(id, "--timeout", "500ms").waitOrKill(t, 10*time.Second)
	want := "task " + id + " is still queued after 500ms"
	if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "timeout" || e.Message != want {
		t.Errorf("wait: code=%d stdout=%q; want timeout %q", out.code, out.stdout, want)
	}
	// (Not a TestOutputChannels row: the message holds the id, new each run.)
	if text := q.run("wait", "--timeout", "300ms", id); text.code != 1 || text.stdout != "" || text.stderr != "aits: task "+id+" is still queued after 300ms\n" {
		t.Errorf("text: code=%d stdout=%q stderr=%q", text.code, text.stdout, text.stderr)
	}
	if got := helpErrors(t, []string{"task", "wait"})["timeout"]; got != "exit 1" {
		t.Errorf("task wait --help lists timeout with %q, want exit 1", got)
	}
	if _, err := os.Lstat(q.lockFile(id)); !os.IsNotExist(err) {
		t.Errorf("lock file after wait: %v, want none", err)
	}
	if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Status != "queued" {
		t.Errorf("task = %+v, want still queued", r)
	}
}

// A signal stops wait promptly with the stopped error; the task is untouched
// (#110).
func TestTaskWaitStopped(t *testing.T) {
	q := newQueue(t, "ok")
	id := q.create("hi")
	w := q.wait(id)
	if out, ok := w.wait(t, 500*time.Millisecond); ok {
		t.Fatalf("wait returned early: code=%d stdout=%q", out.code, out.stdout)
	}
	w.signal(t, syscall.SIGTERM)
	out := w.waitOrKill(t, 2*time.Second)
	want := "stopped while waiting for task " + id
	if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "stopped" || e.Message != want {
		t.Errorf("wait: code=%d stdout=%q; want stopped %q", out.code, out.stdout, want)
	}
	if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Status != "queued" {
		t.Errorf("task = %+v, want still queued", r)
	}
}

// A running task whose lock file is missing is reported once, as list
// reports it, and waited for (#110).
func TestTaskWaitLockFileMissing(t *testing.T) {
	q := newQueue(t, "ok")
	id := q.create("hi")
	q.setRunning(id, map[string]any{"token": "w", "pgid": 0})
	out := q.wait(id, "--timeout", "1s").waitOrKill(t, 10*time.Second)
	want := "aits: cannot tell whether the worker of task " + id + " is alive: its lock file is missing\n"
	if e := decode(t, out.stdout).Error; out.code != 1 || e == nil || e.Code != "timeout" || out.stderr != want {
		t.Errorf("wait: code=%d stdout=%q stderr=%q; want timeout and %q", out.code, out.stdout, out.stderr, want)
	}
}

// A worker started by the OS scheduler has a bare environment. Every call
// here runs with only PATH, HOME and AITS_HOME, as cron gives: with the agent
// on PATH the task ends done; without it, it ends failed, not_started, at
// once rather than hanging (#109).
func TestTaskScheduledEnvironment(t *testing.T) {
	for _, tt := range []struct{ scenario, status, run string }{
		{"ok", "done", "ok"},
		{"", "failed", "not_started"},
	} {
		q := newQueue(t, tt.scenario)
		id := q.create("hi")
		s := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
		out := s.waitOrKill(t, 10*time.Second)
		if r := decodeOne[taskRecord](t, out.stdout); r.ID != id || r.Status != tt.status || r.Run == nil || r.Run.Status != tt.run {
			t.Errorf("agent %q: work = %+v, want %s %s", tt.scenario, r, tt.status, tt.run)
		}
	}
}

// A scheduled run that overlaps a slow one claims nothing the slow one holds:
// it exits 0, empty, and the running task keeps its worker's lease (#109).
func TestTaskScheduledOverlap(t *testing.T) {
	q := newQueue(t, "sleep")
	id := q.create("slow")
	slow := call{path: q.path, env: []string{"AITS_HOME=" + q.home}, args: []string{"task", "work", "--json"}}.start(t)
	waitFile(t, filepath.Join(q.path, "child.pid"))
	q.waitLease(id, readPID(t, filepath.Join(q.path, "child.pid")))
	before := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout)
	if out := q.run("work", "--json"); out.code != 0 || out.stdout != `{"status":"empty"}`+"\n" {
		t.Errorf("overlapping work: code=%d stdout=%q, want empty", out.code, out.stdout)
	}
	if r := decodeOne[taskRecord](t, q.run("show", id, "--json").stdout); r.Status != "running" || r.Lease == nil || r.Lease.Token != before.Lease.Token {
		t.Errorf("task after the overlapping run = %+v, want running with lease %+v", r, before.Lease)
	}
	slow.signal(t, syscall.SIGTERM)
	slow.waitOrKill(t, 10*time.Second)
}

// --label groups tasks: work claims only its label's, even when another
// label's task is older; list filters by it, with --status too; a
// follow-up takes its parent's label unless it gives one (#131).
func TestTaskLabel(t *testing.T) {
	q := newQueue(t, "ok")
	other := q.create("older, another runbook", "--label", "news")
	first := q.create("radar run 1", "--label", "oss-radar")
	plain := q.create("no label")
	w := decodeOne[taskRecord](t, q.run("work", "--label", "oss-radar", "--json").stdout)
	if w.ID != first || w.Label != "oss-radar" || w.Status != "done" {
		t.Fatalf("work --label oss-radar = %+v, want %s", w, first)
	}
	if out := q.run("work", "--label", "oss-radar", "--json"); out.code != 0 || out.stdout != "{\"status\":\"empty\"}\n" {
		t.Errorf("nothing left with the label: code=%d stdout=%q", out.code, out.stdout)
	}
	if out := q.run("work", "--label", "news", "--agent", "codex", "--json"); out.stdout != "{\"status\":\"empty\"}\n" {
		t.Errorf("--label with another agent claimed: %q", out.stdout)
	}
	q.patch(first, map[string]any{"run": map[string]any{"status": "ok", "agent": "claude", "session_id": "sess-r1", "answer": "a", "finished_at": w.Run.FinishedAt}})
	inherited := q.after(first, "dig into item 2")
	n := decodeOne[taskRecord](t, q.run("work", "--label", "news", "--json").stdout)
	if n.ID != other {
		t.Fatalf("work --label news = %+v, want %s", n, other)
	}
	q.patch(other, map[string]any{"run": map[string]any{"status": "ok", "agent": "claude", "session_id": "sess-n1", "answer": "a", "finished_at": n.Run.FinishedAt}})
	own := q.after(other, "file an issue", "--label", "oss-radar-issues")
	if r := decodeOne[taskRecord](t, q.run("show", inherited, "--json").stdout); r.Label != "oss-radar" {
		t.Errorf("follow-up label %q, want its parent's", r.Label)
	}
	if r := decodeOne[taskRecord](t, q.run("show", own, "--json").stdout); r.Label != "oss-radar-issues" {
		t.Errorf("follow-up --label %q, want its own", r.Label)
	}
	ids := func(args ...string) []string {
		l := decodeOne[taskList](t, q.run(append([]string{"list", "--json"}, args...)...).stdout)
		var out []string
		for _, e := range l.Tasks {
			out = append(out, e.ID)
		}
		return out
	}
	if got := ids("--label", "oss-radar"); !slices.Equal(got, []string{first, inherited}) {
		t.Errorf("list --label oss-radar = %q, want %q", got, []string{first, inherited})
	}
	if got := ids("--label", "oss-radar", "--status", "queued"); !slices.Equal(got, []string{inherited}) {
		t.Errorf("list --label --status queued = %q", got)
	}
	l := decodeOne[taskList](t, q.run("list", "--json").stdout)
	for _, e := range l.Tasks {
		if e.ID == plain && e.Label != "" || e.ID == other && e.Label != "news" {
			t.Errorf("list item %+v", e)
		}
	}
	if strings.Contains(q.run("list", "--json").stdout, `"label":""`) {
		t.Error("an unlabelled task lists an empty label")
	}
	for _, args := range [][]string{
		{"create", "--agent", "claude", "--label", "bad label", "--json", "hi"},
		{"create", "--agent", "claude", "--label", "-x", "--json", "hi"},
		{"create", "--agent", "claude", "--label=", "--json", "hi"},
		{"create", "--agent", "claude", "--label", strings.Repeat("a", 101), "--json", "hi"},
		{"list", "--label", ".hidden", "--json"},
		{"work", "--label", "a/b", "--json"},
	} {
		out := q.run(args...)
		if e := decode(t, out.stdout).Error; out.code != 2 || e == nil || e.Code != "invalid_input" {
			t.Errorf("%q: code=%d stdout=%q", args, out.code, out.stdout)
		}
	}
}
