package main

import "testing"

type linkOut struct {
	ID        string `json:"id"`
	Item      string `json:"item"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	CreatedBy string `json:"created_by"`
	CreatedAt string `json:"created_at"`
	EndedAt   string `json:"ended_at"`
	EndedWhy  string `json:"ended_why"`
}

type linkResult struct {
	Status string    `json:"status"`
	Link   linkOut   `json:"link"`
	Links  []linkOut `json:"links"`
}

// TestLinks runs #206: events of a linked source item go to the item's
// owner before the routes file, and a link wins over a dispatch id hint;
// one active link per source item; a link ends with its item.
func TestLinks(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"pr.review":{}},"rules":[{"route":"projects-lead"}]}`)
	s := h.serve("--routes", routes)
	a := h.item("open", "--owner", "lead-a", "--key", "task:ship:x", "--title", "Ship X", "--by", "lead-a", "--due", "24h").Item
	b := h.item("open", "--owner", "lead-b", "--key", "task:ship:y", "--title", "Ship Y", "--by", "lead-b", "--due", "24h").Item
	db := h.dispatch("record", "--item", b.ID, "--worker", "w", "--by", "lead-b").Dispatch

	wantError(t, "link by another", h.run("link", "add", "--item", a.ID, "--source", "github:org/repo#200", "--by", "lead-b", "--json"), 1, "not_allowed")
	out := h.run("link", "add", "--item", a.ID, "--source", "github:org/repo#200", "--by", "lead-a", "--json")
	var l linkResult
	decode(t, out.stdout, &l)
	if out.code != 0 || l.Status != "linked" || l.Link.Status != "active" || l.Link.Item != a.ID {
		t.Fatalf("link add = %+v (%q)", l, out.stderr)
	}
	wantError(t, "second link", h.run("link", "add", "--item", b.ID, "--source", "github:org/repo#200", "--by", "lead-b", "--json"), 1, "already_linked")

	// Linked, with a hint pointing elsewhere: the link wins.
	h.put("pr.review", "--source-id", "r1", "source_item=github:org/repo#200", "dispatch_hint="+db.ID)
	eventually(t, "the linked review", func() bool { return h.queue("").counts("lead-a")[0] == 1 })
	if q := h.queue(""); q.counts("lead-b")[0] != 0 || q.unread("projects-lead") != 1 {
		t.Errorf("after the linked review: %+v", q.Routes)
	}
	// Not linked: the hint counts.
	h.put("pr.review", "--source-id", "r2", "source_item=github:org/repo#201", "dispatch_hint="+db.ID)
	eventually(t, "the hinted review", func() bool { return h.queue("").counts("lead-b")[0] == 1 })

	// The item closes: the link ends; later events go by the routes file.
	h.item("done", a.ID, "--by", "lead-a", "--result", "shipped", "--version", "1")
	h.put("pr.review", "--source-id", "r3", "source_item=github:org/repo#200")
	eventually(t, "the review after the item closed", func() bool { return h.queue("").counts("projects-lead")[0] == 1 })
	s.stop(t)
	wantError(t, "remove an ended link", h.run("link", "remove", "--source", "github:org/repo#200", "--by", "lead-a", "--json"), 1, "link_not_found")
	var list linkResult
	decode(t, h.run("link", "list", "--item", a.ID, "--json").stdout, &list)
	if len(list.Links) != 1 || list.Links[0].Status != "ended" || list.Links[0].EndedWhy != "item done" {
		t.Errorf("link list = %+v", list)
	}
	wantError(t, "link a closed item", h.run("link", "add", "--item", a.ID, "--source", "github:org/repo#9", "--by", "lead-a", "--json"), 1, "not_open")
}
