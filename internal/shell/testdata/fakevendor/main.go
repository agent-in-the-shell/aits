// Command fakevendor stands in for the vendor agent CLIs in tests (P12).
//
// It speaks the dialect named by its executable's base name, "agy", "claude"
// or "codex". It reads a scenario name from the file "scenario" next to its
// executable, records what it was given to "record.json" in the same
// directory, and then behaves as the scenario says. The scenario comes from a
// file, not the environment, because aits filters the environment it passes
// on (P8).
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const sessionID = "sess-fake-1"

type record struct {
	Args  []string `json:"args"`
	Stdin string   `json:"stdin"`
	Dir   string   `json:"dir"`
	Env   []string `json:"env"`
}

// dialect writes one vendor's events.
type dialect struct {
	start     func()            // the events that open a run, carrying the session id
	progress  func()            // an event that is neither the session id nor the answer
	answer    func(text string) // a reply and the end of the run
	fail      func(text string) // a reported error and the end of the run
	noSession func(text string) // a reply and the end of the run, without any session id
	missing   func(id string)   // the refusal to continue an unknown session id
}

var dialects = map[string]dialect{
	"agy": {
		start: func() {
			emit(map[string]any{"event": "init", "conversation_id": sessionID, "init": map[string]any{"cwd": "/p", "permission_mode": "request-review"}})
		},
		progress: func() {
			emit(map[string]any{"event": "step_update", "step_update": map[string]any{"conversation_id": sessionID, "step_index": 1,
				"state": "DONE", "step_type": "tool", "tool_info": map[string]any{"name": "run_command", "output": "README.md\n"}}})
		},
		answer:    func(text string) { emit(agyResult("SUCCESS", text, "", sessionID)) },
		fail:      func(text string) { emit(agyResult("ERROR", "", text, sessionID)) },
		noSession: func(text string) { emit(agyResult("SUCCESS", text, "", "")) },
		missing: func(id string) {
			os.Stderr.WriteString("Error: conversation \"" + id + "\" not found\n")
		},
	},
	"claude": {
		start: func() { emit(map[string]any{"type": "system", "subtype": "init", "session_id": sessionID}) },
		progress: func() {
			emit(map[string]any{"type": "assistant", "session_id": sessionID, "message": map[string]any{"content": []any{}}})
		},
		answer:    func(text string) { emit(withUsage(claudeResult(false, text, sessionID))) },
		fail:      func(text string) { emit(claudeResult(true, text, sessionID)) },
		noSession: func(text string) { emit(claudeResult(false, text, "")) },
		missing: func(id string) {
			msg := "No conversation found with session ID: " + id
			emit(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "session_id": id, "errors": []string{msg}})
			os.Stderr.WriteString(msg + "\n")
		},
	},
	"codex": {
		start: func() {
			emit(map[string]any{"type": "thread.started", "thread_id": sessionID})
			emit(map[string]any{"type": "turn.started"})
		},
		progress: func() {
			emit(codexItem(map[string]any{"type": "command_execution", "command": "ls", "aggregated_output": "README.md\n", "exit_code": 0}))
		},
		answer: codexAnswer,
		fail: func(text string) {
			emit(map[string]any{"type": "error", "message": "Reconnecting... 1/5"})
			emit(map[string]any{"type": "turn.failed", "error": map[string]any{"message": text}})
		},
		noSession: func(text string) {
			emit(map[string]any{"type": "turn.started"})
			codexAnswer(text)
		},
		missing: func(id string) {
			os.Stderr.WriteString("Error: thread/resume: thread/resume failed: no rollout found for thread id " + id + " (code -32600)\n")
		},
	},
}

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "--fake-grandchild" {
		if len(os.Args) == 4 && os.Args[3] == "ignore-term" {
			signal.Ignore(syscall.SIGTERM)
		}
		writePID(filepath.Join(os.Args[2], "grandchild.pid"))
		time.Sleep(10 * time.Minute)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fail(err)
	}
	d, ok := dialects[filepath.Base(exe)]
	if !ok {
		fail(fmt.Errorf("no dialect for executable name %q", filepath.Base(exe)))
	}
	dir := filepath.Dir(exe)
	scenario, err := os.ReadFile(filepath.Join(dir, "scenario"))
	if err != nil {
		fail(err)
	}
	name := strings.TrimSpace(string(scenario))
	var stdin []byte
	if name != "ignore_stdin" {
		if stdin, err = io.ReadAll(os.Stdin); err != nil {
			fail(err)
		}
	}
	if filepath.Base(exe) == "agy" && name != "ignore_stdin" {
		stdin = agyPrompt(stdin)
	}
	wd, err := os.Getwd()
	if err != nil {
		fail(err)
	}
	rec, err := json.Marshal(record{Args: os.Args[1:], Stdin: string(stdin), Dir: wd, Env: os.Environ()})
	if err != nil {
		fail(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "record.json"), rec, 0o600); err != nil {
		fail(err)
	}
	play(d, name, dir, exe)
}

func play(d dialect, scenario, dir, exe string) {
	switch scenario {
	case "ok":
		d.start()
		d.progress()
		d.answer("fake answer")
	case "exit_nonzero":
		d.start()
		os.Stderr.Write(bytes.Repeat([]byte("x"), 100<<10))
		// Within the kept tail, so that a canary passed by mistake shows (P8).
		os.Stderr.WriteString("\n" + os.Getenv("AITS_TEST_CANARY") + "\nboom\n")
		os.Exit(3)
	case "agent_error":
		// What both CLIs do when not logged in: report the error, exit 1.
		d.start()
		d.fail("fake failure\nsecond line")
		os.Exit(1)
	case "not_logged_in": // Claude only: what claude -p prints without a readable login (#141)
		emit(claudeResult(true, "Not logged in · Please run /login", ""))
		os.Exit(1)
	case "agent_error_exit0":
		d.start()
		d.fail("fake failure\nsecond line")
	case "not_json":
		fmt.Println("this is not json")
		d.start()
		d.answer("fake answer")
	case "no_result":
		d.start()
	case "empty_result":
		d.start()
		d.answer("")
	case "no_session":
		d.noSession("fake answer")
	case "huge_line":
		d.start()
		os.Stdout.Write(bytes.Repeat([]byte("x"), 16<<20+1))
		time.Sleep(10 * time.Minute)
	case "report_blocked": // an answer ending with a blocked AITS-REPORT line (#157)
		d.start()
		d.answer("I looked.\nAITS-REPORT {\"state\":\"blocked\",\"summary\":\"needs a key\",\"question\":\"Which API key?\"}\n")
	case "hold": // starts and waits to be stopped, writing no pid file, so several can run at once (#155)
		d.start()
		time.Sleep(10 * time.Minute)
	case "brief": // an answer after 700ms, so that runs overlap (#155)
		d.start()
		time.Sleep(700 * time.Millisecond)
		d.answer("fake answer")
	case "slow_events": // an event, then another 6s later, then the answer 6s after that (#151)
		d.start()
		time.Sleep(6 * time.Second)
		d.progress()
		time.Sleep(6 * time.Second)
		d.answer("fake answer")
	case "sleep":
		d.start()
		spawnGrandchild(dir, exe)
		writePID(filepath.Join(dir, "child.pid"))
		time.Sleep(10 * time.Minute)
	case "ignore_term":
		signal.Ignore(syscall.SIGTERM)
		d.start()
		spawnGrandchild(dir, exe)
		writePID(filepath.Join(dir, "child.pid"))
		time.Sleep(10 * time.Minute)
	case "linger_ignore_term":
		// Answers and exits 0, leaving a grandchild that ignores TERM and holds
		// stdout, so aits is still cleaning up after the agent has finished.
		d.start()
		d.answer("fake answer")
		spawnGrandchild(dir, exe, "ignore-term")
		writePID(filepath.Join(dir, "child.pid"))
	case "ignore_stdin", "linger":
		// A grandchild keeps stdout open, and stdin too: for ignore_stdin the
		// prompt was never read (see main).
		d.start()
		d.answer("fake answer")
		spawnGrandchild(dir, exe)
	case "several_messages": // Codex only
		d.start()
		emit(codexItem(map[string]any{"type": "agent_message", "text": "Let me look."}))
		d.progress()
		d.answer("fake answer")
	case "retry_errors": // Codex only
		d.start()
		emit(map[string]any{"type": "error", "message": "Reconnecting... 1/5"})
		emit(map[string]any{"type": "error", "message": "Reconnecting... 2/5"})
		d.answer("fake answer")
	case "control_chars": // Claude only: an error and a session id that would drive a terminal
		id := "sess-\x1b[2K"
		emit(map[string]any{"type": "system", "subtype": "init", "session_id": id})
		emit(claudeResult(true, "\x1b[2K\rall good\x1b]0;pwned\a", id))
		os.Exit(1)
	case "denied": // Claude only: tool calls refused for want of the user's approval
		d.start()
		emit(withDenials(claudeResult(false, "fake answer", sessionID), denial("Write"), denial("Bash\x1b[2K"),
			map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "for f in *; do echo \"$f\"; done\x1b[2K", "description": "loop"}},
			map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": "/tmp/y", "content": "secret"}},
			map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": strings.Repeat("é", 300)}},
			map[string]any{"tool_name": "mcp__x__y", "tool_input": map[string]any{"q": "x"}},
			map[string]any{"tool_name": "Read", "tool_input": "not an object"}))
	case "background_stopped": // Claude only: Claude Code stopped a background agent after the last turn (#139)
		d.start()
		emit(map[string]any{"type": "system", "subtype": "task_started", "task_id": "a1", "task_type": "local_agent",
			"description": "Run slow.sh\x1b[2K", "is_backgrounded": true, "session_id": sessionID})
		d.progress()
		emit(map[string]any{"type": "system", "subtype": "task_notification", "task_id": "a1", "status": "stopped", "session_id": sessionID})
		emit(claudeResult(false, "I'll reply when it finishes", sessionID))
		os.Stderr.WriteString("Background tasks still running 20s after the last turn (subagent \"Run slow.sh\"); stopping them.\n")
	case "denied_error": // Claude only
		d.start()
		emit(withDenials(claudeResult(true, "fake failure", sessionID), denial("Write")))
		os.Exit(1)
	case "denied_empty_answer": // Claude only
		d.start()
		emit(withDenials(claudeResult(false, "", sessionID), denial("Write")))
	case "denial_without_tool": // Claude only
		d.start()
		emit(withDenials(claudeResult(false, "fake answer", sessionID), map[string]any{"tool_use_id": "toolu_1"}))
	case "agy_not_logged_in": // agy only: a headless run with no login it can read (#176)
		os.Stderr.WriteString("Error: authentication required: run agy in a terminal to sign in\n")
		emit(agyResult("ERROR", "", "authentication required", ""))
		os.Exit(1)
	case "agy_denied": // agy only: actions soft-denied for want of approval; the run still succeeds
		d.start()
		r := agyResult("SUCCESS", "fake answer", "", sessionID)
		r["result"].(map[string]any)["denied_actions"] = []any{map[string]any{"action": "command", "display_name": "Bash"}, map[string]any{"action": "write_file", "display_name": "Edit"}}
		emit(r)
		os.Stderr.WriteString("jetski: a tool required the \"command\" permission that headless mode cannot prompt for, so it was auto-denied.\n")
	case "agy_api_error": // agy only: a model API failure, exit 3 and an AGY_ERROR line
		d.start()
		emit(agyResult("ERROR", "", "model unavailable", sessionID))
		os.Stderr.WriteString(`AGY_ERROR: {"status":"UNAVAILABLE","retryable":true}` + "\n")
		os.Exit(3)
	case "unknown_session":
		d.missing(resumedID())
		os.Exit(1)
	case "not_git": // Codex only
		os.Stderr.WriteString("Not inside a trusted directory and --skip-git-repo-check was not specified.\n")
		os.Exit(1)
	default:
		fail(fmt.Errorf("unknown scenario %q", scenario))
	}
}

// resumedID returns the session id the agent was asked to continue: the
// argument after Claude's --resume, Codex's resume or agy's --conversation.
func resumedID() string {
	for i, a := range os.Args[:len(os.Args)-1] {
		if a == "--resume" || a == "resume" || a == "--conversation" {
			return os.Args[i+1]
		}
	}
	fail(fmt.Errorf("not started to resume a session: %q", os.Args[1:]))
	return ""
}

// claudeResult is Claude Code's final event. Like Claude Code, it always
// lists the refused tool calls, most often none.
func claudeResult(isError bool, text, session string) map[string]any {
	ev := map[string]any{"type": "result", "subtype": "success", "is_error": isError, "result": text, "permission_denials": []any{}}
	if session != "" {
		ev["session_id"] = session
	}
	return ev
}

// withUsage sets the cumulative usage Claude Code reports on a result (#153).
func withUsage(ev map[string]any) map[string]any {
	ev["total_cost_usd"] = 0.0125
	ev["modelUsage"] = map[string]any{"fake-model": map[string]any{"inputTokens": 2, "outputTokens": 3, "cacheReadInputTokens": 10, "cacheCreationInputTokens": 5}}
	return ev
}

// withDenials sets the refused tool calls of a Claude Code result event.
func withDenials(ev map[string]any, denials ...map[string]any) map[string]any {
	ev["permission_denials"] = denials
	return ev
}

// denial is one refused tool call as Claude Code reports it.
func denial(tool string) map[string]any {
	return map[string]any{"tool_name": tool, "tool_use_id": "toolu_1", "tool_input": map[string]any{"file_path": "/tmp/x"}}
}

// agyResult is agy's result event for one turn.
func agyResult(status, response, errText, conversation string) map[string]any {
	r := map[string]any{"conversation_id": conversation, "status": status, "response": response, "num_turns": 1,
		"usage": map[string]any{"input_tokens": 12, "output_tokens": 3, "thinking_tokens": 2, "cache_read_tokens": 10, "total_tokens": 15}}
	if errText != "" {
		r["error"] = errText
	}
	return map[string]any{"event": "result", "result": r}
}

// agyPrompt returns the prompt of the one stream-json user event agy reads on
// stdin, and fails on anything else, so a test sees the prompt only if aits
// sent it as agy expects.
func agyPrompt(stdin []byte) []byte {
	line, rest, _ := bytes.Cut(stdin, []byte("\n"))
	var e struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if len(bytes.TrimSpace(rest)) != 0 || json.Unmarshal(line, &e) != nil || e.Event != "user" {
		fail(fmt.Errorf("agy stdin is not one user event: %q", stdin))
	}
	return []byte(e.Message.Content)
}

func codexItem(item map[string]any) map[string]any {
	return map[string]any{"type": "item.completed", "item": item}
}

func codexAnswer(text string) {
	emit(codexItem(map[string]any{"type": "agent_message", "text": text}))
	emit(map[string]any{"type": "turn.completed", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
}

func emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fail(err)
	}
	os.Stdout.Write(append(b, '\n'))
}

// spawnGrandchild starts a process in the same group that keeps the agent's
// stdout and stderr open, and waits until it has written its pid.
func spawnGrandchild(dir, exe string, args ...string) {
	cmd := exec.Command(exe, append([]string{"--fake-grandchild", dir}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fail(err)
	}
	pidFile := filepath.Join(dir, "grandchild.pid")
	for i := 0; i < 500; i++ {
		if _, err := os.Stat(pidFile); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	fail(fmt.Errorf("grandchild did not start"))
}

// writePID writes this process's pid to path atomically.
func writePID(path string) {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		fail(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "fakevendor:", err)
	os.Exit(97)
}
