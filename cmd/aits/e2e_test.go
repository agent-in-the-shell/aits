package main

import (
	"bytes"
	"cmp"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-in-the-shell/aits/internal/shell"
)

var (
	aitsBin     string // the aits binary under test (P12)
	aitsVersion string // the main module version Go recorded in aitsBin
	fakeBin     string // the fake vendor executable
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "aits-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	aitsBin = filepath.Join(dir, "aits")
	fakeBin = filepath.Join(dir, "fakevendor")
	for pkg, out := range map[string]string{".": aitsBin, "../../internal/shell/testdata/fakevendor": fakeBin} {
		build := exec.Command("go", "build", "-o", out, pkg)
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if b, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n%s", pkg, err, b)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	info, err := buildinfo.ReadFile(aitsBin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	aitsVersion = info.Main.Version
	// Run aits once: the first run of a freshly built executable can be slow
	// (macOS assesses it), and a test that signals aits must not race that
	// first start against main installing its handler.
	_ = exec.Command(aitsBin, "--help").Run()
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// agentNames are the agents every shared scenario runs against: all of them,
// so a new agent fails here until the fake vendor speaks its dialect.
var agentNames = shell.Agents()

// eachAgent runs f as a parallel subtest for every agent.
func eachAgent(t *testing.T, f func(t *testing.T, agent string)) {
	t.Helper()
	for _, agent := range agentNames {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			f(t, agent)
		})
	}
}

// agentArgv is the argv each agent must be started with; the prompt is never
// in it (P8).
var agentArgv = map[string][]string{
	"agy":    {"--input-format", "stream-json", "--output-format", "stream-json", "--settings", agyReadOnly},
	"claude": {"-p", "--output-format", "stream-json", "--verbose"},
	"codex":  {"exec", "--json", "-s", "read-only", "-"},
}

// vendor installs the fake vendor as claude, set to scenario.
func vendor(t *testing.T, scenario string) string {
	t.Helper()
	return vendorAs(t, "claude", scenario)
}

// vendorAs installs the fake vendor under the name agent, set to scenario,
// in a fresh directory and returns the directory, for use as PATH. The fake
// speaks the dialect its executable name says.
func vendorAs(t *testing.T, agent, scenario string) string {
	t.Helper()
	dir := t.TempDir()
	// A hard link, not a symlink: os.Executable resolves symlinks, and the fake
	// must find its scenario file and its name in this directory.
	if err := os.Link(fakeBin, filepath.Join(dir, agent)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scenario"), []byte(scenario), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// call is one invocation of the aits binary, always with a temporary HOME and
// AITS_HOME (P12).
type call struct {
	bin   string // the aits binary; empty means aitsBin
	path  string // PATH for aits; empty means an empty directory
	dir   string // aits's working directory; empty means the test's
	stdin string
	env   []string // extra KEY=VALUE entries
	args  []string
}

type output struct {
	stdout, stderr string
	code           int
}

func (c call) command(t *testing.T) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	path := c.path
	if path == "" {
		path = t.TempDir()
	}
	cmd := exec.Command(cmp.Or(c.bin, aitsBin), c.args...)
	cmd.Dir = c.dir
	cmd.Env = append([]string{"PATH=" + path, "HOME=" + t.TempDir(), "AITS_HOME=" + t.TempDir()}, c.env...)
	cmd.Stdin = strings.NewReader(c.stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	return cmd, &stdout, &stderr
}

func (c call) run(t *testing.T) output {
	t.Helper()
	cmd, stdout, stderr := c.command(t)
	return finish(t, cmd.Run(), stdout, stderr)
}

func finish(t *testing.T, err error, stdout, stderr *bytes.Buffer) output {
	t.Helper()
	code := 0
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		t.Fatalf("run aits: %v", err)
	}
	return output{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

func submitArgs(extra ...string) []string { return agentArgs("claude", extra...) }

func agentArgs(agent string, extra ...string) []string {
	return append([]string{"shell", "submit", "--agent", agent}, extra...)
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type submitResult struct {
	Status      string       `json:"status"`
	Agent       string       `json:"agent"`
	SessionID   string       `json:"session_id"`
	Answer      string       `json:"answer"`
	ExitCode    *int         `json:"exit_code"`
	DurationMS  *int64       `json:"duration_ms"`
	StderrTail  string       `json:"stderr_tail"`
	Message     string       `json:"message"`
	DeniedTools []string     `json:"denied_tools"`
	DeniedCalls []deniedCall `json:"denied_calls"`
	Stopped     []string     `json:"stopped_tasks"`
	Usage       *usage       `json:"usage"`
	Dir         string       `json:"dir"`
	Error       *errorBody   `json:"error"`
}

type usage struct {
	InputTokens       int64    `json:"input_tokens"`
	CachedInputTokens int64    `json:"cached_input_tokens"`
	OutputTokens      int64    `json:"output_tokens"`
	CostUSD           *float64 `json:"cost_usd"`
}

type deniedCall struct {
	Tool  string `json:"tool"`
	Input string `json:"input"`
}

// decodeOne parses stdout as exactly one JSON object with known fields (P5).
func decodeOne[T any](t *testing.T, stdout string) T {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	var v T
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, stdout)
	}
	if _, err := dec.Token(); err != io.EOF {
		t.Fatalf("stdout holds more than one JSON value: %q", stdout)
	}
	return v
}

func decode(t *testing.T, stdout string) submitResult {
	t.Helper()
	return decodeOne[submitResult](t, stdout)
}

type record struct {
	Args  []string `json:"args"`
	Stdin string   `json:"stdin"`
	Dir   string   `json:"dir"`
	Env   []string `json:"env"`
}

func readRecord(t *testing.T, dir string) record {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		t.Fatalf("the fake agent did not run: %v", err)
	}
	var r record
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// ran reports whether the fake agent in dir was started.
func ran(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "record.json"))
	return err == nil
}

func TestSubmitSuccess(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		bin, work := vendorAs(t, agent, "ok"), t.TempDir()
		out := call{path: bin, args: agentArgs(agent, "--cwd", work, "--json", "Summarize this repo")}.run(t)
		if out.code != 0 {
			t.Fatalf("exit %d, stdout %q, stderr %q", out.code, out.stdout, out.stderr)
		}
		r := decode(t, out.stdout)
		if r.Status != "ok" || r.Agent != agent || r.SessionID != "sess-fake-1" || r.Answer != "fake answer" ||
			r.ExitCode == nil || *r.ExitCode != 0 || r.DurationMS == nil || r.Message != "" || r.Error != nil {
			t.Fatalf("result = %+v", r)
		}
		if strings.Contains(out.stdout, "denied_tools") { // none were refused (#100)
			t.Errorf("stdout = %q", out.stdout)
		}
		rec := readRecord(t, bin)
		if rec.Stdin != "Summarize this repo" {
			t.Errorf("agent stdin = %q", rec.Stdin)
		}
		if want := agentArgv[agent]; !slices.Equal(rec.Args, want) {
			t.Errorf("agent argv = %q, want %q (the prompt must not be in argv)", rec.Args, want)
		}
		wantDir, _ := filepath.EvalSymlinks(work)
		if gotDir, _ := filepath.EvalSymlinks(rec.Dir); gotDir != wantDir {
			t.Errorf("agent dir = %q, want %q", gotDir, wantDir)
		}
	})
}

func TestSubmitTextOutput(t *testing.T) {
	out := call{path: vendor(t, "ok"), args: submitArgs("hello")}.run(t)
	if out.code != 0 || out.stdout != "fake answer\n" || out.stderr != "session: sess-fake-1\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
}

func TestSubmitPromptFromStdin(t *testing.T) {
	bin := vendor(t, "ok")
	out := call{path: bin, stdin: "from stdin", args: submitArgs("--json", "-")}.run(t)
	if out.code != 0 {
		t.Fatalf("exit %d: %s", out.code, out.stdout)
	}
	if rec := readRecord(t, bin); rec.Stdin != "from stdin" {
		t.Errorf("agent stdin = %q", rec.Stdin)
	}
}

func TestSubmitLargePromptFromStdin(t *testing.T) {
	bin := vendor(t, "ok")
	prompt := strings.Repeat("p", 1<<20)
	out := call{path: bin, stdin: prompt, args: submitArgs("--json", "-")}.run(t)
	if out.code != 0 {
		t.Fatalf("exit %d: %s", out.code, out.stdout)
	}
	if rec := readRecord(t, bin); rec.Stdin != prompt {
		t.Errorf("agent got %d bytes of prompt, want %d", len(rec.Stdin), len(prompt))
	}
}

func TestSubmitRelativeCwd(t *testing.T) {
	bin, parent := vendor(t, "ok"), t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	out := call{path: bin, dir: parent, args: submitArgs("--cwd", "sub", "--json", "hi")}.run(t)
	if out.code != 0 {
		t.Fatalf("exit %d: %s", out.code, out.stdout)
	}
	wantDir, _ := filepath.EvalSymlinks(filepath.Join(parent, "sub"))
	if gotDir, _ := filepath.EvalSymlinks(readRecord(t, bin).Dir); gotDir != wantDir {
		t.Errorf("agent dir = %q, want %q", gotDir, wantDir)
	}
}

func TestSubmitAgentNotFound(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		out := call{args: agentArgs(agent, "--json", "hi")}.run(t)
		if r := decode(t, out.stdout); out.code != 1 || r.Error == nil || r.Error.Code != "agent_not_found" {
			t.Fatalf("code=%d stdout=%q", out.code, out.stdout)
		}
	})
}

// What the fake's control_chars and denied scenarios report, raw and as text
// mode shows it (#83, #100).
const (
	ctrlSession, ctrlSessionShown = "sess-\x1b[2K", `sess-\x1b[2K`
	ctrlError, ctrlErrorShown     = "\x1b[2K\rall good\x1b]0;pwned\a", `\x1b[2K\rall good\x1b]0;pwned\a`
	ctrlTool, ctrlToolShown       = "Bash\x1b[2K", `Bash\x1b[2K` // a tool the denied scenario names
)

// deniedCalls are the calls the fake's denied scenario reports refused, as
// aits gives them: the main argument only, cut to 500 bytes (#136).
var deniedCalls = []deniedCall{
	{"Write", "/tmp/x"},
	{ctrlTool, "/tmp/x"},
	{"Bash", "for f in *; do echo \"$f\"; done\x1b[2K"},
	{"Write", "/tmp/y"},
	{"Bash", strings.Repeat("é", 248) + "…"},
	{"mcp__x__y", ""},
	{"Read", ""},
}

// deniedTools are the tools of deniedCalls.
func deniedTools() []string {
	var tools []string
	for _, c := range deniedCalls {
		tools = append(tools, c.Tool)
	}
	return tools
}

// In text mode, the agent's error and session id reach the terminal with
// their control characters spelled as Go escapes, as session search prints
// transcript text; --json keeps them as the agent sent them (P5, #83).
func TestSubmitEscapesAgentText(t *testing.T) {
	bin := vendor(t, "control_chars")
	out := call{path: bin, args: submitArgs("hi")}.run(t)
	if want := "aits: agent_failed: the agent reported an error: " + ctrlErrorShown + "\nsession: " + ctrlSessionShown + "\n"; out.code != 1 || out.stderr != want {
		t.Errorf("text: code=%d stderr=%q, want %q", out.code, out.stderr, want)
	}
	out = call{path: bin, args: submitArgs("--json", "hi")}.run(t)
	if r := decode(t, out.stdout); r.Message != "the agent reported an error: "+ctrlError || r.SessionID != ctrlSession {
		t.Errorf("--json: %+v", r)
	}
}

// Tool calls Claude Code refused for want of the user's approval are named,
// in order, on every status, without changing it: the agent may have
// finished another way (P5, #100). TestOutputChannels checks text mode.
func TestSubmitDeniedTools(t *testing.T) {
	for _, tt := range []struct {
		scenario, status string
		code             int
		denied           []string
	}{
		{"denied", "ok", 0, deniedTools()},
		{"denied_error", "agent_failed", 1, []string{"Write"}},
		{"denied_empty_answer", "bad_agent_output", 1, []string{"Write"}},
		// Denials aits cannot read are not taken as none (P6).
		{"denial_without_tool", "bad_agent_output", 1, nil},
	} {
		out := call{path: vendor(t, tt.scenario), args: submitArgs("--json", "hi")}.run(t)
		r := decode(t, out.stdout)
		if out.code != tt.code || r.Status != tt.status || !slices.Equal(r.DeniedTools, tt.denied) {
			t.Errorf("%s: code=%d %+v", tt.scenario, out.code, r)
		}
		if len(r.DeniedCalls) != len(tt.denied) || tt.scenario == "denied" && !slices.Equal(r.DeniedCalls, deniedCalls) {
			t.Errorf("%s: denied_calls %q", tt.scenario, r.DeniedCalls)
		}
	}
}

// TestSubmitBackground pins #139: Claude Code is told to wait for background
// work unless the caller sets its own limit, and an answer written before
// that work was stopped is incomplete, never ok (P6).
func TestSubmitBackground(t *testing.T) {
	const ceiling = "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"
	bin := vendor(t, "background_stopped")
	out := call{path: bin, env: []string{ceiling + "=5000"}, args: submitArgs("--json", "hi")}.run(t)
	r := decode(t, out.stdout)
	if out.code != 1 || r.Status != "incomplete" || r.Answer != "I'll reply when it finishes" ||
		!slices.Equal(r.Stopped, []string{"Run slow.sh\x1b[2K"}) || r.SessionID != "sess-fake-1" {
		t.Fatalf("code=%d %+v", out.code, r)
	}
	if env := readRecord(t, bin).Env; !slices.Contains(env, ceiling+"=0") || slices.Contains(env, ceiling+"=5000") {
		t.Errorf("not passed: the agent got %q", env)
	}
	out = call{path: bin, env: []string{ceiling + "=5000"}, args: submitArgs("--env", ceiling, "hi")}.run(t)
	if env := readRecord(t, bin).Env; !slices.Contains(env, ceiling+"=5000") || slices.Contains(env, ceiling+"=0") {
		t.Errorf("passed: the agent got %q", env)
	}
	if out.code != 1 || out.stdout != "" || !strings.Contains(out.stderr, "aits: incomplete: ") ||
		!strings.Contains(out.stderr, "stopped: Run slow.sh\\x1b[2K\n") {
		t.Errorf("text mode: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	codex := vendorAs(t, "codex", "ok")
	out = call{path: codex, args: agentArgs("codex", "--json", "hi")}.run(t)
	if env := readRecord(t, codex).Env; out.code != 0 || slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, ceiling) }) {
		t.Errorf("codex: code=%d env %q", out.code, env)
	}
}

// TestSubmitNotLoggedIn pins #141: Claude Code's "Not logged in" names the
// likely cause of a scheduled run's failure, and other errors keep theirs.
func TestSubmitNotLoggedIn(t *testing.T) {
	out := call{path: vendor(t, "not_logged_in"), args: submitArgs("--json", "hi")}.run(t)
	r := decode(t, out.stdout)
	if out.code != 1 || r.Status != "agent_failed" ||
		!strings.HasPrefix(r.Message, "the agent reported an error: Not logged in · Please run /login; ") ||
		!strings.Contains(r.Message, "login keychain") || !strings.Contains(r.Message, "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatalf("code=%d %+v", out.code, r)
	}
	eachAgent(t, func(t *testing.T, agent string) {
		out := call{path: vendorAs(t, agent, "agent_error"), args: agentArgs(agent, "--json", "hi")}.run(t)
		if r := decode(t, out.stdout); r.Message != "the agent reported an error: fake failure" {
			t.Errorf("message %q", r.Message)
		}
	})
}

// An agent CLI that is found but cannot be started is agent_start_failed,
// and nothing runs (P6, #60).
func TestSubmitAgentStartFailed(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, agent), []byte("not a program\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		out := call{path: bin, args: agentArgs(agent, "--json", "hi")}.run(t)
		if r := decode(t, out.stdout); out.code != 1 || r.Error == nil || r.Error.Code != "agent_start_failed" || r.Status != "" {
			t.Fatalf("code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
		}
	})
}

// An agent first found in a relative PATH entry is refused: it would resolve
// against aits's directory, not the agent's (P6).
func TestSubmitRelativePATHEntry(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		bin := vendorAs(t, agent, "ok")
		out := call{dir: bin, path: ".:" + bin, args: agentArgs(agent, "--json", "hi")}.run(t)
		if r := decode(t, out.stdout); out.code != 1 || r.Error == nil || r.Error.Code != "agent_not_found" {
			t.Fatalf("code=%d stdout=%q", out.code, out.stdout)
		}
	})
}

func TestSubmitInvalidInputStartsNothing(t *testing.T) {
	tests := []struct {
		name string
		args []string
		code string
	}{
		{"unknown flag", submitArgs("--bogus", "hi"), "unknown_flag"},
		{"unknown agent", []string{"shell", "submit", "--agent", "nope", "hi"}, "invalid_input"},
		{"missing agent", []string{"shell", "submit", "hi"}, "invalid_input"},
		{"empty prompt", submitArgs("   "), "invalid_input"},
		{"prompt and dash", submitArgs("hi", "-"), "invalid_input"},
		{"no prompt", submitArgs(), "invalid_input"},
		{"missing cwd", submitArgs("--cwd", "/nonexistent/aits-test", "hi"), "invalid_input"},
		{"empty cwd", submitArgs("--cwd=", "hi"), "invalid_input"},
		{"empty cwd value", submitArgs("--cwd", "", "hi"), "invalid_input"},
		{"zero timeout", submitArgs("--timeout", "0s", "hi"), "invalid_input"},
		{"bad timeout", submitArgs("--timeout", "soon", "hi"), "invalid_input"},
		{"unset env", submitArgs("--env", "AITS_TEST_UNSET", "hi"), "invalid_input"},
		{"bad write", submitArgs("--write=abc", "hi"), "invalid_input"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := vendor(t, "ok")
			out := call{path: bin, args: append(tt.args, "--json")}.run(t)
			r := decode(t, out.stdout)
			if out.code != 2 || r.Error == nil || r.Error.Code != tt.code || out.stderr != "" {
				t.Errorf("code=%d stdout=%q stderr=%q, want exit 2, error %s and no stderr", out.code, out.stdout, out.stderr, tt.code)
			}
			if ran(bin) {
				t.Errorf("the agent was started")
			}
		})
	}
}

// The canary is a secret in aits's environment that reaches neither the agent
// nor aits's own output (P8). The fake agent prints it on stderr if it gets it.
const (
	canaryName   = "AITS_TEST_CANARY"
	canarySecret = "secret-canary"
	canary       = canaryName + "=" + canarySecret
)

func assertNoCanary(t *testing.T, out output) {
	t.Helper()
	if strings.Contains(out.stdout+out.stderr, canarySecret) {
		t.Errorf("the canary secret is in aits's output: stdout=%q stderr=%q", out.stdout, out.stderr)
	}
}

func TestSubmitEnvironment(t *testing.T) {
	own := map[string][]string{
		"agy":    {"GEMINI_API_KEY", "GOOGLE_GEMINI_BASE_URL", "AGY_ADC_AUTH", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_QUOTA_PROJECT", "GOOGLE_CLOUD_LOCATION"},
		"claude": {"ANTHROPIC_API_KEY", "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN"},
		"codex":  {"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_HOME"},
	}
	eachAgent(t, func(t *testing.T, agent string) {
		bin := vendorAs(t, agent, "ok")
		env := []string{canary, "AITS_TEST_PASSED=passed-value"}
		for _, names := range own {
			for _, n := range names {
				env = append(env, n+"=v-"+n)
			}
		}
		out := call{path: bin, env: env, args: agentArgs(agent, "--env", "AITS_TEST_PASSED", "--json", "hi")}.run(t)
		if out.code != 0 {
			t.Fatalf("exit %d: %s", out.code, out.stdout)
		}
		assertNoCanary(t, out)
		got := readRecord(t, bin).Env
		if !slices.Contains(got, "AITS_TEST_PASSED=passed-value") {
			t.Errorf("--env variable missing from %q", got)
		}
		for _, kv := range got {
			if strings.HasPrefix(kv, canaryName+"=") || strings.HasPrefix(kv, "AITS_HOME=") {
				t.Errorf("variable outside the allowlist reached the agent: %s", kv)
			}
		}
		if !slices.ContainsFunc(got, func(kv string) bool { return strings.HasPrefix(kv, "HOME=") }) {
			t.Errorf("allowlisted HOME missing from %q", got)
		}
		for owner, names := range own {
			for _, n := range names {
				if has := slices.Contains(got, n+"=v-"+n); has != (owner == agent) {
					t.Errorf("%s passed to %s: %v, want %v", n, agent, has, owner == agent)
				}
			}
		}
	})
}

func TestSubmitAgentFailed(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		out := call{path: vendorAs(t, agent, "exit_nonzero"), env: []string{canary}, args: agentArgs(agent, "--json", "hi")}.run(t)
		assertNoCanary(t, out)
		r := decode(t, out.stdout)
		if out.code != 1 || r.Status != "agent_failed" || r.ExitCode == nil || *r.ExitCode != 3 ||
			r.SessionID != "sess-fake-1" || r.Answer != "" || r.Message != "the agent exited with code 3" {
			t.Fatalf("code=%d result=%+v", out.code, r)
		}
		if !strings.HasSuffix(r.StderrTail, "boom\n") || len(r.StderrTail) > 4096 {
			t.Errorf("stderr_tail: %d bytes ending %q", len(r.StderrTail), r.StderrTail[max(0, len(r.StderrTail)-10):])
		}
	})
}

func TestSubmitAgentReportsError(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		for scenario, exit := range map[string]int{"agent_error": 1, "agent_error_exit0": 0} {
			t.Run(scenario, func(t *testing.T) {
				out := call{path: vendorAs(t, agent, scenario), args: agentArgs(agent, "--json", "hi")}.run(t)
				r := decode(t, out.stdout)
				if out.code != 1 || r.Status != "agent_failed" || r.ExitCode == nil || *r.ExitCode != exit ||
					r.SessionID != "sess-fake-1" || r.Answer != "" || r.Message != "the agent reported an error: fake failure" {
					t.Fatalf("code=%d result=%+v", out.code, r)
				}
			})
		}
	})
}

func TestSubmitBadOutput(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		for scenario, session := range map[string]string{
			"not_json":     "sess-fake-1", // the session id arrives after the bad line
			"no_result":    "sess-fake-1",
			"empty_result": "sess-fake-1",
			"no_session":   "",
		} {
			t.Run(scenario, func(t *testing.T) {
				out := call{path: vendorAs(t, agent, scenario), args: agentArgs(agent, "--json", "hi")}.run(t)
				r := decode(t, out.stdout)
				if out.code != 1 || r.Status != "bad_agent_output" || r.SessionID != session || r.Answer != "" || r.Message == "" {
					t.Fatalf("code=%d result=%+v, want session_id %q", out.code, r, session)
				}
			})
		}
	})
}

// resumeArgv is the argv each agent must be started with to continue session
// sess-fake-1.
var resumeArgv = map[string][]string{
	"agy":    {"--input-format", "stream-json", "--output-format", "stream-json", "--settings", agyReadOnly, "--conversation", "sess-fake-1"},
	"claude": {"-p", "--output-format", "stream-json", "--verbose", "--resume", "sess-fake-1"},
	"codex":  {"exec", "--json", "-s", "read-only", "resume", "sess-fake-1", "-"},
}

func TestSubmitResume(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		bin := vendorAs(t, agent, "ok")
		out := call{path: bin, args: agentArgs(agent, "--session", "sess-fake-1", "--json", "next step")}.run(t)
		if r := decode(t, out.stdout); out.code != 0 || r.Status != "ok" || r.SessionID != "sess-fake-1" {
			t.Fatalf("code=%d result=%+v", out.code, r)
		}
		rec := readRecord(t, bin)
		if want := resumeArgv[agent]; !slices.Equal(rec.Args, want) {
			t.Errorf("agent argv = %q, want %q (the prompt must not be in argv)", rec.Args, want)
		}
		if rec.Stdin != "next step" {
			t.Errorf("agent stdin = %q", rec.Stdin)
		}
	})
}

// A session id goes into the agent's argv, so an empty one, or one that could
// be read as a flag, is refused before anything starts (P6).
func TestSubmitInvalidSession(t *testing.T) {
	eachAgent(t, func(t *testing.T, agent string) {
		for _, id := range []string{"", "--dangerously-skip-permissions"} {
			bin := vendorAs(t, agent, "ok")
			out := call{path: bin, args: agentArgs(agent, "--session="+id, "--json", "hi")}.run(t)
			if r := decode(t, out.stdout); out.code != 2 || r.Error == nil || r.Error.Code != "invalid_input" {
				t.Errorf("--session=%q: code=%d stdout=%q", id, out.code, out.stdout)
			}
			if ran(bin) {
				t.Errorf("--session=%q: the agent was started", id)
			}
		}
	})
}

func TestSubmitUnknownSession(t *testing.T) {
	reason := map[string]string{
		"agy":    `conversation "sess-fake-1" not found`,
		"claude": "No conversation found with session ID: sess-fake-1",
		"codex":  "no rollout found for thread id sess-fake-1",
	}
	eachAgent(t, func(t *testing.T, agent string) {
		out := call{path: vendorAs(t, agent, "unknown_session"), args: agentArgs(agent, "--session", "sess-fake-1", "--json", "hi")}.run(t)
		r := decode(t, out.stdout)
		if out.code != 1 || r.Status != "agent_failed" || r.ExitCode == nil || *r.ExitCode != 1 ||
			!strings.Contains(r.Message+"\n"+r.StderrTail, reason[agent]) {
			t.Fatalf("code=%d result=%+v", out.code, r)
		}
	})
}

// An explicitly empty --cwd is refused, never read as "the current
// directory" (P6), with the same message as session search.
func TestSubmitEmptyCwd(t *testing.T) {
	bin := vendor(t, "ok")
	out := call{path: bin, args: submitArgs("--cwd=", "--json", "hi")}.run(t)
	if r := decode(t, out.stdout); out.code != 2 || r.Error == nil ||
		r.Error.Message != `invalid value "" for flag -cwd: needs a directory` {
		t.Errorf("--json: code=%d stdout=%q", out.code, out.stdout)
	}
	out = call{path: bin, args: submitArgs("--cwd", "", "hi")}.run(t)
	if out.code != 2 || out.stdout != "" || !strings.HasPrefix(out.stderr, "aits: ") || strings.Count(out.stderr, "\n") != 1 {
		t.Errorf("text: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	if ran(bin) {
		t.Error("the agent was started")
	}
}

// A prompt on stdin over 16 MiB is invalid input and starts nothing; exactly
// 16 MiB is taken (#7).
func TestSubmitPromptFromStdinBound(t *testing.T) {
	bin := vendor(t, "ok")
	out := call{path: bin, stdin: strings.Repeat("p", 16<<20+1), args: submitArgs("--json", "-")}.run(t)
	if r := decode(t, out.stdout); out.code != 2 || r.Error == nil || r.Error.Code != "invalid_input" || ran(bin) {
		t.Errorf("over the bound: code=%d stdout=%q ran=%v", out.code, out.stdout, ran(bin))
	}
	prompt := strings.Repeat("p", 16<<20)
	out = call{path: bin, stdin: prompt, args: submitArgs("--json", "-")}.run(t)
	if rec := readRecord(t, bin); out.code != 0 || len(rec.Stdin) != len(prompt) {
		t.Errorf("at the bound: code=%d, agent got %d bytes", out.code, len(rec.Stdin))
	}
}
