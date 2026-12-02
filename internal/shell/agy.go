package shell

import (
	"encoding/json"
	"strings"
)

// agySettings are the session-only settings each run gets (--settings, never
// saved), so the user's agentMode and toolPermission never widen it (P9).
// Read-only: the default agent mode and request-review, under which agy
// refuses edits and commands it cannot ask about. --write: workspace edits
// are approved, and commands run without asking only inside the terminal
// sandbox, which keeps them to the workspace with no network. agy has no
// "default" value for --mode: it warns and runs in auto mode (#176).
const (
	agyReadOnly = `{"agentMode":"","toolPermission":"request-review"}`
	agyWrite    = `{"agentMode":"accept-edits","toolPermission":"proceed-in-sandbox","enableTerminalSandbox":true}`
)

// agyArgv runs one headless turn of Antigravity CLI (#176). The prompt goes
// on stdin as a stream-json user event (agyInput), never with -p (P8). aits
// never passes --agent: a custom agent draws quota at four times the
// standard rate (antigravity-cli#1890).
func agyArgv(r Request) []string {
	settings := agyReadOnly
	if r.Write {
		settings = agyWrite
	}
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json", "--settings", settings}
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	if r.Session != "" {
		args = append(args, "--conversation", r.Session)
	}
	return args
}

// agyInput is the prompt as the one user event agy reads; agy ends the run
// when stdin closes after it.
func agyInput(prompt string) string {
	b, _ := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": prompt}})
	return string(b) + "\n" // cannot fail: a string always encodes
}

// agyLoginHint follows agy's "authentication required". On macOS its Google
// login lives in the login keychain, which cron, launchd and SSH cannot read
// (the same limit as claude, #141).
const agyLoginHint = "agy has no login it can read here: run agy once in a terminal to sign in; " +
	"from cron, launchd or SSH on macOS the keychain login cannot be read, so pass GEMINI_API_KEY " +
	`with "modelProvider": "gemini" in agy's settings, or AGY_ADC_AUTH=true (see aits task --help)`

func agyHint(failure string) string {
	if strings.Contains(strings.ToLower(failure), "authentication required") {
		return agyLoginHint
	}
	return ""
}

// agyResult is the payload of agy's result event, one per turn.
type agyResult struct {
	ConversationID string          `json:"conversation_id"`
	Status         string          `json:"status"`
	Response       string          `json:"response"`
	Error          string          `json:"error"`
	FinishedReason string          `json:"finished_reason"`
	DeniedActions  json.RawMessage `json:"denied_actions"`
	Usage          *struct {
		InputTokens     int64 `json:"input_tokens"` // cached ones included
		CacheReadTokens int64 `json:"cache_read_tokens"`
		OutputTokens    int64 `json:"output_tokens"`
	} `json:"usage"`
}

// parseAgy reads one line of `agy --output-format stream-json`. init and
// result carry the conversation id, which is the session id; result carries
// the answer and ends the run. A status other than SUCCESS, or a
// finished_reason, which agy sets only when a turn ended early, is a failure.
// step_update events carry nothing aits keeps.
func parseAgy(ev *events, line []byte) bool {
	var e struct {
		Event          string     `json:"event"`
		ConversationID string     `json:"conversation_id"`
		Result         *agyResult `json:"result"`
	}
	if err := json.Unmarshal(line, &e); err != nil || e.Event == "" {
		return false
	}
	if e.ConversationID != "" {
		ev.setSession(e.ConversationID)
	}
	if e.Event != "result" {
		return true
	}
	r := e.Result
	if r == nil {
		return false
	}
	if r.ConversationID != "" {
		ev.setSession(r.ConversationID)
	}
	if u := r.Usage; u != nil { // for this process: one turn per run
		ev.usage = &Usage{InputTokens: u.InputTokens, CachedInputTokens: u.CacheReadTokens, OutputTokens: u.OutputTokens}
	}
	ev.denied, ev.calls = agyDenied(r.DeniedActions)
	ev.done = true
	if r.Status != "SUCCESS" || r.FinishedReason != "" {
		ev.failed = true
		ev.failure = r.Error
		if ev.failure == "" {
			ev.failure = "status " + r.Status
			if r.FinishedReason != "" {
				ev.failure += ", finished_reason " + r.FinishedReason
			}
		}
		return true
	}
	ev.answer = r.Response
	return true
}

// agyDenied reads the actions agy refused for want of approval, such as
// {"action":"command","display_name":"Bash"}: one entry per kind of action,
// without its target. The list is kept only if every entry names its action
// (P6).
func agyDenied(raw json.RawMessage) ([]string, []DeniedCall) {
	var list []struct {
		Action string `json:"action"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &list) != nil || len(list) == 0 {
		return nil, nil
	}
	var tools []string
	var calls []DeniedCall
	for _, d := range list {
		if d.Action == "" {
			return nil, nil
		}
		tools = append(tools, d.Action)
		calls = append(calls, DeniedCall{Tool: d.Action})
	}
	return tools, calls
}
