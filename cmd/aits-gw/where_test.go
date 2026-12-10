package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWhere runs #194: wait and queue take only the deliveries whose event
// payload matches --where, and serve acks as expired the deliveries of a
// kind with expire_after that nobody claimed in time.
func TestWhere(t *testing.T) {
	h := newHome(t)
	path := filepath.Join(t.TempDir(), "routes.json")
	body := `{"version":2,"kinds":{"pane.done":{"expire_after":"1500ms"},"pr.merged":{}},"rules":[{"route":"sessions"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	h.put("pane.done", "--source-id", "p1", "pane=w1")
	h.put("pane.done", "--source-id", "p2", "pane=w2", "cwd=/x")
	h.put("pr.merged", "--source-id", "r1", "repo=x")
	s := h.serve("--routes", path)
	eventually(t, "three deliveries", func() bool { return h.queue("").counts("sessions") == [3]int{3, 0, 0} })

	if q := h.queue("sessions"); len(q.Deliveries) != 3 {
		t.Errorf("queue --route sessions lists %d", len(q.Deliveries))
	}
	out := h.run("queue", "--json", "--route", "sessions", "--where", "pane=w1")
	var q queueOut
	decode(t, out.stdout, &q)
	if q.counts("sessions") != [3]int{1, 0, 0} || len(q.Deliveries) != 1 || q.Deliveries[0].SourceID != "p1" {
		t.Errorf("queue --where pane=w1 = %+v", q)
	}
	if d := h.wait("--route", "sessions", "--where", "pane=w2", "--where", "cwd=/x"); d.SourceID != "p2" {
		t.Errorf("wait --where pane=w2 = %+v", d)
	}
	if d := h.wait("--route", "sessions", "--where", "pane=w9", "--timeout", "600ms"); d.Status != "timeout" {
		t.Errorf("wait --where pane=w9 = %+v, want timeout", d)
	}

	// p1 waited past expire_after unclaimed: acked expired. p2 is claimed
	// and r1's kind has no expire_after: both stay.
	eventually(t, "p1 to expire", func() bool { return h.ackedHow("p1") == "expired" })
	if q := h.queue(""); q.counts("sessions") != [3]int{1, 1, 0} {
		t.Errorf("queue after expiry = %+v, want r1 queued and p2 claimed", q.Routes)
	}
	if how := h.ackedHow("r1"); how != "" {
		t.Errorf("r1 acked %q", how)
	}
	s.stop(t)

	if out := h.run("event", "list", "--json", "--no-payload"); strings.Contains(out.stdout, `"payload"`) {
		t.Errorf("event list --no-payload still has payload: %q", out.stdout)
	}
	wantError(t, "wait bad where", h.run("wait", "--json", "--route", "sessions", "--where", "nokey"), 2, "invalid_input")
	wantError(t, "queue bad where", h.run("queue", "--json", "--where", "x"), 2, "invalid_input")
	for name, body := range map[string]string{
		"expire zero":  `{"version":2,"kinds":{"pane.done":{"expire_after":"0s"}},"rules":[{"route":"a"}]}`,
		"expire words": `{"version":2,"kinds":{"pane.done":{"expire_after":"a day"}},"rules":[{"route":"a"}]}`,
	} {
		p := filepath.Join(t.TempDir(), "routes.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		wantError(t, name, newHome(t).run("serve", "--json", "--routes", p), 2, "invalid_input")
	}
}
