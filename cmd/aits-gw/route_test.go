package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type routeEntry struct {
	SourceID  string   `json:"source_id"`
	Routed    string   `json:"routed"`
	Rule      int      `json:"rule"`
	Ambiguous []string `json:"ambiguous"`
	Actual    string   `json:"actual"`
}

type kindEntry struct {
	Kind     string `json:"kind"`
	SourceID string `json:"source_id"`
}

type routeResult struct {
	Status     string       `json:"status"`
	Events     int          `json:"events"`
	Matched    int          `json:"matched"`
	Mismatched []routeEntry `json:"mismatched"`
	Unrouted   []string     `json:"unrouted"`
	Unknown    []string     `json:"unknown"`
	Undeclared []kindEntry  `json:"undeclared"`
}

// routesFile writes a routes file shaped like the one a super-agent would
// generate: each lead's own inbox, the job owners as one group, the kinds,
// then the main inbox and a catch-all.
func routesFile(t *testing.T, main, a, b string) string {
	t.Helper()
	r := map[string]any{
		"version":   1,
		"ambiguous": "super-agent",
		"rules": []map[string]any{
			{"route": "lead-a", "inbox": realDir(t, a)},
			{"route": "lead-b", "inbox": realDir(t, b)},
			{"route": "lead-a", "group": "jobs", "kind": []string{"failure", "recovery"}, "field": []string{"name", "task"}, "glob": []string{"book-*", "shared-*"}},
			{"route": "lead-b", "group": "jobs", "kind": []string{"failure", "recovery"}, "field": []string{"name", "task"}, "glob": []string{"ai-digest", "shared-*"}},
			{"route": "lead-a", "kind": []string{"report"}},
			{"route": "super-agent", "inbox": realDir(t, main)},
			{"route": "super-agent"},
		},
	}
	b2, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "routes.json")
	if err := os.WriteFile(path, b2, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRoutes runs stage 1 step 1 (#184): serve --routes records a route for
// every inbox event and nothing else changes; route check compares those
// routes with where the files went.
func TestRoutes(t *testing.T) {
	h := newHome(t)
	main, a, b := t.TempDir(), t.TempDir(), t.TempDir()
	writeInbox(t, main, map[string]string{
		"job.json":    `{"kind":"failure","name":"book-v2-x"}`,            // lead-a by job
		"task.json":   `{"kind":"recovery","name":"","task":"ai-digest"}`, // lead-b by task, name empty
		"amb.json":    `{"kind":"failure","name":"shared-1"}`,             // both: ambiguous
		"report.json": `{"kind":"report"}`,                                // lead-a by kind
		"self.json":   `{"kind":"other"}`,                                 // the main inbox
		"done/x.json": `not json`,                                         // the main inbox
		"gone.json":   `{"kind":"other"}`,
	})
	writeInbox(t, b, map[string]string{"direct.json": `{"kind":"report"}`}) // lead-b's own inbox wins
	// One message, same content, sent to both leads: each stays where sent.
	writeInbox(t, a, map[string]string{"both.json": `{"kind":"note"}`})
	writeInbox(t, b, map[string]string{"both.json": `{"kind":"note"}`})
	routes := routesFile(t, main, a, b)
	before := map[string]map[string]string{"main": snapshot(t, main), "a": snapshot(t, a), "b": snapshot(t, b)}

	dirs := []string{"--inbox", main, "--inbox", a, "--inbox", b}
	s := h.serve(append(dirs, "--routes", routes)...)
	h.until("every file", func(st status) bool { return st.Events == 10 })
	var routed int
	for i := 0; i < 100 && routed < 10; i++ {
		if err := h.db().QueryRow("SELECT COUNT(*) FROM event_routes").Scan(&routed); err != nil {
			t.Fatal(err)
		}
		if routed < 10 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	out := s.stop(t)
	if out.code != 0 || out.stderr != "" {
		t.Errorf("serve: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	after := map[string]map[string]string{"main": snapshot(t, main), "a": snapshot(t, a), "b": snapshot(t, b)}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("serve --routes changed an inbox:\n before %v\n after  %v", before, after)
	}

	got := map[string]string{}
	rows, err := h.db().Query("SELECT e.source_id, r.route || ' ' || r.rule || ' ' || r.ambiguous FROM events e JOIN event_routes r ON r.event_id = e.id")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, v string
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		got[id] = strings.TrimSpace(v)
	}
	rows.Close()
	want := map[string]string{
		id(t, main, "job.json"):    "lead-a 3",
		id(t, main, "task.json"):   "lead-b 4",
		id(t, main, "amb.json"):    "super-agent 3 lead-a lead-b",
		id(t, main, "report.json"): "lead-a 5",
		id(t, main, "self.json"):   "super-agent 6",
		id(t, main, "x.json"):      "super-agent 6",
		id(t, main, "gone.json"):   "super-agent 6",
		id(t, b, "direct.json"):    "lead-b 2",
		id(t, a, "both.json"):      "lead-a 1",
		id(t, b, "both.json"):      "lead-b 2",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("recorded routes:\n got  %v\n want %v", got, want)
	}

	// What the inboxes' owners did: job.json moved to lead-a, task.json to
	// lead-b, report.json left with the super-agent (a mismatch), gone.json
	// removed (unknown).
	move := func(from, to, name string) {
		t.Helper()
		if err := os.Rename(filepath.Join(from, name), filepath.Join(to, name)); err != nil {
			t.Fatal(err)
		}
	}
	move(main, a, "job.json")
	move(main, b, "task.json")
	if err := os.Remove(filepath.Join(main, "gone.json")); err != nil {
		t.Fatal(err)
	}
	res := routeCheck(t, h, routes, dirs...)
	wantRes := routeResult{
		Status: "mismatch", Events: 10, Matched: 8,
		Mismatched: []routeEntry{{SourceID: id(t, main, "report.json"), Routed: "lead-a", Rule: 5, Actual: "super-agent"}},
		Unrouted:   []string{},
		Unknown:    []string{id(t, main, "gone.json")},
		Undeclared: []kindEntry{},
	}
	if !reflect.DeepEqual(res, wantRes) {
		t.Errorf("route check = %+v\nwant %+v", res, wantRes)
	}
	text := h.run("route", "check", "--routes", routes, "--inbox", main, "--inbox", a, "--inbox", b)
	for _, line := range []string{"status: mismatch\n", "  " + id(t, main, "report.json") + "  routed lead-a (rule 5), actual super-agent\n", "unknown: 1\n"} {
		if !strings.Contains(text.stdout, line) {
			t.Errorf("text output lacks %q: %q", line, text.stdout)
		}
	}
	if since := routeCheck(t, h, routes, append(dirs, "--since", "1ns")...); since.Events != 0 {
		t.Errorf("route check --since 1ns = %+v, want no events", since)
	}
}

func routeCheck(t *testing.T, h *home, routes string, args ...string) routeResult {
	t.Helper()
	out := h.run(append([]string{"route", "check", "--json", "--routes", routes}, args...)...)
	var r routeResult
	decode(t, out.stdout, &r)
	if out.code != 0 || out.stderr != "" {
		t.Fatalf("route check: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	return r
}

// TestRoutesInvalid checks that serve and route check refuse a routes file
// they cannot use.
func TestRoutesInvalid(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"not json":       `{`,
		"version":        `{"version":3,"rules":[{"route":"a"}]}`,
		"no rules":       `{"version":1,"rules":[]}`,
		"unknown field":  `{"version":1,"rules":[{"route":"a","when":"x"}]}`,
		"bad route":      `{"version":1,"rules":[{"route":"A b"}]}`,
		"relative inbox": `{"version":1,"rules":[{"route":"a","inbox":"in"}]}`,
		"glob alone":     `{"version":1,"rules":[{"route":"a","glob":["x*"]}]}`,
		"glob class":     `{"version":1,"rules":[{"route":"a","field":["name"],"glob":["[ab]*"]}]}`,
		"group":          `{"version":1,"rules":[{"route":"a","group":"g"}]}`,
		"v1 kinds":       `{"version":1,"kinds":{"pr.merged":{}},"rules":[{"route":"a"}]}`,
		"v1 event":       `{"version":1,"rules":[{"route":"a","event":["inbox.file"]}]}`,
		"kind inbox":     `{"version":2,"kinds":{"inbox.file":{}},"rules":[{"route":"a"}]}`,
		"kind decision":  `{"version":2,"kinds":{"decision.answered":{}},"rules":[{"route":"a"}]}`,
		"kind name":      `{"version":2,"kinds":{"Pr Merged":{}},"rules":[{"route":"a"}]}`,
		"event unknown":  `{"version":2,"kinds":{"pr.merged":{}},"rules":[{"route":"a","event":["pane.done"]}]}`,
		"kind field":     `{"version":2,"kinds":{"pr.merged":{"ttl":"1h"}},"rules":[{"route":"a"}]}`,
	} {
		path := filepath.Join(t.TempDir(), "routes.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		h := newHome(t)
		wantError(t, name+": serve", h.run("serve", "--json", "--routes", path), 2, "invalid_input")
		wantError(t, name+": route check", h.run("route", "check", "--json", "--routes", path, "--inbox", dir), 2, "invalid_input")
	}
	h := newHome(t)
	wantError(t, "missing file", h.run("route", "check", "--json", "--routes", filepath.Join(dir, "nope"), "--inbox", dir), 2, "invalid_input")
	wantError(t, "no --routes", h.run("route", "check", "--json", "--inbox", dir), 2, "invalid_input")
	wantError(t, "no --inbox", h.run("route", "check", "--json", "--routes", filepath.Join(dir, "nope")), 2, "invalid_input")
}

// TestRoutesReload checks that serve follows a changed routes file, keeps
// the rules it has when the file turns invalid (reported once), and keeps a
// route once recorded.
func TestRoutesReload(t *testing.T) {
	h := newHome(t)
	in := t.TempDir()
	path := filepath.Join(t.TempDir(), "routes.json")
	write := func(body string) {
		t.Helper()
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	routeOf := func(name string) string {
		t.Helper()
		var r string
		for i := 0; i < 200; i++ {
			err := h.db().QueryRow("SELECT r.route FROM events e JOIN event_routes r ON r.event_id = e.id WHERE e.source_id = ?", id(t, in, name)).Scan(&r)
			if err == nil {
				return r
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s was never routed", name)
		return ""
	}
	write(`{"version":1,"rules":[{"route":"first"}]}`)
	writeInbox(t, in, map[string]string{"a.json": "{}"})
	s := h.serve("--inbox", in, "--routes", path)
	if r := routeOf("a.json"); r != "first" {
		t.Errorf("a.json routed to %q, want first", r)
	}
	write(`{"version":1,"rules":[{"route":"second-route"}]}`)
	writeInbox(t, in, map[string]string{"b.json": "{}"})
	if r := routeOf("b.json"); r != "second-route" {
		t.Errorf("b.json routed to %q, want second-route after the change", r)
	}
	write(`{"version":1,"rules":[]}`)
	writeInbox(t, in, map[string]string{"c.json": "{}"})
	if r := routeOf("c.json"); r != "second-route" {
		t.Errorf("c.json routed to %q, want the rules from before the invalid file", r)
	}
	out := s.stop(t)
	if n := strings.Count(out.stderr, "has no rules; keeping the routes loaded before"); n != 1 {
		t.Errorf("invalid routes file reported %d times, want once: %q", n, out.stderr)
	}
	if r := routeOf("a.json"); r != "first" {
		t.Errorf("a.json route changed to %q", r)
	}
}

// TestKinds runs #190: a version 2 routes file routes the kinds it
// declares, matching the event kind and payload fields, and records any
// other kind with no route or delivery (fail closed), reported by status
// and route check, until a routes file declares it.
func TestKinds(t *testing.T) {
	h := newHome(t)
	in := t.TempDir()
	path := filepath.Join(t.TempDir(), "routes.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path+".tmp", []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"version":2,"kinds":{"pane.done":{}},"rules":[
		{"route":"lead-a","event":["pane.done"],"field":["workspace"],"glob":["ws-a"]},
		{"route":"lead-b","inbox":"` + realDir(t, in) + `"},
		{"route":"super-agent"}]}`)
	for _, args := range [][]string{
		{"pane.done", "--source-id", "p1", "workspace=ws-a"},
		{"pane.done", "--source-id", "p2", "workspace=ws-b", "inbox=" + realDir(t, in)}, // inbox rules never match other kinds
		{"pr.merged", "--source-id", "r1", "repo=x"},
	} {
		h.put(args...)
	}
	s := h.serve("--routes", path)
	routeOf := func(sourceID string) string {
		var r, note string
		if err := h.db().QueryRow("SELECT r.route, r.note FROM events e JOIN event_routes r ON r.event_id = e.id WHERE e.source_id = ?", sourceID).Scan(&r, &note); err != nil {
			return "?"
		}
		return r + "/" + note
	}
	eventually(t, "the events routed", func() bool {
		return routeOf("p1") != "?" && routeOf("p2") != "?" && routeOf("r1") != "?"
	})
	for id, want := range map[string]string{"p1": "lead-a/", "p2": "super-agent/", "r1": "/undeclared"} {
		if got := routeOf(id); got != want {
			t.Errorf("%s routed %q, want %q", id, got, want)
		}
	}
	q := h.queue("")
	if q.counts("lead-a") != [3]int{1, 0, 0} || q.counts("super-agent") != [3]int{1, 0, 0} || len(q.Routes) != 2 {
		t.Errorf("queue = %+v, want one delivery each to lead-a and super-agent, none for pr.merged", q.Routes)
	}
	st := h.status()
	if st.Undeclared != 1 || len(st.UndeclaredKind) != 1 || st.UndeclaredKind[0].Kind != "pr.merged" || st.UndeclaredKind[0].Events != 1 {
		t.Errorf("status = %+v, want pr.merged undeclared once", st)
	}
	res := routeCheck(t, h, path, "--inbox", in)
	if res.Status != "mismatch" || len(res.Undeclared) != 1 || res.Undeclared[0] != (kindEntry{"pr.merged", "r1"}) {
		t.Errorf("route check = %+v, want pr.merged undeclared", res)
	}

	// Declared now: routed once, delivered.
	write(`{"version":2,"kinds":{"pane.done":{},"pr.merged":{}},"rules":[{"route":"projects","event":["pr.merged"]},{"route":"super-agent"}]}`)
	eventually(t, "pr.merged routed", func() bool { return routeOf("r1") == "projects/" })
	if q := h.queue("projects"); q.counts("projects") != [3]int{1, 0, 0} {
		t.Errorf("queue projects = %+v", q.Routes)
	}
	if st := h.status(); st.Undeclared != 0 || len(st.UndeclaredKind) != 0 {
		t.Errorf("status after declaring = %+v", st)
	}
	if got := routeOf("p1"); got != "lead-a/" {
		t.Errorf("p1 rerouted to %q; a recorded route must stay", got)
	}
	if out := s.stop(t); out.code != 0 || out.stderr != "" {
		t.Errorf("serve: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	text := h.run("status")
	if !strings.Contains(text.stdout, "undeclared: 0\n") {
		t.Errorf("text status = %q", text.stdout)
	}
}
