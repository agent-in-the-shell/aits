package shell

import (
	"encoding/json"
	"slices"
	"testing"
)

// The lines follow the stream-json examples in agy's headless docs (#176).
const (
	agyInit    = `{"event":"init","conversation_id":"c3b6","init":{"cwd":"/p","tools":["run_command"],"permission_mode":"request-review"}}`
	agyStep    = `{"event":"step_update","step_update":{"conversation_id":"c3b6","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"Hi\n"}}`
	agySuccess = `{"event":"result","result":{"conversation_id":"c3b6","status":"SUCCESS","response":"Hi\n","duration_seconds":6.8,"num_turns":1,"usage":{"input_tokens":10418,"output_tokens":589,"thinking_tokens":551,"cache_read_tokens":8113,"total_tokens":11007}}}`
)

func TestParseAgy(t *testing.T) {
	tests := []struct {
		name    string
		lines   []string
		want    events
		badLine bool
	}{
		{"success", []string{agyInit, agyStep, agySuccess}, events{sessionID: "c3b6", answer: "Hi\n", done: true,
			usage: &Usage{InputTokens: 10418, CachedInputTokens: 8113, OutputTokens: 589}}, false},
		{"error status", []string{agyInit,
			`{"event":"result","result":{"conversation_id":"c3b6","status":"ERROR","response":"part","error":"quota exhausted"}}`},
			events{sessionID: "c3b6", done: true, failed: true, failure: "quota exhausted"}, false},
		{"cut short", []string{agyInit,
			`{"event":"result","result":{"conversation_id":"c3b6","status":"SUCCESS","response":"part","finished_reason":"print_timeout"}}`},
			events{sessionID: "c3b6", done: true, failed: true, failure: "status SUCCESS, finished_reason print_timeout"}, false},
		{"empty conversation id", []string{`{"event":"init","conversation_id":"","init":{}}`,
			`{"event":"result","result":{"conversation_id":"","status":"SUCCESS","response":"Hi"}}`},
			events{answer: "Hi", done: true}, false},
		{"result without payload", []string{agyInit, `{"event":"result"}`}, events{sessionID: "c3b6"}, true},
		{"not an event", []string{`{"type":"result"}`}, events{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ev events
			bad := false
			for _, l := range tt.lines {
				if !parseAgy(&ev, []byte(l)) {
					bad = true
				}
			}
			if bad != tt.badLine {
				t.Errorf("bad line = %v, want %v", bad, tt.badLine)
			}
			if ev.sessionID != tt.want.sessionID || ev.answer != tt.want.answer || ev.done != tt.want.done ||
				ev.failed != tt.want.failed || ev.failure != tt.want.failure {
				t.Errorf("events = %+v, want %+v", ev, tt.want)
			}
			if (ev.usage == nil) != (tt.want.usage == nil) || ev.usage != nil && *ev.usage != *tt.want.usage {
				t.Errorf("usage = %+v, want %+v", ev.usage, tt.want.usage)
			}
		})
	}
}

func TestAgyDenied(t *testing.T) {
	tests := []struct {
		raw   string
		tools []string
		calls []DeniedCall
	}{
		// As agy 1.5.21 reports a refused command and a refused edit.
		{`[{"action":"command","display_name":"Bash"},{"action":"write_file","display_name":"Edit"}]`,
			[]string{"command", "write_file"}, []DeniedCall{{Tool: "command"}, {Tool: "write_file"}}},
		{`[]`, nil, nil},
		{`null`, nil, nil},
		{`[{"action":"command"},{"display_name":"Bash"}]`, nil, nil}, // an entry without an action drops the list (P6)
		{`["command"]`, nil, nil},
	}
	for _, tt := range tests {
		tools, calls := agyDenied(json.RawMessage(tt.raw))
		if !slices.Equal(tools, tt.tools) || !slices.Equal(calls, tt.calls) {
			t.Errorf("%s: tools %q calls %+v, want %q %+v", tt.raw, tools, calls, tt.tools, tt.calls)
		}
	}
}

func TestAgyArgvAndInput(t *testing.T) {
	base := []string{"--input-format", "stream-json", "--output-format", "stream-json"}
	tests := []struct {
		r    Request
		want []string
	}{
		{Request{}, append(slices.Clone(base), "--settings", agyReadOnly)},
		{Request{Write: true, Model: "gemini-4-hydrogen-medium", Session: "c3b6"},
			append(slices.Clone(base), "--settings", agyWrite, "--model", "gemini-4-hydrogen-medium", "--conversation", "c3b6")},
	}
	for _, tt := range tests {
		got := agyArgv(tt.r)
		if !slices.Equal(got, tt.want) {
			t.Errorf("argv(%+v) = %q, want %q", tt.r, got, tt.want)
		}
		for _, a := range got {
			if a == "--agent" || a == "--dangerously-skip-permissions" || a == "-p" || a == "--mode" {
				t.Errorf("argv has %s: %q", a, got)
			}
		}
	}
	var e struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	in := agyInput("line one\nline \"two\"")
	if err := json.Unmarshal([]byte(in), &e); err != nil || e.Event != "user" || e.Message.Content != "line one\nline \"two\"" ||
		in[len(in)-1] != '\n' || slices.Contains([]byte(in[:len(in)-1]), '\n') {
		t.Errorf("input = %q (%v)", in, err)
	}
}

// The settings are JSON objects of agy's settings keys, so agy cannot read
// them as a file path.
func TestAgySettings(t *testing.T) {
	for _, s := range []string{agyReadOnly, agyWrite} {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil || m["toolPermission"] == nil {
			t.Errorf("%s: %v", s, err)
		}
	}
}

func TestAgyHint(t *testing.T) {
	if agyHint("Error: authentication required: run agy to sign in") != agyLoginHint || agyHint("quota exhausted") != "" {
		t.Error("hint")
	}
}
