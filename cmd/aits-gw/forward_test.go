package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

type forwardOut struct {
	Status   string      `json:"status"`
	Delivery deliveryOut `json:"delivery"`
	To       deliveryOut `json:"to"`
}

// fwd claims route's next delivery and forwards it to to.
func (h *home) fwd(route, to string) forwardOut {
	h.t.Helper()
	d := h.next(route)
	out := h.run("forward", d.Delivery, "--to", to, "--reason", "not mine", "--token", d.Token, "--json")
	var f forwardOut
	decode(h.t, out.stdout, &f)
	if out.code != 0 {
		h.t.Fatalf("forward %s → %s: code=%d %q %q", route, to, out.code, out.stdout, out.stderr)
	}
	return f
}

// TestForward runs #198's forwarding: the target's fyi copy becomes the
// owner delivery; a route never owns an event twice; past the hop limit a
// forward goes to the super-agent, which may forward once more.
func TestForward(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"pr.review":{}},"rules":[
		{"route":"lead-a","event":["pr.review"]},{"route":"lead-b","role":"fyi"}]}`)
	h.put("pr.review", "--source-id", "r1", "pr=x#1")
	s := h.serve("--routes", routes)
	eventually(t, "owner and fyi", func() bool { q := h.queue(""); return q.counts("lead-a")[0] == 1 && q.unread("lead-b") == 1 })
	s.stop(t)

	f := h.fwd("lead-a", "lead-b")
	if f.Delivery.State != "acked" || f.Delivery.AckedHow != "forwarded" || f.Delivery.FollowUp["forwarded"] != "lead-b" ||
		f.To.Route != "lead-b" || f.To.Role != "owner" || f.To.State != "queued" || !slices.Equal(f.To.Hops, []string{"lead-a", "lead-b"}) {
		t.Fatalf("forward to the fyi route = %+v", f)
	}
	if q := h.queue(""); q.unread("lead-b") != 0 || q.counts("lead-b")[0] != 1 {
		t.Errorf("lead-b after the upgrade: %+v", q.Routes)
	}
	d := h.next("lead-b")
	wantError(t, "back to a route that held it", h.run("forward", d.Delivery, "--to", "lead-a", "--reason", "x", "--json"), 1, "already_held")
	h.run("release", d.Delivery, "--cooldown", "0s", "--json")
	h.fwd("lead-b", "lead-c")
	// Three routes held it: lead-c's forward goes to the super-agent.
	if f := h.fwd("lead-c", "lead-d"); f.To.Route != "super-agent" {
		t.Fatalf("past the hop limit = %+v", f.To)
	}
	// The super-agent may forward once more, to a route that never held it.
	sa := h.next("super-agent")
	wantError(t, "super-agent back", h.run("forward", sa.Delivery, "--to", "lead-a", "--reason", "x", "--json"), 1, "already_held")
	h.run("release", sa.Delivery, "--cooldown", "0s", "--json")
	h.fwd("super-agent", "lead-e")
	// lead-e's forward goes back to the super-agent, whose closed copy
	// reopens; that one has used its extra forward.
	if f := h.fwd("lead-e", "lead-f"); f.To.Route != "super-agent" || f.To.State != "queued" {
		t.Fatalf("lead-e forward = %+v", f.To)
	}
	sa = h.next("super-agent")
	wantError(t, "hop limit", h.run("forward", sa.Delivery, "--to", "lead-g", "--reason", "x", "--json"), 1, "hop_limit")
	wantError(t, "not claimed", h.run("forward", f.Delivery.Delivery, "--to", "lead-g", "--reason", "x", "--json"), 1, "not_claimed")
	wantError(t, "no reason", h.run("forward", sa.Delivery, "--to", "lead-g", "--json"), 2, "invalid_input")
}

// TestAnomaly runs #198's failure handling: releases and lapsed leases
// count; past five the delivery goes to anomaly and a super-agent item is
// opened, which cannot close until the super-agent resolves the delivery.
func TestAnomaly(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"job.failed":{}},"rules":[{"route":"lead-a"}]}`)
	h.put("job.failed", "--source-id", "run-1", "job=x")
	s := h.serve("--routes", routes)
	eventually(t, "a delivery", func() bool { return h.queue("").counts("lead-a")[0] == 1 })
	s.stop(t)

	// A release holds it back for its cooldown.
	d := h.next("lead-a")
	h.run("release", d.Delivery, "--json")
	if w := h.wait("--route", "lead-a", "--timeout", "400ms"); w.Status != "timeout" {
		t.Fatalf("handed out during the cooldown: %+v", w)
	}
	if _, err := h.db().Exec(`UPDATE deliveries SET cooldown_until = '' WHERE id = ?`, d.Delivery); err != nil {
		t.Fatal(err)
	}
	// A lapsed lease counts too.
	h.wait("--route", "lead-a", "--lease", "100ms", "--timeout", "2s")
	time.Sleep(200 * time.Millisecond)
	if d = h.next("lead-a"); d.Failures != 2 {
		t.Fatalf("failures after a release and a lapse = %d", d.Failures)
	}
	for i := 0; i < 3; i++ {
		h.run("release", d.Delivery, "--cooldown", "0s", "--json")
		d = h.next("lead-a")
	}
	out := h.run("release", d.Delivery, "--cooldown", "0s", "--json")
	var rel deliveryOut
	decode(t, out.stdout, &rel)
	if rel.State != "anomaly" || rel.Failures != 6 || !strings.HasPrefix(rel.Anomaly, "item-") {
		t.Fatalf("sixth failure = %+v", rel)
	}
	if q := h.queue(""); q.counts("lead-a") != [3]int{} || q.Routes[0].Anomaly != 1 {
		t.Errorf("queue with an anomaly = %+v", q.Routes)
	}
	if w := h.wait("--route", "lead-a", "--timeout", "300ms"); w.Status != "timeout" {
		t.Errorf("anomaly handed out: %+v", w)
	}
	a := h.next("super-agent")
	if a.Event.Kind != "item.assigned" || a.Event.Payload["item"] != rel.Anomaly {
		t.Fatalf("super-agent got %+v", a)
	}
	it := h.item("show", rel.Anomaly).Item
	wantError(t, "close before resolving", h.run("item", "done", it.ID, "--by", "super-agent", "--result", "x", "--version", v(it.Version), "--json"), 1, "not_allowed")
	wantError(t, "resolve by a lead", h.run("resolve", d.Delivery, "--by", "lead-a", "--requeue", "--json"), 1, "not_allowed")
	wantError(t, "resolve two ways", h.run("resolve", d.Delivery, "--by", "super-agent", "--requeue", "--no-follow-up", "x", "--json"), 2, "invalid_input")
	out = h.run("resolve", d.Delivery, "--by", "super-agent", "--requeue", "--json")
	decode(t, out.stdout, &rel)
	if out.code != 0 || rel.State != "queued" || rel.Failures != 0 {
		t.Fatalf("resolve --requeue = %+v (%q)", rel, out.stderr)
	}
	wantError(t, "resolve again", h.run("resolve", d.Delivery, "--by", "super-agent", "--requeue", "--json"), 1, "not_anomaly")
	if done := h.item("done", it.ID, "--by", "super-agent", "--result", "requeued", "--version", v(it.Version)); done.Item.Status != "done" {
		t.Errorf("done after resolving = %+v", done)
	}
}

// TestTransferMoves runs #198's part of item transfer: the item's queued
// related deliveries go to the new owner at once; a held one goes once its
// holder is done: as the owner delivery when nothing follows up, else as an
// fyi copy.
func TestTransferMoves(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"job.failed":{}},"rules":[{"route":"lead-a"}]}`)
	e1 := h.put("job.failed", "--source-id", "run-1", "job=x").ID
	e2 := h.put("job.failed", "--source-id", "run-2", "job=x").ID
	e3 := h.put("job.failed", "--source-id", "run-3", "job=x").ID
	s := h.serve("--routes", routes)
	eventually(t, "three deliveries", func() bool { return h.queue("").counts("lead-a")[0] == 3 })
	s.stop(t)

	held := h.next("lead-a") // run-1, claimed
	held2 := h.next("lead-a")
	it := h.item("open", "--owner", "lead-a", "--key", "task:fix:job-x", "--title", "Fix job X", "--by", "lead-a",
		"--due", "24h", "--event", e1, "--event", e2, "--event", e3).Item
	h.item("transfer", it.ID, "--by", "lead-a", "--to", "lead-c", "--reason", "lead-c owns job X", "--version", "1")

	got := map[string]string{}
	for i := 0; i < 2; i++ {
		d := h.next("lead-c")
		got[d.Event.Kind+" "+d.SourceID] = d.Role
	}
	if got["job.failed run-3"] != "owner" || got["item.assigned "+it.ID+"@2>lead-c"] != "owner" {
		t.Fatalf("lead-c got %v", got)
	}
	// run-1's holder acks with nothing to follow up: lead-c gets it to own.
	if out := h.run("ack", held.Delivery, "--token", held.Token, "--no-follow-up", "not mine", "--json"); out.code != 0 {
		t.Fatal(out.stderr)
	}
	if d := h.next("lead-c"); d.SourceID != "run-1" || d.Role != "owner" {
		t.Errorf("after the holder's ack, lead-c got %+v", d)
	}
	// run-2's holder acks with an item: lead-c only gets an fyi copy.
	if out := h.run("ack", held2.Delivery, "--token", held2.Token, "--follow-up", it.ID, "--json"); out.code != 0 {
		t.Fatal(out.stderr)
	}
	if d := h.next("lead-c"); d.SourceID != "run-2" || d.Role != "fyi" || d.FollowUp["item"] != it.ID {
		t.Errorf("after the holder's ack with an item, lead-c got %+v", d)
	}
}
