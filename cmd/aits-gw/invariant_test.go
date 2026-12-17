package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestInvariants runs #204: random operations through the binary, from a
// fixed seed (AITS_GW_SEED overrides it), with serve running; after every
// batch it checks the invariants of #196 against gw.db:
//
//   - an event has at most one open owner delivery;
//   - every open item has an owner and a due time, every open decision an
//     owner and an executor, every open delivery a route;
//   - every closed item's result reached its owner, opener and followers,
//     except the closer (the user's via the super-agent, gw's nowhere);
//   - no operation fails with an internal error: a refused step is a
//     usage error or a named refusal, never "store".
func TestInvariants(t *testing.T) {
	seed := uint64(196)
	if s := os.Getenv("AITS_GW_SEED"); s != "" {
		seed, _ = strconv.ParseUint(s, 10, 64)
	}
	t.Logf("seed %d (rerun with AITS_GW_SEED=%d)", seed, seed)
	r := rand.New(rand.NewPCG(seed, seed))
	h := newHome(t)
	routes := writeRoutes(t, `{"version":2,"kinds":{"job.failed":{},"pr.review":{}},"rules":[
		{"route":"lead-a","event":["job.failed"]},{"route":"lead-b","event":["pr.review"]},
		{"route":"super-agent","role":"fyi","event":["pr.review"]}]}`)
	s := h.serve("--routes", routes, "--timer", "escalate=1s", "--timer", "queue=2s", "--timer", "untold=2s")
	defer s.stop(t)

	routesOf := []string{"lead-a", "lead-b", "super-agent"}
	pick := func(list []string) string { return list[r.IntN(len(list))] }
	var items, decisions, held []string
	tokens := map[string]string{}
	n := 0
	run := func(args ...string) map[string]any {
		out := h.run(append(args, "--json")...)
		var m map[string]any
		_ = json.Unmarshal([]byte(out.stdout), &m)
		if e, ok := m["error"].(map[string]any); ok && (e["code"] == "store" || out.code == 0) {
			t.Fatalf("seed %d op %d: %q: internal error %v (stderr %q)", seed, n, args, e, out.stderr)
		}
		if out.code > 2 {
			t.Fatalf("seed %d op %d: %q: exit %d %q", seed, n, args, out.code, out.stderr)
		}
		return m
	}
	str := func(m map[string]any, path ...string) string {
		var v any = m
		for _, k := range path {
			mm, ok := v.(map[string]any)
			if !ok {
				return ""
			}
			v = mm[k]
		}
		switch x := v.(type) {
		case string:
			return x
		case float64:
			return strconv.Itoa(int(x))
		}
		return ""
	}
	for n = 0; n < 300; n++ {
		if n == 150 {
			time.Sleep(2500 * time.Millisecond) // let due times, expiries and escalations come
		}
		switch op := r.IntN(14); op {
		case 0, 1:
			kind := pick([]string{"job.failed", "pr.review"})
			run("event", "put", kind, "--source-id", fmt.Sprintf("s%d", n), "job=x")
		case 2:
			m := run("wait", "--route", pick(routesOf), "--timeout", "100ms", "--lease", pick([]string{"200ms", "30m"}))
			if d := str(m, "delivery"); d != "" && str(m, "role") == "owner" {
				held, tokens[d] = append(held, d), str(m, "token")
			}
		case 3:
			if len(held) > 0 {
				d := pick(held)
				args := []string{"ack", d, "--token", tokens[d]}
				if len(items) > 0 && r.IntN(2) == 0 {
					args = append(args, "--follow-up", pick(items))
				}
				run(args...)
			}
		case 4:
			if len(held) > 0 {
				d := pick(held)
				run("release", d, "--token", tokens[d], "--cooldown", "0s")
			}
		case 5:
			if len(held) > 0 {
				d := pick(held)
				run("forward", d, "--to", pick(routesOf), "--reason", "random", "--token", tokens[d])
			}
		case 6:
			owner := pick(routesOf)
			m := run("item", "open", "--owner", owner, "--key", fmt.Sprintf("task:k:%d", r.IntN(4)), "--title", "t",
				"--by", pick(append(routesOf, "user", "gw")), "--due", pick([]string{"1s", "1h"}))
			if id := str(m, "item", "id"); id != "" {
				items = append(items, id)
			}
		case 7, 8:
			if len(items) > 0 {
				id := pick(items)
				m := run("item", "show", id)
				owner, ver := str(m, "item", "owner"), str(m, "item", "version")
				switch r.IntN(5) {
				case 0:
					run("item", "done", id, "--by", owner, "--result", "ok", "--version", ver)
				case 1:
					run("item", "transfer", id, "--by", owner, "--to", pick(routesOf), "--reason", "r", "--version", ver)
				case 2:
					run("item", "extend", id, "--by", owner, "--due", "2h", "--reason", "r", "--version", ver)
				case 3:
					if len(items) > 1 {
						run("item", "merge", id, "--by", owner, "--into", pick(items), "--reason", "r", "--version", ver)
					}
				case 4:
					run("item", "withdraw", id, "--by", pick(append(routesOf, "user")), "--reason", "r", "--version", ver)
				}
			}
		case 9:
			args := []string{"decision", "open", "--owner", pick(routesOf), "--raised-by", "w", "--key", fmt.Sprintf("k%d", r.IntN(3)),
				"--question", "Q?", "--option", "a=A", "--option", "b=B", "--recommend", "a", "--why", "w", "--expires", pick([]string{"1s", "1h"})}
			if len(items) > 0 && r.IntN(2) == 0 {
				args = append(args, "--item", pick(items))
			}
			if id := str(run(args...), "decision", "id"); id != "" {
				decisions = append(decisions, id)
			}
		case 10, 11:
			if len(decisions) > 0 {
				id := pick(decisions)
				m := run("decision", "show", id)
				owner, seq := str(m, "decision", "owner"), str(m, "decision", "answer_seq")
				switch r.IntN(5) {
				case 0:
					run("decision", "told", id, "--by", "super-agent")
				case 1:
					run("decision", "answer", id, "--option", pick([]string{"a", "b"}))
				case 2:
					if seq != "" && seq != "0" {
						run("decision", "executing", id, "--by", owner, "--seq", seq)
					}
				case 3:
					run("decision", "executed", id, "--by", owner)
				case 4:
					run("decision", "withdraw", id, "--by", owner, "--reason", "r")
				}
			}
		case 12:
			if len(items) > 0 {
				id := pick(items)
				owner := str(run("item", "show", id), "item", "owner")
				m := run("dispatch", "record", "--item", id, "--worker", "w1", "--by", owner)
				if dsp := str(m, "dispatch", "id"); dsp != "" {
					run("event", "put", "job.failed", "--source-id", fmt.Sprintf("p%d", n), "dispatch="+dsp,
						"dispatch_state="+pick([]string{"", "done", "gone"}))
				}
			}
		case 13:
			if len(items) > 0 && r.IntN(2) == 0 {
				id := pick(items)
				owner := str(run("item", "show", id), "item", "owner")
				run("link", "add", "--item", id, "--source", fmt.Sprintf("github:x#%d", r.IntN(3)), "--by", owner)
			}
			run("event", "put", "pr.review", "--source-id", fmt.Sprintf("l%d", n), fmt.Sprintf("source_item=github:x#%d", r.IntN(3)))
		}
		if n%40 == 39 {
			checkInvariants(t, h, seed, n)
		}
	}
	checkInvariants(t, h, seed, n)
	db := h.db()
	for _, q := range []string{"SELECT COUNT(*) FROM events", "SELECT COUNT(*) FROM items", "SELECT COUNT(*) FROM decisions",
		"SELECT COUNT(*) FROM dispatches", "SELECT COUNT(*) FROM links", "SELECT COUNT(*) FROM deliveries WHERE acked_how = 'forwarded'",
		"SELECT COUNT(*) FROM items WHERE status != 'open'", "SELECT COUNT(*) FROM escalations"} {
		var c int
		db.QueryRow(q).Scan(&c)
		t.Logf("%s: %d", q, c)
	}
}

func checkInvariants(t *testing.T, h *home, seed uint64, n int) {
	t.Helper()
	db := h.db()
	fail := func(format string, a ...any) {
		t.Fatalf("seed %d after op %d: "+format, append([]any{seed, n}, a...)...)
	}
	one := func(q string) int {
		var c int
		if err := db.QueryRow(q).Scan(&c); err != nil && err != sql.ErrNoRows {
			fail("%s: %v", q, err)
		}
		return c
	}
	if c := one(`SELECT COUNT(*) FROM (SELECT event_id FROM deliveries WHERE role = 'owner'
		AND state IN ('queued', 'claimed', 'anomaly') GROUP BY event_id HAVING COUNT(*) > 1)`); c > 0 {
		fail("%d events have more than one open owner delivery", c)
	}
	if c := one(`SELECT COUNT(*) FROM items WHERE status = 'open' AND (owner = '' OR due_at = '')`); c > 0 {
		fail("%d open items lack an owner or a due time", c)
	}
	if c := one(`SELECT COUNT(*) FROM decisions WHERE status IN ('untold', 'told', 'answered', 'executing')
		AND (owner = '' OR executor = '')`); c > 0 {
		fail("%d open decisions lack an owner or an executor", c)
	}
	if c := one(`SELECT COUNT(*) FROM deliveries WHERE state NOT IN ('acked', 'read') AND route = ''`); c > 0 {
		fail("%d open deliveries have no route", c)
	}
	rows, err := db.Query(`SELECT id, owner, opener, followers, closed_by FROM items WHERE status NOT IN ('open', 'merged')`)
	if err != nil {
		fail("%v", err)
	}
	type closed struct{ id, owner, opener, followers, by string }
	var list []closed
	for rows.Next() {
		var c closed
		rows.Scan(&c.id, &c.owner, &c.opener, &c.followers, &c.by)
		list = append(list, c)
	}
	rows.Close()
	for _, c := range list {
		var followers []string
		json.Unmarshal([]byte(c.followers), &followers)
		for _, to := range append([]string{c.owner, c.opener}, followers...) {
			if to == "user" {
				to = "super-agent"
			}
			if to == c.by || to == "gw" {
				continue
			}
			if k := one(`SELECT COUNT(*) FROM events e JOIN deliveries d ON d.event_id = e.id WHERE e.kind = 'item.result'
				AND json_extract(e.payload, '$.item') = '` + c.id + `' AND d.route = '` + to + `'`); k == 0 {
				fail("closed item %s: no result delivered to %s", c.id, to)
			}
		}
	}
	_ = strings.TrimSpace
}
