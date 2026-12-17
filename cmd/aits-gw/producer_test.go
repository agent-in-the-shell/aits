package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestProducerContract runs #205: observations of a state-type source are
// delivered only when the state changes; a re-sent observation id is a
// duplicate; an older observation is stale; producer.gap reaches its route;
// rejected spool files open a super-agent item.
func TestProducerContract(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"pane.state":{}},"rules":[{"route":"lead-a"}]}`)
	obs := func(source, id, at, status string) {
		h.put("pane.state", "--source-id", source, "state_of=w1", "observation="+id, "observed_at="+at, "status="+status)
	}
	obs("o1", "o1", "2026-12-17T01:00:00Z", "idle")
	obs("o2", "o2", "2026-12-17T01:01:00Z", "idle")       // same state: no delivery
	obs("o3", "o3", "2026-12-17T01:02:00Z", "busy")       // a change
	obs("o4", "o4", "2026-12-17T00:59:00Z", "done")       // older than the newest: stale
	obs("o3-again", "o3", "2026-12-17T01:02:00Z", "busy") // the same observation re-sent
	h.put("producer.gap", "--source-id", "g1", "producer=github", "route=lead-b", "missed=org/repo#200 reviews before 12-01")
	h.put("producer.gap", "--source-id", "g2", "producer=slack", "missed=channel x before 12-01")
	if err := os.WriteFile(filepath.Join(h.aits, "gw", "spool", "junk.json"), []byte("not an event"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := h.serve("--routes", routes)
	eventually(t, "the deliveries", func() bool {
		q := h.queue("")
		return q.counts("lead-a")[0] == 2 && q.counts("lead-b")[0] == 1 && q.counts("super-agent")[0] >= 2
	})
	s.stop(t)
	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		got[h.next("lead-a").Event.Payload["observation"]] = true
	}
	if !got["o1"] || !got["o3"] {
		t.Errorf("lead-a got observations %v, want o1 and o3", got)
	}
	var notes []string
	rows, err := h.db().Query(`SELECT r.note FROM event_routes r JOIN events e ON e.id = r.event_id WHERE e.kind = 'pane.state' AND r.note != '' ORDER BY r.note`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		notes = append(notes, n)
	}
	rows.Close()
	if len(notes) != 2 || notes[0] != "same_state" || notes[1] != "stale" {
		t.Errorf("notes = %v", notes)
	}
	var events, seen int
	h.db().QueryRow(`SELECT COUNT(*), SUM(seen) FROM events WHERE kind = 'pane.state'`).Scan(&events, &seen)
	if events != 4 || seen != 5 {
		t.Errorf("pane.state events %d seen %d, want 4 and 5", events, seen)
	}
	if d := h.next("lead-b"); d.Event.Kind != "producer.gap" || d.Role != "owner" {
		t.Errorf("lead-b got %+v", d)
	}
	l := h.item("list", "--owner", "super-agent")
	found := false
	for _, it := range l.Items {
		found = found || it.Key == "task:check:rejected-spool"
	}
	if !found {
		t.Errorf("no rejected-spool item: %+v", l.Items)
	}
}
