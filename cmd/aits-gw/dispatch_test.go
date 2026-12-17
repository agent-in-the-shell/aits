package main

import (
	"testing"
	"time"
)

type dispatchOut struct {
	ID        string `json:"id"`
	Object    string `json:"object"`
	Owner     string `json:"owner"`
	Worker    string `json:"worker"`
	Step      string `json:"step"`
	Status    string `json:"status"`
	Outcome   string `json:"outcome"`
	Version   int    `json:"version"`
	CreatedBy string `json:"created_by"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	SentAt    string `json:"sent_at"`
	EndedAt   string `json:"ended_at"`
}

type dispatchResult struct {
	Status     string        `json:"status"`
	Verdict    string        `json:"verdict"`
	Dispatch   dispatchOut   `json:"dispatch"`
	Dispatches []dispatchOut `json:"dispatches"`
}

func (h *home) dispatch(args ...string) dispatchResult {
	h.t.Helper()
	out := h.run(append(append([]string{"dispatch"}, args...), "--json")...)
	var r dispatchResult
	decode(h.t, out.stdout, &r)
	if out.code != 0 {
		h.t.Fatalf("dispatch %q: code=%d %q %q", args, out.code, out.stdout, out.stderr)
	}
	return r
}

// TestDispatch runs #201: a dispatch id routes the worker's events to the
// owner of the step's item, before the routes file; events of a step move
// its record on and never expire; a new step supersedes the active one; a
// hint read off a source item counts only while its item is open; verify
// tells a restarted owner what to do with a preparing step.
func TestDispatch(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"pane.done":{"expire_after":"200ms"},"pr.review":{}},"rules":[
		{"route":"sessions","event":["pane.done"]},{"route":"projects-lead","event":["pr.review"]}]}`)
	s := h.serve("--routes", routes)
	it := h.item("open", "--owner", "lead-a", "--key", "task:ship:x", "--title", "Ship X", "--by", "lead-a", "--due", "24h").Item

	wantError(t, "record by another", h.run("dispatch", "record", "--item", it.ID, "--worker", "w1", "--by", "lead-b", "--json"), 1, "not_allowed")
	d1 := h.dispatch("record", "--item", it.ID, "--worker", "w1", "--step", "write the code", "--by", "lead-a").Dispatch
	if d1.Status != "preparing" || d1.Owner != "lead-a" || d1.Worker != "w1" {
		t.Fatalf("record = %+v", d1)
	}
	// The worker's event goes to lead-a, not the routes file's sessions,
	// which gets an fyi copy; the dispatch is sent; it does not expire.
	h.put("pane.done", "--source-id", "p1", "pane=w1", "dispatch="+d1.ID)
	eventually(t, "the worker's event", func() bool { return h.queue("").counts("lead-a")[0] == 1 })
	time.Sleep(600 * time.Millisecond)
	if q := h.queue(""); q.counts("lead-a")[0] != 1 || q.unread("sessions") != 1 {
		t.Errorf("after expire_after: %+v", q.Routes)
	}
	if d := h.dispatch("show", d1.ID).Dispatch; d.Status != "sent" {
		t.Errorf("after the worker's event: %+v", d)
	}

	// A new step supersedes the active one; its done event finishes it.
	d2 := h.dispatch("record", "--item", it.ID, "--worker", "w1", "--step", "open the PR", "--by", "lead-a").Dispatch
	if d := h.dispatch("show", d1.ID).Dispatch; d.Status != "finished" || d.Outcome != "superseded" {
		t.Errorf("superseded = %+v", d)
	}
	h.put("pane.done", "--source-id", "p2", "pane=w1", "dispatch="+d2.ID, "dispatch_state=done")
	eventually(t, "the step to finish", func() bool { return h.dispatch("show", d2.ID).Dispatch.Status == "finished" })

	// A PR the worker opened carries the id as a hint: lead-a owns its review.
	h.put("pr.review", "--source-id", "r1", "pr=x#200", "dispatch_hint="+d2.ID)
	eventually(t, "the review", func() bool { return h.queue("").counts("lead-a")[0] == 3 })
	if q := h.queue(""); q.unread("projects-lead") != 1 {
		t.Errorf("projects-lead = %+v", q.Routes)
	}

	// verify after a restart.
	d3 := h.dispatch("record", "--item", it.ID, "--worker", "w2", "--by", "lead-a").Dispatch
	past, future := time.Now().Add(-time.Hour).Format(time.RFC3339), time.Now().Add(time.Hour).Format(time.RFC3339)
	if v := h.dispatch("verify", d3.ID, "--by", "lead-a", "--seen-until", past, "--worker-gone"); v.Verdict != "wait" || v.Dispatch.Status != "preparing" {
		t.Errorf("verify before the producer caught up = %+v", v)
	}
	if v := h.dispatch("verify", d3.ID, "--by", "lead-a", "--seen-until", future, "--worker-alive"); v.Verdict != "resend" {
		t.Errorf("verify with the worker alive = %+v", v)
	}
	if v := h.dispatch("verify", d3.ID, "--by", "lead-a", "--seen-until", future, "--worker-gone"); v.Verdict != "interrupted" ||
		v.Dispatch.Status != "interrupted" || v.Dispatch.Outcome != "may_have_run" {
		t.Errorf("verify with the worker gone = %+v", v)
	}
	if v := h.dispatch("verify", d3.ID, "--by", "lead-a", "--seen-until", future, "--worker-gone"); v.Verdict != "known" {
		t.Errorf("verify again = %+v", v)
	}
	wantError(t, "verify both", h.run("dispatch", "verify", d3.ID, "--by", "lead-a", "--seen-until", future, "--worker-gone", "--worker-alive", "--json"), 2, "invalid_input")

	// The item closes: its active step ends; a later event of the worker's
	// goes by the routes file, lead-a an fyi copy; a hint is ignored.
	d4 := h.dispatch("record", "--item", it.ID, "--worker", "w2", "--by", "lead-a").Dispatch
	cur := h.item("show", it.ID).Item
	h.item("done", it.ID, "--by", "lead-a", "--result", "shipped", "--version", v(cur.Version))
	if d := h.dispatch("show", d4.ID).Dispatch; d.Status != "finished" || d.Outcome != "item_closed" {
		t.Errorf("after the item closed = %+v", d)
	}
	before := h.queue("")
	h.put("pane.done", "--source-id", "p3", "pane=w2", "dispatch="+d4.ID)
	h.put("pr.review", "--source-id", "r2", "pr=x#201", "dispatch_hint="+d4.ID)
	eventually(t, "the late events", func() bool {
		q := h.queue("")
		return q.counts("sessions")[0] == before.counts("sessions")[0]+1 && q.counts("projects-lead")[0] == before.counts("projects-lead")[0]+1
	})
	if q := h.queue(""); q.unread("lead-a") != before.unread("lead-a")+1 || q.counts("lead-a")[0] != before.counts("lead-a")[0] {
		t.Errorf("lead-a after the item closed: %+v, before %+v", q.Routes, before.Routes)
	}
	s.stop(t)

	if l := h.dispatch("list", "--item", it.ID); len(l.Dispatches) != 4 {
		t.Errorf("list = %d", len(l.Dispatches))
	}
	if l := h.dispatch("list", "--active"); len(l.Dispatches) != 0 {
		t.Errorf("active = %+v", l.Dispatches)
	}
	wantError(t, "record on a closed item", h.run("dispatch", "record", "--item", it.ID, "--worker", "w", "--by", "lead-a", "--json"), 1, "not_open")
}
