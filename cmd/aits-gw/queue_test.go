package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type deliveryOut struct {
	Status     string            `json:"status"`
	QueuedAt   string            `json:"queued_at"`
	AckedAt    string            `json:"acked_at"`
	WaitedS    int64             `json:"waited_s"`
	Delivery   string            `json:"delivery"`
	Route      string            `json:"route"`
	Role       string            `json:"role"`
	State      string            `json:"state"`
	Urgent     bool              `json:"urgent"`
	Version    int               `json:"version"`
	Token      string            `json:"token"`
	FollowUp   map[string]string `json:"follow_up"`
	Failures   int               `json:"failures"`
	Cooldown   string            `json:"cooldown_until"`
	Hops       []string          `json:"hops"`
	Handover   string            `json:"handover"`
	Anomaly    string            `json:"anomaly_item"`
	LeaseUntil string            `json:"lease_until"`
	Claims     int               `json:"claims"`
	Released   string            `json:"released"`
	Requires   map[string]string `json:"requires"`
	AckedHow   string            `json:"acked_how"`
	SourceID   string            `json:"source_id"`
	Event      *struct {
		ID       string            `json:"id"`
		Kind     string            `json:"kind"`
		SourceID string            `json:"source_id"`
		Payload  map[string]string `json:"payload"`
		PutAt    string            `json:"put_at"`
	} `json:"event"`
}

type queueOut struct {
	Status string `json:"status"`
	Routes []struct {
		Route          string `json:"route"`
		Queued         int    `json:"queued"`
		Claimed        int    `json:"claimed"`
		LeaseExpired   int    `json:"lease_expired"`
		Unread         int    `json:"unread"`
		Anomaly        int    `json:"anomaly"`
		OldestQueuedAt string `json:"oldest_queued_at"`
		OldestWaitS    int64  `json:"oldest_wait_s"`
	} `json:"routes"`
	Deliveries []deliveryOut `json:"deliveries"`
}

func (h *home) queue(route string) queueOut {
	h.t.Helper()
	args := []string{"queue", "--json"}
	if route != "" {
		args = append(args, "--route", route)
	}
	out := h.run(args...)
	var q queueOut
	decode(h.t, out.stdout, &q)
	if out.code != 0 {
		h.t.Fatalf("queue: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	return q
}

// counts returns queued, claimed and lease_expired of route.
func (q queueOut) counts(route string) [3]int {
	for _, r := range q.Routes {
		if r.Route == route {
			return [3]int{r.Queued, r.Claimed, r.LeaseExpired}
		}
	}
	return [3]int{}
}

func (h *home) wait(args ...string) deliveryOut {
	h.t.Helper()
	out := h.run(append([]string{"wait", "--json"}, args...)...)
	var d deliveryOut
	decode(h.t, out.stdout, &d)
	if out.code != 0 || out.stderr != "" {
		h.t.Fatalf("wait: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	return d
}

// ackedHow returns how the delivery of source id was acked, "" if open.
func (h *home) ackedHow(sourceID string) string {
	h.t.Helper()
	var how string
	err := h.db().QueryRow("SELECT d.acked_how FROM deliveries d JOIN events e ON e.id = d.event_id WHERE e.source_id = ?", sourceID).Scan(&how)
	if err != nil {
		h.t.Fatalf("delivery of %s: %v", sourceID, err)
	}
	return how
}

// eventually polls ok for 10s.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10s for %s", what)
		}
	}
}

// TestQueue runs stage 1 step 2 (#186): serve --routes queues one delivery
// per routed event; wait claims the oldest with a lease, ack and release end
// or return it, and serve acks the deliveries whose files the consumer
// handled itself (done, moved, gone).
func TestQueue(t *testing.T) {
	h := newHome(t)
	main, lead := t.TempDir(), t.TempDir()
	writeInbox(t, main, map[string]string{
		"done/old.json": `{"kind":"other"}`,  // handled before: acked done at once
		"top.json":      `{"kind":"other"}`,  // super-agent
		"r.json":        `{"kind":"report"}`, // lead, requires an artifact link
	})
	writeInbox(t, lead, map[string]string{"l.json": `{"kind":"x"}`})
	routes := filepath.Join(t.TempDir(), "routes.json")
	body, _ := json.Marshal(map[string]any{
		"version": 1, "done_dir": "done",
		"rules": []map[string]any{
			{"route": "lead", "inbox": realDir(t, lead)},
			{"route": "lead", "kind": []string{"report"}, "requires": map[string]string{"artifact": "claude.ai/"}},
			{"route": "super-agent"},
		},
	})
	if err := os.WriteFile(routes, body, 0o600); err != nil {
		t.Fatal(err)
	}
	s := h.serve("--inbox", main, "--inbox", lead, "--routes", routes)
	eventually(t, "the deliveries", func() bool {
		q := h.queue("")
		return q.counts("lead") == [3]int{2, 0, 0} && q.counts("super-agent") == [3]int{1, 0, 0}
	})
	if how := h.ackedHow(id(t, main, "old.json")); how != "done" {
		t.Errorf("done/old.json acked %q, want done", how)
	}

	// Claim both lead deliveries, then nothing is left.
	got := map[string]deliveryOut{}
	for i := 0; i < 2; i++ {
		d := h.wait("--route", "lead", "--timeout", "5s")
		if d.Status != "delivered" || d.State != "claimed" || d.Claims != 1 || d.LeaseUntil == "" || d.Event == nil {
			t.Fatalf("wait = %+v", d)
		}
		got[d.SourceID] = d
	}
	r, l := got[id(t, main, "r.json")], got[id(t, lead, "l.json")]
	if r.Requires["artifact"] != "claude.ai/" || r.Event.Kind != "inbox.file" || r.Event.Payload["content"] != `{"kind":"report"}` {
		t.Errorf("r.json delivery = %+v", r)
	}
	if len(l.Requires) != 0 {
		t.Errorf("l.json requires %v, want none", l.Requires)
	}
	if d := h.wait("--route", "lead", "--timeout", "600ms"); d.Status != "timeout" {
		t.Errorf("wait with an empty queue = %+v, want timeout", d)
	}
	if q := h.queue("lead"); q.counts("lead") != [3]int{0, 2, 0} || len(q.Deliveries) != 2 {
		t.Errorf("queue --route lead = %+v", q)
	}

	// ack needs the evidence the rule requires.
	wantError(t, "ack without evidence", h.run("ack", r.Delivery, "--json"), 2, "missing_evidence")
	wantError(t, "ack with the wrong evidence", h.run("ack", r.Delivery, "--json", "--evidence", "artifact=https://example.com/x"), 2, "missing_evidence")
	out := h.run("ack", r.Delivery, "--json", "--evidence", "artifact=https://claude.ai/artifact/1")
	var a deliveryOut
	decode(t, out.stdout, &a)
	if out.code != 0 || a.Status != "acked" || a.AckedHow != "ack" {
		t.Errorf("ack: code=%d %+v", out.code, a)
	}
	wantError(t, "ack again", h.run("ack", r.Delivery, "--json", "--evidence", "artifact=https://claude.ai/artifact/1"), 1, "not_open")
	wantError(t, "ack unknown", h.run("ack", "d-nope", "--json"), 1, "not_found")

	// release puts it back; the next wait claims it again.
	out = h.run("release", l.Delivery, "--json", "--reason", "for another lead", "--cooldown", "0s")
	var rel deliveryOut
	decode(t, out.stdout, &rel)
	if out.code != 0 || rel.State != "queued" || !strings.HasSuffix(rel.Released, " for another lead") {
		t.Errorf("release: code=%d %+v", out.code, rel)
	}
	wantError(t, "release a queued one", h.run("release", l.Delivery, "--json"), 1, "not_claimed")
	if d := h.wait("--route", "lead", "--lease", "200ms"); d.Delivery != l.Delivery || d.Claims != 2 {
		t.Errorf("wait after release = %+v, want %s claimed twice", d, l.Delivery)
	}
	// A lease that runs out puts it back too.
	time.Sleep(300 * time.Millisecond)
	if q := h.queue(""); q.counts("lead") != [3]int{0, 0, 1} {
		t.Errorf("queue after the lease ran out = %+v, want lease_expired 1", q.Routes)
	}
	if d := h.wait("--route", "lead"); d.Delivery != l.Delivery || d.Claims != 3 {
		t.Errorf("wait after the lease ran out = %+v", d)
	}

	// The consumer handles files itself: filed in done/, moved to the lead,
	// removed. serve acks those deliveries.
	if err := os.Rename(filepath.Join(main, "top.json"), filepath.Join(main, "done", "top.json")); err != nil {
		t.Fatal(err)
	}
	writeInbox(t, main, map[string]string{"f.json": `{"kind":"other"}`})
	eventually(t, "f.json queued", func() bool {
		var n int
		err := h.db().QueryRow("SELECT COUNT(*) FROM deliveries d JOIN events e ON e.id = d.event_id WHERE e.source_id = ? AND d.state = 'queued'", id(t, main, "f.json")).Scan(&n)
		return err == nil && n == 1
	})
	if err := os.Rename(filepath.Join(main, "f.json"), filepath.Join(lead, "f.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(lead, "l.json")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "serve to settle", func() bool {
		q := h.queue("")
		return q.counts("super-agent") == [3]int{} && q.counts("lead") == [3]int{1, 0, 0}
	})
	for name, want := range map[string]string{id(t, main, "top.json"): "done", id(t, main, "f.json"): "moved", id(t, lead, "l.json"): "gone"} {
		if how := h.ackedHow(name); how != want {
			t.Errorf("%s acked %q, want %s", name, how, want)
		}
	}
	if d := h.wait("--route", "lead"); d.SourceID != id(t, lead, "f.json") {
		t.Errorf("wait = %+v, want the forwarded copy of f.json", d)
	}
	if out := s.stop(t); out.code != 0 || out.stderr != "" {
		t.Errorf("serve: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
}

// TestWaitStopped checks that a signal ends wait with status stopped, exit 0.
func TestWaitStopped(t *testing.T) {
	h := newHome(t)
	cmd, stdout, stderr := h.command("wait", "--json", "--route", "lead")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	out := finish(t, cmd.Wait(), stdout, stderr)
	if out.code != 0 || !strings.Contains(out.stdout, `"status":"stopped"`) {
		t.Errorf("wait: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
}

func TestQueueInvalid(t *testing.T) {
	h := newHome(t)
	for name, args := range map[string][]string{
		"wait without --route":  {"wait"},
		"wait bad route":        {"wait", "--route", "A B"},
		"wait zero lease":       {"wait", "--route", "a", "--lease", "0s"},
		"wait negative timeout": {"wait", "--route", "a", "--timeout", "-1s"},
		"wait argument":         {"wait", "--route", "a", "x"},
		"ack no delivery":       {"ack"},
		"ack bad evidence":      {"ack", "d-1", "--evidence", "novalue"},
		"ack evidence twice":    {"ack", "d-1", "--evidence", "a=1", "--evidence", "a=2"},
		"release no delivery":   {"release"},
		"queue argument":        {"queue", "x"},
	} {
		wantError(t, name, h.run(append(args, "--json")...), 2, "invalid_input")
	}
	wantError(t, "release unknown", h.run("release", "d-nope", "--json"), 1, "not_found")
	for name, body := range map[string]string{
		"done_dir path": `{"version":1,"done_dir":"a/b","rules":[{"route":"a"}]}`,
		"done_dir dot":  `{"version":1,"done_dir":".done","rules":[{"route":"a"}]}`,
		"requires key":  `{"version":1,"rules":[{"route":"a","requires":{"A":"x"}}]}`,
	} {
		path := filepath.Join(t.TempDir(), "routes.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		wantError(t, name, h.run("serve", "--json", "--routes", path), 2, "invalid_input")
	}
}
