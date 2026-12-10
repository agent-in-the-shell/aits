package main

import (
	"encoding/json"
	"strings"
	"testing"
)

type eventListOut struct {
	Status string `json:"status"`
	Events []struct {
		ID         string            `json:"id"`
		Kind       string            `json:"kind"`
		SourceID   string            `json:"source_id"`
		Payload    map[string]string `json:"payload"`
		PutAt      string            `json:"put_at"`
		IngestedAt string            `json:"ingested_at"`
		Seen       int               `json:"seen"`
		Route      string            `json:"route"`
		Note       string            `json:"note"`
	} `json:"events"`
	Truncated bool `json:"truncated"`
}

func (h *home) eventList(args ...string) eventListOut {
	h.t.Helper()
	out := h.run(append([]string{"event", "list", "--json"}, args...)...)
	var r eventListOut
	if err := json.Unmarshal([]byte(out.stdout), &r); err != nil || out.code != 0 {
		h.t.Fatalf("event list %v: code=%d stdout=%q stderr=%q", args, out.code, out.stdout, out.stderr)
	}
	return r
}

// TestEventList runs #192: event list prints recorded events oldest first,
// filtered by kind, kind prefix, payload and age, bounded by --limit.
func TestEventList(t *testing.T) {
	h := newHome(t)
	h.put("pane.done", "--source-id", "p1", "source=sa-watch", "pane=w1")
	h.put("pane.blocked", "--source-id", "p2", "source=other", "pane=w2")
	h.put("pr.merged", "--source-id", "r1", "source=sa-watch")
	h.put("pr.merged", "--source-id", "r1", "source=sa-watch") // a re-send
	s := h.serve()
	h.until("the events", func(st status) bool { return st.Events == 3 && st.Spooled == 0 })
	s.stop(t)

	all := h.eventList()
	if len(all.Events) != 3 || all.Truncated || all.Events[0].SourceID != "p1" || all.Events[2].Kind != "pr.merged" ||
		all.Events[2].Seen != 2 || all.Events[0].Payload["pane"] != "w1" || all.Events[0].IngestedAt == "" {
		t.Errorf("event list = %+v", all)
	}
	for name, c := range map[string]struct {
		args []string
		want []string
	}{
		"kind":         {[]string{"--kind", "pr.merged"}, []string{"r1"}},
		"two kinds":    {[]string{"--kind", "pr.merged", "--kind", "pane.done"}, []string{"p1", "r1"}},
		"prefix":       {[]string{"--kind-prefix", "pane."}, []string{"p1", "p2"}},
		"where":        {[]string{"--where", "source=sa-watch"}, []string{"p1", "r1"}},
		"where two":    {[]string{"--where", "source=sa-watch", "--where", "pane=w1"}, []string{"p1"}},
		"since":        {[]string{"--since", "1ns"}, nil},
		"prefix+where": {[]string{"--kind-prefix", "pane.", "--where", "source=other"}, []string{"p2"}},
	} {
		var got []string
		for _, e := range h.eventList(c.args...).Events {
			got = append(got, e.SourceID)
		}
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
	if r := h.eventList("--limit", "2"); len(r.Events) != 2 || !r.Truncated {
		t.Errorf("--limit 2 = %+v, want 2 and truncated", r)
	}
	if r := h.eventList("--no-payload", "--kind", "pr.merged"); len(r.Events) != 1 || r.Events[0].Payload != nil {
		t.Errorf("--no-payload = %+v", r)
	}
	text := h.run("event", "list", "--kind", "pr.merged")
	if !strings.Contains(text.stdout, "  pr.merged  r1  \n") {
		t.Errorf("text = %q", text.stdout)
	}
	for name, args := range map[string][]string{
		"limit 0":     {"--limit", "0"},
		"bad where":   {"--where", "nokey"},
		"where twice": {"--where", "a=1", "--where", "a=2"},
		"bad kind":    {"--kind", "Pr Merged"},
		"argument":    {"x"},
	} {
		wantError(t, name, h.run(append([]string{"event", "list", "--json"}, args...)...), 2, "invalid_input")
	}
}
