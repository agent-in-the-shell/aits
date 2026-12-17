package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// health runs aits-gw health with args and returns its error message ("" when healthy).
func (h *home) health(args ...string) string {
	h.t.Helper()
	out := h.run(append([]string{"health", "--json"}, args...)...)
	if out.code == 0 {
		var r struct {
			Status    string            `json:"status"`
			Incidents []json.RawMessage `json:"incidents"`
		}
		decode(h.t, out.stdout, &r)
		if r.Status != "ok" || len(r.Incidents) != 0 {
			h.t.Fatalf("health ok = %+v", r)
		}
		return ""
	}
	if out.code != 1 || !strings.Contains(out.stdout, `"code":"unhealthy"`) {
		h.t.Fatalf("health: code=%d %q %q", out.code, out.stdout, out.stderr)
	}
	var e struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	decode(h.t, out.stdout, &e)
	return e.Error.Message
}

// TestHealth runs #203: health fails, one line per incident, when serve is
// down or has not ticked, the spool stalls, a producer is silent or behind,
// the super-agent does not claim, or an escalation reached the health tier;
// and passes when none holds.
func TestHealth(t *testing.T) {
	h := newHome(t)
	if m := h.health(); !strings.Contains(m, "serve_down") {
		t.Errorf("before serve: %q", m)
	}
	h.put("job.failed", "--source-id", "s1")
	time.Sleep(20 * time.Millisecond)
	if m := h.health("--spool", "10ms"); !strings.Contains(m, "spool_stalled") {
		t.Errorf("stalled spool: %q", m)
	}
	unlock := h.holdLock()
	if m := h.health(); !strings.Contains(m, "clock_stalled") || strings.Contains(m, "serve_down") {
		t.Errorf("held lock without serve ticking: %q", m)
	}
	unlock()

	s := h.serve("--timer", "escalate=1s", "--timer", "repeat=1h")
	eventually(t, "a healthy gw", func() bool { return h.health() == "" })
	if m := h.health("--producer", "github=1m"); !strings.Contains(m, "producer_silent:github") || !strings.Contains(m, "never sent") {
		t.Errorf("no heartbeat: %q", m)
	}
	h.put("producer.heartbeat", "--source-id", "github-1", "producer=github", "oldest_unconfirmed_s=0")
	eventually(t, "the heartbeat", func() bool { return h.health("--producer", "github=1m") == "" })
	h.put("producer.heartbeat", "--source-id", "github-2", "producer=github", "oldest_unconfirmed_s=600")
	eventually(t, "the producer behind", func() bool {
		return strings.Contains(h.health("--producer", "github=1m"), "producer_behind:github")
	})
	if st := h.status(); st.Undeclared != 0 {
		t.Errorf("heartbeats counted as undeclared: %+v", st)
	}

	// The super-agent's own item, overdue: super-agent, then health.
	h.item("open", "--owner", "super-agent", "--key", "task:check:x", "--title", "Check X", "--by", "lead-a", "--due", "1s")
	time.Sleep(100 * time.Millisecond)
	if m := h.health("--super-agent", "10ms"); !strings.Contains(m, "super_agent_idle") {
		t.Errorf("idle super-agent: %q", m)
	}
	eventually(t, "the escalation at the health tier", func() bool {
		return strings.Contains(h.health(), "escalated:item-")
	})
	s.stop(t)
	wantError(t, "bad producer", h.run("health", "--producer", "github", "--json"), 2, "invalid_input")
}
