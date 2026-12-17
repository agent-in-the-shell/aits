package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// Time and escalation (#202, #196 R11, T6, T7). serve turns time into
// internal events: an item's reminder; and an escalation while a reason
// holds: an item past its due time, a decision the user was not told of in
// time, an answered or executing decision past its expiry, an owner
// delivery queued too long. An escalation tells its tiers in turn (the
// owner, then the super-agent, then the health monitor, which tells the
// user), one tier per escalate period, until the object changes: only a
// change of the object itself (a new version, a delivery claimed) counts as
// handled, never closing the escalation's own delivery. At the health tier
// it repeats every repeat period, at most maxRepeats times, then stays in
// the digest. Clocks pause while serve was down.

// escalationKind is the prefix of escalation events: escalation.raised, and
// item.reminder is an item event.
const escalationKind = "escalation."

// healthTier is the last tier: the health monitor tells the user.
const healthTier = "health"

// maxRepeats bounds how often the health tier is repeated.
const maxRepeats = 3

// consumerWindow is how recently a route must have claimed a delivery for
// its queued deliveries to escalate.
const consumerWindow = 7 * 24 * time.Hour

// timers are serve's escalation periods, set with --timer KEY=DURATION.
type timers struct {
	Escalate time.Duration // how long each tier has before the next
	Queue    time.Duration // how long an owner delivery may wait queued
	Untold   time.Duration // how long a decision may wait untold
	Repeat   time.Duration // how often the health tier repeats
}

func defaultTimers() timers {
	return timers{Escalate: time.Hour, Queue: 4 * time.Hour, Untold: 26 * time.Hour, Repeat: 24 * time.Hour}
}

// parseTimers reads --timer KEY=DURATION values over the defaults.
func parseTimers(given []string) (timers, error) {
	t := defaultTimers()
	for _, kv := range given {
		k, v, ok := strings.Cut(kv, "=")
		d, err := time.ParseDuration(v)
		if !ok || err != nil || d <= 0 {
			return t, fmt.Errorf("--timer %q is not KEY=DURATION with a positive DURATION", kv)
		}
		switch k {
		case "escalate":
			t.Escalate = d
		case "queue":
			t.Queue = d
		case "untold":
			t.Untold = d
		case "repeat":
			t.Repeat = d
		default:
			return t, fmt.Errorf("--timer %s: KEY is escalate, queue, untold or repeat", k)
		}
	}
	return t, nil
}

// condition is one reason to escalate, as it holds now.
type condition struct {
	object, reason string
	version        int
	tiers          []string
}

// tiersFor is the order an escalation about something owned by owner
// tells: owner, the super-agent, the health monitor; skipOwner starts at
// the super-agent (the owner is not who handles it, as for gw's own
// deliveries).
func tiersFor(owner string, skipOwner bool) []string {
	if owner == superAgent || skipOwner {
		return []string{superAgent, healthTier}
	}
	return []string{owner, superAgent, healthTier}
}

// conditions lists every reason to escalate that holds at now.
func conditions(ctx context.Context, db *sql.DB, t timers, now time.Time) ([]condition, error) {
	var list []condition
	add := func(q string, args []any, f func(object string, version int, owner, extra string) condition) error {
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var object, owner, extra string
			var version int
			if err := rows.Scan(&object, &version, &owner, &extra); err != nil {
				return err
			}
			list = append(list, f(object, version, owner, extra))
		}
		return rows.Err()
	}
	if err := add(`SELECT id, version, owner, '' FROM items WHERE status = 'open' AND due_at <= ?`, []any{ts(now)},
		func(o string, v int, owner, _ string) condition {
			return condition{o, "overdue", v, tiersFor(owner, false)}
		}); err != nil {
		return nil, err
	}
	if err := add(`SELECT id, version, owner, '' FROM decisions WHERE status = 'untold' AND created_at <= ?`, []any{ts(now.Add(-t.Untold))},
		func(o string, v int, _, _ string) condition {
			return condition{o, "untold", v, tiersFor(superAgent, false)}
		}); err != nil {
		return nil, err
	}
	if err := add(`SELECT id, version, owner, '' FROM decisions WHERE status IN ('answered', 'executing')
		AND expires_at != '' AND expires_at <= ?`, []any{ts(now)},
		func(o string, v int, owner, _ string) condition {
			return condition{o, "not_closed", v, tiersFor(owner, false)}
		}); err != nil {
		return nil, err
	}
	// Only routes with a consumer: one that claimed a delivery within
	// consumerWindow. A route nobody waits on yet (a consumer still in
	// shadow) has nobody to tell; the health check's super_agent_idle
	// covers the super-agent.
	if err := add(`SELECT d.id, d.version, d.route, e.kind FROM deliveries d JOIN events e ON e.id = d.event_id
		WHERE d.role = 'owner' AND d.state = 'queued' AND d.queued_at <= ? AND d.cooldown_until <= ?
		AND e.kind NOT LIKE 'escalation.%'
		AND d.route IN (SELECT route FROM deliveries WHERE claimed_at >= ?)`, []any{ts(now.Add(-t.Queue)), ts(now), ts(now.Add(-consumerWindow))},
		func(o string, v int, route, kind string) condition {
			return condition{o, "queued", v, tiersFor(route, internalKind(kind))}
		}); err != nil {
		return nil, err
	}
	return list, nil
}

// escalation is one escalation as the digest and health print it.
type escalation struct {
	ID         string   `json:"id"`
	Object     string   `json:"object"`
	Reason     string   `json:"reason"`
	Tiers      []string `json:"tiers"`
	Tier       int      `json:"tier"`
	Version    int      `json:"version"`
	StartedAt  string   `json:"started_at"`
	NextAt     string   `json:"next_at"`
	Repeats    int      `json:"repeats"`
	ResolvedAt string   `json:"resolved_at,omitempty"`
}

const escalationColumns = `id, object, reason, tiers, tier, version, started_at, next_at, repeats, resolved_at`

func scanEscalation(row scanner) (*escalation, error) {
	var e escalation
	var tiers string
	if err := row.Scan(&e.ID, &e.Object, &e.Reason, &tiers, &e.Tier, &e.Version, &e.StartedAt, &e.NextAt, &e.Repeats, &e.ResolvedAt); err != nil {
		return nil, err
	}
	return &e, json.Unmarshal([]byte(tiers), &e.Tiers)
}

// timeTick is serve's time step: reminders, then escalations.
func timeTick(ctx context.Context, db *sql.DB, t timers, now time.Time) error {
	if err := pauseClocks(ctx, db, now); err != nil {
		return err
	}
	if err := remind(ctx, db, now); err != nil {
		return err
	}
	list, err := conditions(ctx, db, t, now)
	if err != nil {
		return err
	}
	holds := map[string]condition{}
	for _, c := range list {
		holds[c.object+" "+c.reason] = c
	}
	return immediate(ctx, db, func(c *sql.Conn) error {
		rows, err := c.QueryContext(ctx, `SELECT `+escalationColumns+` FROM escalations WHERE resolved_at = ''`)
		if err != nil {
			return err
		}
		var active []*escalation
		for rows.Next() {
			e, err := scanEscalation(rows)
			if err != nil {
				rows.Close()
				return err
			}
			active = append(active, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range active {
			cond, ok := holds[e.Object+" "+e.Reason]
			if !ok || cond.version != e.Version {
				// Handled: the reason is gone, or the object changed.
				if _, err := c.ExecContext(ctx, `UPDATE escalations SET resolved_at = ? WHERE id = ?`, ts(now), e.ID); err != nil {
					return err
				}
				if ok {
					continue // starts again below, from the first tier
				}
				delete(holds, e.Object+" "+e.Reason)
				continue
			}
			delete(holds, e.Object+" "+e.Reason)
			if e.NextAt > ts(now) {
				continue
			}
			last := e.Tier == len(e.Tiers)-1
			switch {
			case !last:
				e.Tier++
				e.NextAt = ts(now.Add(t.Escalate))
				if e.Tiers[e.Tier] == healthTier {
					e.NextAt = ts(now.Add(t.Repeat))
				}
			case e.Repeats < maxRepeats:
				e.Repeats++
				e.NextAt = ts(now.Add(t.Repeat))
			default:
				e.NextAt = "9999" // stays in the digest, no more notices
			}
			if _, err := c.ExecContext(ctx, `UPDATE escalations SET tier = ?, next_at = ?, repeats = ? WHERE id = ?`,
				e.Tier, e.NextAt, e.Repeats, e.ID); err != nil {
				return err
			}
			if err := notify(ctx, c, e, now); err != nil {
				return err
			}
		}
		for _, cond := range holds {
			e := &escalation{ID: fmt.Sprintf("esc-%s-%08x", now.UTC().Format("20060102"), rand.Uint32()), Object: cond.object,
				Reason: cond.reason, Tiers: cond.tiers, Version: cond.version, StartedAt: ts(now), NextAt: ts(now.Add(t.Escalate))}
			if _, err := c.ExecContext(ctx, `INSERT INTO escalations (`+escalationColumns+`) VALUES (?, ?, ?, ?, 0, ?, ?, ?, 0, '')`,
				e.ID, e.Object, e.Reason, jsonString(e.Tiers), e.Version, e.StartedAt, e.NextAt); err != nil {
				return err
			}
			if err := notify(ctx, c, e, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// notify tells e's current tier: an escalation.raised delivery to a route;
// the health tier is read by "aits-gw health" and the digest.
func notify(ctx context.Context, c *sql.Conn, e *escalation, now time.Time) error {
	to := e.Tiers[e.Tier]
	if to == healthTier {
		return nil
	}
	payload := map[string]string{"escalation": e.ID, "object": e.Object, "reason": e.Reason, "tier": fmt.Sprint(e.Tier),
		"started_at": e.StartedAt}
	return putInternalSource(ctx, c, escalationKind+"raised", fmt.Sprintf("%s#%d.%d", e.ID, e.Tier, e.Repeats), to, roleOwner, payload, false, now)
}

// remind sends each open item whose reminder time came an item.reminder
// delivery, once per reminder time.
func remind(ctx context.Context, db *sql.DB, now time.Time) error {
	rows, err := db.QueryContext(ctx, `SELECT `+itemColumns+` FROM items WHERE status = 'open' AND remind_at != '' AND remind_at <= ?`, ts(now))
	if err != nil {
		return err
	}
	var list []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, it := range list {
		if err := putInternalSource(ctx, db, itemKind+"reminder", it.ID+"@remind:"+it.RemindAt, it.Owner, roleOwner, itemPayload(it), false, now); err != nil {
			return err
		}
	}
	return nil
}

// pauseClocks moves the escalation clocks on by the time serve was down:
// a gap between ticks of more than a minute.
func pauseClocks(ctx context.Context, db *sql.DB, now time.Time) error {
	var last string
	err := db.QueryRowContext(ctx, `SELECT value FROM gw_meta WHERE key = 'last_tick'`).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if t, perr := time.Parse(tsFormat, last); err == nil && perr == nil {
		if gap := now.Sub(t); gap > time.Minute {
			rows, err := db.QueryContext(ctx, `SELECT id, next_at FROM escalations WHERE resolved_at = '' AND next_at != '9999'`)
			if err != nil {
				return err
			}
			type shift struct{ id, next string }
			var shifts []shift
			for rows.Next() {
				var id, next string
				if err := rows.Scan(&id, &next); err != nil {
					rows.Close()
					return err
				}
				if n, err := time.Parse(tsFormat, next); err == nil {
					shifts = append(shifts, shift{id, ts(n.Add(gap))})
				}
			}
			rows.Close()
			for _, s := range shifts {
				if _, err := db.ExecContext(ctx, `UPDATE escalations SET next_at = ? WHERE id = ?`, s.next, s.id); err != nil {
					return err
				}
			}
		}
	}
	_, err = db.ExecContext(ctx, `INSERT INTO gw_meta (key, value) VALUES ('last_tick', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, ts(now))
	return err
}

// digestResult is what the daily summary needs (#196 R11).
type digestResult struct {
	Status      string         `json:"status"`
	Untold      []*Decision    `json:"untold"`
	ToRelay     []*Item        `json:"to_relay"`
	Overdue     []*Item        `json:"overdue"`
	OpenItems   map[string]int `json:"open_items"`
	Anomalies   []*delivery    `json:"anomalies"`
	Escalations []*escalation  `json:"escalations"`
	AtUser      []*escalation  `json:"at_user"`
}

// digest reads the digest at now.
func digest(ctx context.Context, db *sql.DB, now time.Time) (*digestResult, error) {
	r := &digestResult{Status: "ok", OpenItems: map[string]int{}, Anomalies: []*delivery{}, Escalations: []*escalation{}, AtUser: []*escalation{}}
	var err error
	if r.Untold, err = listDecisions(ctx, db, decUntold, "", false, now); err != nil {
		return nil, err
	}
	if r.ToRelay, err = listItems(ctx, db, "all", "", "", true); err != nil {
		return nil, err
	}
	open, err := listItems(ctx, db, "open", "", "", false)
	if err != nil {
		return nil, err
	}
	r.Overdue = []*Item{}
	for _, it := range open {
		r.OpenItems[it.Owner]++
		if it.DueAt <= ts(now) {
			r.Overdue = append(r.Overdue, it)
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM deliveries d JOIN events e ON e.id = d.event_id
		WHERE d.state = 'anomaly' ORDER BY d.queued_at`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		d, err := scanDelivery(rows, false)
		if err != nil {
			rows.Close()
			return nil, err
		}
		r.Anomalies = append(r.Anomalies, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	esc, err := activeEscalations(ctx, db)
	if err != nil {
		return nil, err
	}
	for _, e := range esc {
		r.Escalations = append(r.Escalations, e)
		if e.Tiers[e.Tier] == healthTier {
			r.AtUser = append(r.AtUser, e)
		}
	}
	return r, nil
}

func activeEscalations(ctx context.Context, db *sql.DB) ([]*escalation, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+escalationColumns+` FROM escalations WHERE resolved_at = '' ORDER BY started_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*escalation
	for rows.Next() {
		e, err := scanEscalation(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, e)
	}
	return list, rows.Err()
}
