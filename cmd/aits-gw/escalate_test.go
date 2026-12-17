package main

import (
	"encoding/json"
	"testing"
)

type escalationOut struct {
	ID        string   `json:"id"`
	Object    string   `json:"object"`
	Reason    string   `json:"reason"`
	Tiers     []string `json:"tiers"`
	Tier      int      `json:"tier"`
	Version   int      `json:"version"`
	StartedAt string   `json:"started_at"`
	NextAt    string   `json:"next_at"`
	Repeats   int      `json:"repeats"`
}

type digestOut struct {
	Status      string            `json:"status"`
	Untold      []json.RawMessage `json:"untold"`
	ToRelay     []json.RawMessage `json:"to_relay"`
	Overdue     []json.RawMessage `json:"overdue"`
	OpenItems   map[string]int    `json:"open_items"`
	Anomalies   []json.RawMessage `json:"anomalies"`
	Escalations []escalationOut   `json:"escalations"`
	AtUser      []escalationOut   `json:"at_user"`
}

func (h *home) digest() digestOut {
	h.t.Helper()
	out := h.run("digest", "--json")
	var d digestOut
	decode(h.t, out.stdout, &d)
	if out.code != 0 {
		h.t.Fatalf("digest: %q", out.stderr)
	}
	return d
}

// escalated returns the active escalation of object for reason.
func (d digestOut) escalated(object, reason string) *escalationOut {
	for i, e := range d.Escalations {
		if e.Object == object && e.Reason == reason {
			return &d.Escalations[i]
		}
	}
	return nil
}

// TestEscalation runs #202 with short timers: an item's reminder; an
// overdue item escalating from its owner to the super-agent to the health
// tier, repeating there a bounded number of times, resolved by a change of
// the item; an untold decision starting at the super-agent; a delivery
// queued too long, resolved when claimed.
func TestEscalation(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"job.failed":{}},"rules":[
		{"route":"lead-c","field":["kind"],"glob":["other"]},{"route":"lead-b"}]}`)
	it := h.item("open", "--owner", "lead-a", "--key", "task:fix:x", "--title", "Fix X", "--by", "lead-a", "--due", "2s", "--remind", "1s").Item
	dec := h.decision("open", "--owner", "lead-a", "--raised-by", "lead-a", "--question", "Ship?", "--why", "ready").Decision
	h.put("job.failed", "--source-id", "run-0", "job=x")
	h.put("job.failed", "--source-id", "run-1", "job=x")
	h.put("job.failed", "--source-id", "run-9", "kind=other")
	s := h.serve("--routes", routes, "--timer", "escalate=1s", "--timer", "queue=1s", "--timer", "untold=1s", "--timer", "repeat=1s")
	eventually(t, "lead-b's deliveries", func() bool { return h.queue("").counts("lead-b")[0] == 2 })
	if d := h.next("lead-b"); d.SourceID != "run-0" {
		t.Fatalf("lead-b's first claim = %+v", d)
	}

	if r := h.wait("--route", "lead-a", "--where", "item="+it.ID, "--timeout", "5s"); r.Event == nil || r.Event.Kind != "item.reminder" {
		t.Fatalf("reminder = %+v", r)
	}
	// Overdue: lead-a, then the super-agent, then the health tier.
	if r := h.wait("--route", "lead-a", "--where", "object="+it.ID, "--timeout", "5s"); r.Event == nil ||
		r.Event.Kind != "escalation.raised" || r.Event.Payload["reason"] != "overdue" {
		t.Fatalf("overdue to lead-a = %+v", r)
	}
	if r := h.wait("--route", "super-agent", "--where", "object="+it.ID, "--timeout", "5s"); r.Event == nil || r.Event.Payload["tier"] != "1" {
		t.Fatalf("overdue to the super-agent = %+v", r)
	}
	eventually(t, "the health tier", func() bool {
		d := h.digest()
		return len(d.AtUser) > 0 && d.escalated(it.ID, "overdue") != nil && d.escalated(it.ID, "overdue").Tier == 2
	})
	eventually(t, "the repeats to run out", func() bool {
		e := h.digest().escalated(it.ID, "overdue")
		return e != nil && e.Repeats == 3 && e.NextAt == "9999"
	})
	if d := h.digest(); len(d.Overdue) != 1 || d.OpenItems["lead-a"] != 1 {
		t.Errorf("digest = %+v", d)
	}
	// The owner moves the due time: the item changed, the escalation ends.
	cur := h.item("show", it.ID).Item
	h.item("extend", it.ID, "--by", "lead-a", "--due", "1h", "--reason", "waiting on CI", "--version", v(cur.Version))
	eventually(t, "the escalation to resolve", func() bool { return h.digest().escalated(it.ID, "overdue") == nil })

	// An untold decision starts at the super-agent.
	if r := h.wait("--route", "super-agent", "--where", "object="+dec.ID, "--timeout", "5s"); r.Event == nil || r.Event.Payload["reason"] != "untold" {
		t.Fatalf("untold = %+v", r)
	}
	if e := h.digest().escalated(dec.ID, "untold"); e == nil || e.Tiers[0] != "super-agent" || len(e.Tiers) != 2 {
		t.Errorf("untold escalation = %+v", e)
	}
	// lead-b has a consumer once it claimed run-0; run-1, then left
	// waiting, escalates; claiming it resolves it.
	if r := h.wait("--route", "lead-b", "--where", "reason=queued", "--timeout", "5s"); r.Event == nil || r.Event.Payload["tier"] != "0" {
		t.Fatalf("queued escalation = %+v", r)
	}
	d := h.next("lead-b")
	if d.SourceID != "run-1" {
		t.Fatalf("lead-b claimed %+v", d)
	}
	eventually(t, "the queued escalation to resolve", func() bool { return h.digest().escalated(d.Delivery, "queued") == nil })
	// lead-c never claimed anything: its waiting delivery does not escalate.
	for _, e := range h.digest().Escalations {
		if e.Reason == "queued" && e.Tiers[0] == "lead-c" {
			t.Errorf("a route with no consumer escalated: %+v", e)
		}
	}
	s.stop(t)

	wantError(t, "bad timer", h.run("serve", "--timer", "soon=1s", "--json"), 2, "invalid_input")
	wantError(t, "zero timer", h.run("serve", "--timer", "queue=0s", "--json"), 2, "invalid_input")
}
