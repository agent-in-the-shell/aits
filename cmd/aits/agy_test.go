package main

import (
	"slices"
	"strings"
	"testing"
)

// agyReadOnly and agyWrite are the --settings each agy run gets, as checked
// against agy 1.5.21: refused edits and commands without --write; workspace
// edits and sandboxed commands with it (#176).
const (
	agyReadOnly = `{"agentMode":"","toolPermission":"request-review"}`
	agyWrite    = `{"agentMode":"accept-edits","toolPermission":"proceed-in-sandbox","enableTerminalSandbox":true}`
)

// agy-specific behaviour (#176); the shared scenarios run against agy through
// eachAgent. The fake agy fails unless its stdin is exactly one stream-json
// user event, and records that event's content as the prompt.

// A prompt with quotes and newlines arrives intact inside the one JSON event.
func TestAgyPromptEvent(t *testing.T) {
	bin := vendorAs(t, "agy", "ok")
	prompt := "line one\nline \"two\"\n{\"event\":\"user\"}"
	out := call{path: bin, stdin: prompt, args: agentArgs("agy", "--json", "-")}.run(t)
	if out.code != 0 {
		t.Fatalf("code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	if rec := readRecord(t, bin); rec.Stdin != prompt || slices.Contains(rec.Args, prompt) {
		t.Errorf("agent got prompt %q, argv %q", rec.Stdin, rec.Args)
	}
}

// Soft-denied actions are reported like Claude Code's refusals, and the run
// is still ok.
func TestAgyDenied(t *testing.T) {
	out := call{path: vendorAs(t, "agy", "agy_denied"), args: agentArgs("agy", "--json", "hi")}.run(t)
	r := decode(t, out.stdout)
	want := []deniedCall{{Tool: "command"}, {Tool: "write_file"}}
	if out.code != 0 || r.Status != "ok" || !slices.Equal(r.DeniedTools, []string{"command", "write_file"}) || !slices.Equal(r.DeniedCalls, want) {
		t.Fatalf("code=%d result=%+v", out.code, r)
	}
}

// An API failure is agent_failed with agy's error and exit code; usage is
// what agy reported.
func TestAgyAPIError(t *testing.T) {
	out := call{path: vendorAs(t, "agy", "agy_api_error"), args: agentArgs("agy", "--json", "hi")}.run(t)
	r := decode(t, out.stdout)
	if out.code != 1 || r.Status != "agent_failed" || r.ExitCode == nil || *r.ExitCode != 3 ||
		r.Message != "the agent reported an error: model unavailable" || !strings.Contains(r.StderrTail, "AGY_ERROR:") {
		t.Fatalf("code=%d result=%+v", out.code, r)
	}
	if u := r.Usage; u == nil || u.InputTokens != 12 || u.CachedInputTokens != 10 || u.OutputTokens != 3 || u.CostUSD != nil {
		t.Errorf("usage = %+v", r.Usage)
	}
}

// With no login agy can read, the message says what to do instead.
func TestAgyNotLoggedIn(t *testing.T) {
	out := call{path: vendorAs(t, "agy", "agy_not_logged_in"), args: agentArgs("agy", "--json", "hi")}.run(t)
	r := decode(t, out.stdout)
	if out.code != 1 || r.Status != "agent_failed" || !strings.Contains(r.Message, "authentication required") ||
		!strings.Contains(r.Message, "GEMINI_API_KEY") {
		t.Fatalf("code=%d result=%+v", out.code, r)
	}
}

// aits turns off agy's self-update, unless the caller passes the variable.
func TestAgyAutoUpdateOff(t *testing.T) {
	const name = "AGY_CLI_DISABLE_AUTO_UPDATE"
	bin := vendorAs(t, "agy", "ok")
	call{path: bin, env: []string{name + "=false"}, args: agentArgs("agy", "--json", "hi")}.run(t)
	if env := readRecord(t, bin).Env; !slices.Contains(env, name+"=true") || slices.Contains(env, name+"=false") {
		t.Errorf("env = %q", env)
	}
	bin = vendorAs(t, "agy", "ok")
	call{path: bin, env: []string{name + "=false"}, args: agentArgs("agy", "--env", name, "--json", "hi")}.run(t)
	if env := readRecord(t, bin).Env; !slices.Contains(env, name+"=false") || slices.Contains(env, name+"=true") {
		t.Errorf("--env: env = %q", env)
	}
}

// agy reads allow rules only from its settings, so --allow-tool is refused
// before anything starts.
func TestAgyAllowToolInvalid(t *testing.T) {
	bin := vendorAs(t, "agy", "ok")
	out := call{path: bin, args: agentArgs("agy", "--allow-tool", "command(git)", "--json", "hi")}.run(t)
	if r := decode(t, out.stdout); out.code != 2 || r.Error == nil || r.Error.Code != "invalid_input" || ran(bin) {
		t.Fatalf("code=%d stdout=%q ran=%v", out.code, out.stdout, ran(bin))
	}
}

// agy's transcripts cannot be searched: asking is invalid_input with the
// reason, and a search of every agent still works.
func TestAgySessionSearch(t *testing.T) {
	home := transcripts(t)
	out := call{env: []string{"HOME=" + home}, args: []string{"session", "search", "--json", "--agent", "agy", "process"}}.run(t)
	if r := decode(t, out.stdout); out.code != 2 || r.Error == nil || r.Error.Code != "invalid_input" ||
		!strings.Contains(r.Error.Message, "agy conversations list") {
		t.Fatalf("code=%d stdout=%q", out.code, out.stdout)
	}
	out = call{env: []string{"HOME=" + home}, args: []string{"session", "search", "--json", "process"}}.run(t)
	if s := decodeSearch(t, out.stdout); out.code != 0 || len(s.Results) == 0 {
		t.Fatalf("code=%d stdout=%q", out.code, out.stdout)
	}
}
