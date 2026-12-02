package shell

import (
	"cmp"
	"encoding/json"
	"strings"
)

// agyArgv runs one headless turn of Antigravity CLI (#176). The prompt goes
// on stdin as a stream-json user event (agyInput), never with -p (P8). Every
// run names its mode, so a mode in the user's settings never widens it (P9):
// default soft-denies edits and, under the default toolPermission, commands;
// --write approves workspace edits and runs commands in the terminal sandbox.
// aits never passes --agent: a custom agent draws quota at four times the
// standard rate (antigravity-cli#1890).
func agyArgv(r Request) []string {
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json"}
	if r.Write {
		args = append(args, "--mode", "accept-edits", "--sandbox")
	} else {
		args = append(args, "--mode", "default")
	}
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
	if u := r.Usage; u != nil { // for the whole conversation so far: one turn per run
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

// agyDenied reads the actions agy refused for want of approval. agy names an
// action in its permission rule syntax, action(target), or as an object with
// a name; the list is kept only if every entry names its action (P6).
func agyDenied(raw json.RawMessage) ([]string, []DeniedCall) {
	var list []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &list) != nil || len(list) == 0 {
		return nil, nil
	}
	var tools []string
	var calls []DeniedCall
	for _, item := range list {
		var c DeniedCall
		var s string
		if json.Unmarshal(item, &s) == nil {
			c.Tool, c.Input = s, ""
			if name, rest, ok := strings.Cut(s, "("); ok && strings.HasSuffix(rest, ")") {
				c.Tool, c.Input = name, rest[:len(rest)-1]
			}
		} else {
			var o struct {
				Action   string `json:"action"`
				Tool     string `json:"tool"`
				ToolName string `json:"tool_name"`
				Name     string `json:"name"`
				Target   string `json:"target"`
			}
			if json.Unmarshal(item, &o) != nil {
				return nil, nil
			}
			c.Tool = cmp.Or(o.Action, o.Tool, o.ToolName, o.Name)
			c.Input = o.Target
		}
		if c.Tool == "" {
			return nil, nil
		}
		c.Input = cut(c.Input, deniedInputMax)
		tools = append(tools, c.Tool)
		calls = append(calls, c)
	}
	return tools, calls
}
