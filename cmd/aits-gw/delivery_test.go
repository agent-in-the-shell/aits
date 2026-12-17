package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeRoutes(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "routes.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRoles runs #197: an event has one owner delivery and an fyi copy for
// each other route an fyi rule names; the fyi copy is read when handed out
// and never acked; ack and release check the version and the claim's token;
// ack records the follow-up.
func TestRoles(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"pr.review":{}},"rules":[
		{"route":"lead-b","role":"fyi"},
		{"route":"lead-a","event":["pr.review"]},
		{"route":"lead-a","role":"fyi"},
		{"route":"super-agent"}]}`)
	h.put("pr.review", "--source-id", "r1", "pr=org/repo#200")
	h.put("pr.review", "--source-id", "r2", "pr=org/repo#201")
	s := h.serve("--routes", routes)
	eventually(t, "owner and fyi deliveries", func() bool {
		q := h.queue("")
		return q.counts("lead-a") == [3]int{2, 0, 0} && q.unread("lead-b") == 2
	})
	if q := h.queue(""); q.counts("super-agent") != [3]int{} {
		t.Errorf("super-agent got deliveries: %+v", q.Routes)
	}

	// The fyi copy: read as it is handed out, no token, never acked.
	f := h.wait("--route", "lead-b", "--timeout", "2s")
	if f.Role != "fyi" || f.State != "read" || f.Token != "" || f.SourceID != "r1" || f.Version != 2 || f.Delivery[:2] != "f-" {
		t.Fatalf("fyi wait = %+v", f)
	}
	wantError(t, "ack fyi", h.run("ack", f.Delivery, "--json"), 1, "not_owner")
	if q := h.queue(""); q.unread("lead-b") != 1 {
		t.Errorf("lead-b unread after one read = %d", q.unread("lead-b"))
	}

	// The owner delivery: claimed with a token, version 2.
	d := h.wait("--route", "lead-a", "--timeout", "2s")
	if d.Role != "owner" || d.State != "claimed" || d.Token == "" || d.Version != 2 || d.SourceID != "r1" {
		t.Fatalf("owner wait = %+v", d)
	}
	wantError(t, "both follow-ups", h.run("ack", d.Delivery, "--follow-up", "item-1", "--no-follow-up", "x", "--json"), 2, "invalid_input")
	wantError(t, "stale version", h.run("ack", d.Delivery, "--version", "1", "--json"), 1, "stale_version")
	wantError(t, "wrong token", h.run("ack", d.Delivery, "--token", "0000000000000000", "--json"), 1, "stale_token")
	out := h.run("ack", d.Delivery, "--token", d.Token, "--version", "2", "--follow-up", "item-1", "--json")
	var a deliveryOut
	decode(t, out.stdout, &a)
	if out.code != 0 || a.State != "acked" || a.Version != 3 || a.FollowUp["item"] != "item-1" || a.Token != "" {
		t.Fatalf("ack = %+v (code %d, stderr %q)", a, out.code, out.stderr)
	}

	// A lease that ran out and was claimed again: the old token is stale.
	d1 := h.wait("--route", "lead-a", "--lease", "200ms", "--timeout", "2s")
	time.Sleep(300 * time.Millisecond)
	d2 := h.wait("--route", "lead-a", "--timeout", "2s")
	if d1.SourceID != "r2" || d2.SourceID != "r2" || d1.Token == d2.Token || d2.Claims != 2 {
		t.Fatalf("reclaim: %+v then %+v", d1, d2)
	}
	wantError(t, "release old token", h.run("release", d2.Delivery, "--token", d1.Token, "--json"), 1, "stale_token")
	out = h.run("release", d2.Delivery, "--token", d2.Token, "--reason", "later", "--json")
	if out.code != 0 {
		t.Fatalf("release: %q %q", out.stdout, out.stderr)
	}
	// Without a follow-up, the ack records that none was given.
	out = h.run("ack", d2.Delivery, "--json")
	decode(t, out.stdout, &a)
	if out.code != 0 || a.FollowUp["none"] != "not given" {
		t.Errorf("ack without follow-up = %+v", a)
	}
	s.stop(t)

	for name, body := range map[string]string{
		"bad role":      `{"version":2,"kinds":{"k.x":{}},"rules":[{"route":"a","role":"boss"}]}`,
		"fyi requires":  `{"version":2,"kinds":{"k.x":{}},"rules":[{"route":"a","role":"fyi","requires":{"link":"x"}}]}`,
		"fyi urgent":    `{"version":2,"kinds":{"k.x":{}},"rules":[{"route":"a","role":"fyi","urgent":true}]}`,
		"fyi group":     `{"version":2,"kinds":{"k.x":{}},"ambiguous":"s","rules":[{"route":"a","role":"fyi","group":"g"}]}`,
		"overdue zero":  ``,
		"version minus": ``,
	} {
		switch name {
		case "overdue zero":
			wantError(t, name, h.run("wait", "--json", "--route", "a", "--overdue", "0s"), 2, "invalid_input")
		case "version minus":
			wantError(t, name, h.run("ack", "d-x", "--version", "-1", "--json"), 2, "invalid_input")
		default:
			wantError(t, name, newHome(t).run("serve", "--json", "--routes", writeRoutes(t, body)), 2, "invalid_input")
		}
	}
}

// unread returns the unread fyi copies of route.
func (q queueOut) unread(route string) int {
	for _, r := range q.Routes {
		if r.Route == route {
			return r.Unread
		}
	}
	return 0
}

// TestWaitOrder runs #197: wait hands out deliveries that waited past
// --overdue first, then urgent ones, each oldest first.
func TestWaitOrder(t *testing.T) {
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"job.failed":{}},"rules":[
		{"route":"ops","field":["prio"],"glob":["high"],"urgent":true},
		{"route":"ops"}]}`)
	h.put("job.failed", "--source-id", "e1", "prio=low")
	h.put("job.failed", "--source-id", "e2", "prio=high")
	h.put("job.failed", "--source-id", "e3", "prio=high")
	s := h.serve("--routes", routes)
	eventually(t, "three deliveries", func() bool { return h.queue("").counts("ops") == [3]int{3, 0, 0} })
	s.stop(t)

	if d := h.wait("--route", "ops", "--timeout", "2s"); d.SourceID != "e2" || !d.Urgent {
		t.Errorf("first = %+v, want urgent e2", d)
	}
	time.Sleep(50 * time.Millisecond)
	// Everything waited past 10ms: the oldest goes first, urgent or not.
	if d := h.wait("--route", "ops", "--overdue", "10ms", "--timeout", "2s"); d.SourceID != "e1" || d.Urgent {
		t.Errorf("overdue first = %+v, want e1", d)
	}
	if d := h.wait("--route", "ops", "--timeout", "2s"); d.SourceID != "e3" {
		t.Errorf("last = %+v, want e3", d)
	}
}

// schema7 is the database of aits-gw before #197, as its migrations 1–7
// left it.
var schema7 = []string{
	`CREATE TABLE events (id TEXT PRIMARY KEY, kind TEXT NOT NULL, source_id TEXT NOT NULL, payload TEXT NOT NULL,
		put_at TEXT NOT NULL, ingested_at TEXT NOT NULL, seen INTEGER NOT NULL DEFAULT 1, UNIQUE (kind, source_id)) STRICT`,
	`CREATE TABLE event_routes (event_id TEXT PRIMARY KEY REFERENCES events (id), route TEXT NOT NULL, rule INTEGER NOT NULL,
		ambiguous TEXT NOT NULL DEFAULT '', routed_at TEXT NOT NULL) STRICT`,
	`CREATE TABLE deliveries (id TEXT PRIMARY KEY, event_id TEXT NOT NULL UNIQUE REFERENCES events (id), route TEXT NOT NULL,
		state TEXT NOT NULL CHECK (state IN ('queued', 'claimed', 'acked')), requires TEXT NOT NULL DEFAULT '{}',
		queued_at TEXT NOT NULL, claimed_at TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '',
		claims INTEGER NOT NULL DEFAULT 0, released TEXT NOT NULL DEFAULT '', acked_at TEXT NOT NULL DEFAULT '',
		acked_how TEXT NOT NULL DEFAULT '', evidence TEXT NOT NULL DEFAULT '{}') STRICT`,
	`CREATE TABLE decisions (id TEXT PRIMARY KEY, key TEXT NOT NULL, owner TEXT NOT NULL, raised_by TEXT NOT NULL,
		question TEXT NOT NULL, options TEXT NOT NULL, recommendation TEXT NOT NULL, links TEXT NOT NULL,
		executor TEXT NOT NULL, supersedes TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL CHECK (status IN ('open', 'answered', 'withdrawn', 'expired')),
		created_at TEXT NOT NULL, updated_at TEXT NOT NULL, due_at TEXT NOT NULL DEFAULT '',
		expires_at TEXT NOT NULL DEFAULT '', answer TEXT NOT NULL DEFAULT '{}', closed_reason TEXT NOT NULL DEFAULT '',
		executed_at TEXT NOT NULL DEFAULT '', result TEXT NOT NULL DEFAULT '') STRICT`,
	`CREATE UNIQUE INDEX decisions_open_key ON decisions (owner, key) WHERE status = 'open'`,
	`CREATE TABLE decision_history (decision_id TEXT NOT NULL REFERENCES decisions (id), at TEXT NOT NULL,
		by TEXT NOT NULL, change TEXT NOT NULL) STRICT`,
	`ALTER TABLE event_routes ADD COLUMN note TEXT NOT NULL DEFAULT ''`,
	`INSERT INTO events (id, kind, source_id, payload, put_at, ingested_at) VALUES
		('e1', 'pane.done', 'p1', '{"pane":"w1"}', '2026-12-16T00:00:00Z', '2026-12-16T00:00:00Z'),
		('e2', 'pane.done', 'p2', '{"pane":"w2"}', '2026-12-16T00:00:01Z', '2026-12-16T00:00:01Z')`,
	`INSERT INTO deliveries (id, event_id, route, state, queued_at) VALUES
		('d-e1', 'e1', 'sessions', 'queued', '2026-12-16T00:00:00.000000000Z')`,
	`INSERT INTO deliveries (id, event_id, route, state, queued_at, acked_at, acked_how) VALUES
		('d-e2', 'e2', 'sessions', 'acked', '2026-12-16T00:00:01.000000000Z', '2026-12-16T00:00:02.000000000Z', 'ack')`,
	`INSERT INTO decisions (id, key, owner, raised_by, question, options, recommendation, links, executor, status,
		created_at, updated_at) VALUES ('dec-1', 'k', 'lead-a', 'lead-a', 'Q?', '[]', '{"option":"","why":"w"}', '[]',
		'lead-a', 'open', '2026-12-06T00:00:00.000000000Z', '2026-12-06T00:00:00.000000000Z')`,
	`PRAGMA user_version = 7`,
}

// TestMigrateDeliveries runs #197's migration: a schema 7 database keeps
// its deliveries, as owner deliveries; acked ones get the follow-up
// {"none":"migrated"}, and open ones are still claimed and acked.
func TestMigrateDeliveries(t *testing.T) {
	h := newHome(t)
	dir := filepath.Join(h.aits, "gw")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range schema7 {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	db.Close()
	if err := os.Chmod(filepath.Join(dir, "gw.db"), 0o600); err != nil {
		t.Fatal(err)
	}

	if st := h.status(); st.SchemaVersion != 30 {
		t.Fatalf("schema after migration = %d", st.SchemaVersion)
	}
	var role, follow string
	if err := h.db().QueryRow(`SELECT role, follow_up FROM deliveries WHERE id = 'd-e2'`).Scan(&role, &follow); err != nil {
		t.Fatal(err)
	}
	if role != "owner" || follow != `{"none":"migrated"}` {
		t.Errorf("migrated acked delivery: role %q, follow_up %q", role, follow)
	}
	var dec string
	if err := h.db().QueryRow(`SELECT status FROM decisions WHERE id = 'dec-1'`).Scan(&dec); err != nil || dec != "told" {
		t.Errorf("migrated open decision is %q (%v), want told", dec, err)
	}
	d := h.wait("--route", "sessions", "--timeout", "2s")
	if d.Delivery != "d-e1" || d.Role != "owner" || d.Token == "" || d.Version != 2 {
		t.Fatalf("wait after migration = %+v", d)
	}
	if out := h.run("ack", d.Delivery, "--token", d.Token, "--no-follow-up", "seen", "--json"); out.code != 0 {
		t.Errorf("ack after migration: %q %q", out.stdout, out.stderr)
	}
}
