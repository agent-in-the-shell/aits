package main

import (
	"strconv"
	"testing"
)

type itemOut struct {
	ID         string   `json:"id"`
	Key        string   `json:"key"`
	Title      string   `json:"title"`
	Owner      string   `json:"owner"`
	Opener     string   `json:"opener"`
	Followers  []string `json:"followers"`
	Status     string   `json:"status"`
	Version    int      `json:"version"`
	DueAt      string   `json:"due_at"`
	RemindAt   string   `json:"remind_at"`
	Extensions int      `json:"extensions"`
	Related    []string `json:"related"`
	Result     string   `json:"result"`
	MergedInto string   `json:"merged_into"`
	ToRelay    bool     `json:"to_relay"`
	CreatedAt  string   `json:"created_at"`
	UpdatedAt  string   `json:"updated_at"`
	ClosedAt   string   `json:"closed_at"`
	ClosedBy   string   `json:"closed_by"`
	History    []struct {
		At     string         `json:"at"`
		By     string         `json:"by"`
		Change map[string]any `json:"change"`
	} `json:"history"`
}

type itemResult struct {
	Status string    `json:"status"`
	Item   itemOut   `json:"item"`
	Items  []itemOut `json:"items"`
}

// item runs "aits-gw item ARGS --json" and wants exit 0.
func (h *home) item(args ...string) itemResult {
	h.t.Helper()
	out := h.run(append(append([]string{"item"}, args...), "--json")...)
	var r itemResult
	decode(h.t, out.stdout, &r)
	if out.code != 0 || out.stderr != "" {
		h.t.Fatalf("item %q: code=%d stdout=%q stderr=%q", args, out.code, out.stdout, out.stderr)
	}
	return r
}

// next claims the next delivery of route, which must be there.
func (h *home) next(route string) deliveryOut {
	h.t.Helper()
	d := h.wait("--route", route, "--timeout", "2s")
	if d.Status != "delivered" {
		h.t.Fatalf("no delivery for %s: %+v", route, d)
	}
	return d
}

func v(n int) string { return strconv.Itoa(n) }

// TestItems runs #199: open and retrieve by key, assigned and retrieved
// events, close with a version, results to everyone waiting but the
// closer, the user's result relayed by the super-agent, extend's limit,
// transfer and merge.
func TestItems(t *testing.T) {
	h := newHome(t)

	// The super-agent asks lead-a: lead-a is told.
	o := h.item("open", "--owner", "lead-a", "--key", "task:ship:feature-x", "--title", "Ship feature X",
		"--by", "super-agent", "--due", "48h", "--remind", "24h")
	it := o.Item
	if o.Status != "opened" || it.Owner != "lead-a" || it.Opener != "super-agent" || it.Version != 1 || it.Status != "open" ||
		it.DueAt == "" || it.RemindAt == "" || len(it.Followers) != 0 {
		t.Fatalf("open = %+v", o)
	}
	if d := h.next("lead-a"); d.Event == nil || d.Event.Kind != "item.assigned" || d.Event.Payload["item"] != it.ID {
		t.Fatalf("lead-a got %+v", d)
	}

	// ops meets the same work: retrieved, ops follows, lead-a gets an fyi.
	r := h.item("open", "--owner", "lead-a", "--key", "task:ship:feature-x", "--title", "again", "--by", "ops", "--due", "1h")
	if r.Status != "retrieved" || r.Item.ID != it.ID || r.Item.Version != 2 || len(r.Item.Followers) != 1 || r.Item.Followers[0] != "ops" ||
		r.Item.Title != "Ship feature X" {
		t.Fatalf("retrieve = %+v", r)
	}
	if d := h.next("lead-a"); d.Role != "fyi" || d.Event.Kind != "item.retrieved" {
		t.Fatalf("lead-a fyi = %+v", d)
	}
	// lead-a retrieving its own item tells nobody.
	h.item("open", "--owner", "lead-a", "--key", "task:ship:feature-x", "--title", "x", "--by", "lead-a", "--due", "1h")
	if d := h.wait("--route", "lead-a", "--timeout", "300ms"); d.Status != "timeout" {
		t.Errorf("lead-a told of its own retrieve: %+v", d)
	}

	wantError(t, "done stale", h.run("item", "done", it.ID, "--by", "lead-a", "--result", "x", "--version", "1", "--json"), 1, "stale_version")
	wantError(t, "done by other", h.run("item", "done", it.ID, "--by", "ops", "--result", "x", "--version", "3", "--json"), 1, "not_allowed")
	wantError(t, "done no version", h.run("item", "done", it.ID, "--by", "lead-a", "--result", "x", "--json"), 2, "invalid_input")
	done := h.item("done", it.ID, "--by", "lead-a", "--result", "merged in PR 200", "--version", "3")
	if done.Status != "done" || done.Item.Status != "done" || done.Item.ClosedBy != "lead-a" || done.Item.Version != 4 {
		t.Fatalf("done = %+v", done)
	}
	for _, route := range []string{"super-agent", "ops"} {
		if d := h.next(route); d.Event.Kind != "item.result" || d.Event.Payload["status"] != "done" || d.Role != "owner" {
			t.Errorf("%s result = %+v", route, d)
		}
	}
	if d := h.wait("--route", "lead-a", "--timeout", "300ms"); d.Status != "timeout" {
		t.Errorf("the closer got its own result: %+v", d)
	}
	wantError(t, "done twice", h.run("item", "done", it.ID, "--by", "lead-a", "--result", "x", "--version", "4", "--json"), 1, "not_open")

	// The user asked lead-b directly: the result goes to the super-agent,
	// flagged to relay until the super-agent relays it.
	u := h.item("open", "--owner", "lead-b", "--key", "task:write:report", "--title", "Write the report", "--by", "user", "--due", "24h").Item
	h.next("lead-b") // item.assigned: the user is not lead-b
	h.item("done", u.ID, "--by", "lead-b", "--result", "sent", "--version", "1")
	if d := h.next("super-agent"); d.Event.Kind != "item.result" || d.Event.Payload["item"] != u.ID {
		t.Errorf("super-agent got %+v", d)
	}
	if l := h.item("list", "--status", "all", "--to-relay"); len(l.Items) != 1 || l.Items[0].ID != u.ID || !l.Items[0].ToRelay {
		t.Errorf("to-relay list = %+v", l.Items)
	}
	wantError(t, "relay by lead", h.run("item", "relayed", u.ID, "--by", "lead-b", "--json"), 1, "not_allowed")
	if rel := h.item("relayed", u.ID, "--by", "super-agent"); rel.Item.ToRelay {
		t.Errorf("relayed = %+v", rel)
	}
	if l := h.item("list", "--status", "all", "--to-relay"); len(l.Items) != 0 {
		t.Errorf("to-relay after relayed = %+v", l.Items)
	}

	// extend: at most three times.
	e := h.item("open", "--owner", "lead-b", "--key", "task:fix:job-x", "--title", "Fix job X", "--by", "lead-b", "--due", "1h").Item
	for i := 1; i <= 3; i++ {
		e = h.item("extend", e.ID, "--by", "lead-b", "--due", "2h", "--reason", "waiting on CI", "--version", v(e.Version)).Item
	}
	if e.Extensions != 3 {
		t.Errorf("extensions = %d", e.Extensions)
	}
	wantError(t, "fourth extend", h.run("item", "extend", e.ID, "--by", "lead-b", "--due", "3h", "--reason", "x", "--version", v(e.Version), "--json"), 1, "extension_limit")

	// transfer to lead-c; then lead-c has the same key as lead-b's next one,
	// so transferring that one merges it.
	tr := h.item("transfer", e.ID, "--by", "lead-b", "--to", "lead-c", "--reason", "lead-c owns job X", "--version", v(e.Version))
	if tr.Status != "transferred" || tr.Item.Owner != "lead-c" {
		t.Fatalf("transfer = %+v", tr)
	}
	if d := h.next("lead-c"); d.Event.Kind != "item.assigned" || d.Event.Payload["item"] != e.ID {
		t.Errorf("lead-c got %+v", d)
	}
	e2 := h.item("open", "--owner", "lead-b", "--key", "task:fix:job-x", "--title", "Fix job X", "--by", "ops", "--due", "1h").Item
	h.next("lead-b")
	m := h.item("transfer", e2.ID, "--by", "lead-b", "--to", "lead-c", "--reason", "same job", "--version", v(e2.Version))
	if m.Status != "merged" || m.Item.ID != e.ID || len(m.Item.Followers) != 1 || m.Item.Followers[0] != "ops" {
		t.Fatalf("transfer onto the same key = %+v", m)
	}
	if old := h.item("show", e2.ID, "--history"); old.Item.Status != "merged" || old.Item.MergedInto != e.ID || len(old.Item.History) < 2 {
		t.Errorf("merged item = %+v", old.Item)
	}

	// withdraw: only the opener, or the super-agent for the user.
	w := h.item("open", "--owner", "lead-b", "--key", "task:try:y", "--title", "Try Y", "--by", "user", "--due", "1h").Item
	wantError(t, "withdraw by owner", h.run("item", "withdraw", w.ID, "--by", "lead-b", "--reason", "x", "--version", "1", "--json"), 1, "not_allowed")
	if wd := h.item("withdraw", w.ID, "--by", "super-agent", "--reason", "the user changed their mind", "--version", "1"); wd.Item.Status != "withdrawn" {
		t.Errorf("withdraw = %+v", wd)
	}

	for name, args := range map[string][]string{
		"no due":   {"item", "open", "--owner", "a", "--key", "k", "--title", "t", "--by", "b", "--json"},
		"past due": {"item", "open", "--owner", "a", "--key", "k", "--title", "t", "--by", "b", "--due", "-1h", "--json"},
		"bad due":  {"item", "open", "--owner", "a", "--key", "k", "--title", "t", "--by", "b", "--due", "soon", "--json"},
		"remind":   {"item", "open", "--owner", "a", "--key", "k", "--title", "t", "--by", "b", "--due", "1h", "--remind", "2h", "--json"},
		"token":    {"item", "open", "--owner", "a", "--key", "k", "--title", "t", "--by", "b", "--due", "1h", "--token", "x", "--json"},
		"status":   {"item", "list", "--status", "later", "--json"},
	} {
		wantError(t, name, h.run(args...), 2, "invalid_input")
	}
	wantError(t, "show missing", h.run("item", "show", "item-none", "--json"), 1, "item_not_found")
}

// TestItemAck runs #199's atomic open: item open --ack opens the item and
// acks the delivery with it as the follow-up, or does neither.
func TestItemAck(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"job.failed":{}},"rules":[{"route":"lead-a"}]}`)
	h.put("job.failed", "--source-id", "run-1", "job=x")
	h.put("job.failed", "--source-id", "run-2", "job=x")
	s := h.serve("--routes", routes)
	eventually(t, "two deliveries", func() bool { return h.queue("").counts("lead-a") == [3]int{2, 0, 0} })
	s.stop(t)

	d := h.next("lead-a")
	wantError(t, "ack with a wrong token", h.run("item", "open", "--owner", "lead-a", "--key", "task:fix:job-x", "--title", "Fix job X",
		"--by", "lead-a", "--due", "24h", "--ack", d.Delivery, "--token", "0000000000000000", "--json"), 1, "stale_token")
	if l := h.item("list"); len(l.Items) != 0 {
		t.Fatalf("a failed ack left an item: %+v", l.Items)
	}
	it := h.item("open", "--owner", "lead-a", "--key", "task:fix:job-x", "--title", "Fix job X",
		"--by", "lead-a", "--due", "24h", "--ack", d.Delivery, "--token", d.Token).Item
	if len(it.Related) != 1 || it.Related[0] != d.Event.ID {
		t.Errorf("related = %v, want %s", it.Related, d.Event.ID)
	}
	q := h.queue("lead-a")
	if q.counts("lead-a") != [3]int{1, 0, 0} {
		t.Errorf("queue after open --ack = %+v", q.Routes)
	}

	// The second failure finds the same item; the stale done is refused.
	d2 := h.next("lead-a")
	r := h.item("open", "--owner", "lead-a", "--key", "task:fix:job-x", "--title", "Fix job X",
		"--by", "lead-a", "--due", "24h", "--ack", d2.Delivery, "--token", d2.Token)
	if r.Status != "retrieved" || r.Item.ID != it.ID || len(r.Item.Related) != 2 || r.Item.Version != 2 {
		t.Fatalf("second failure = %+v", r)
	}
	wantError(t, "done with the old version", h.run("item", "done", it.ID, "--by", "lead-a", "--result", "fixed", "--version", "1", "--json"), 1, "stale_version")
	var follow string
	if err := h.db().QueryRow(`SELECT follow_up FROM deliveries WHERE id = ?`, d2.Delivery).Scan(&follow); err != nil || follow != `{"item":"`+it.ID+`"}` {
		t.Errorf("follow_up = %q, %v", follow, err)
	}
	wantError(t, "ack missing", h.run("item", "open", "--owner", "lead-a", "--key", "k", "--title", "t", "--by", "lead-a",
		"--due", "1h", "--ack", "d-none", "--json"), 1, "not_found")
}
