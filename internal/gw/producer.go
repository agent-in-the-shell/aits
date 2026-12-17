package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"
)

// The producer contract on gw's side (#205, #196 R7, R12).
//
// A state-type source without a version (a pane's status, a PR's checks)
// is observed: the producer puts each observation with payload state_of
// (the source item), observation (an id it keeps for re-sends) and
// observed_at (RFC 3339). gw records every observation but delivers only a
// change: one whose state (the payload without those three keys) differs
// from the newest observation of the same kind and item. A re-sent
// observation id is a duplicate; an observation older than the newest, or
// with the same state, is recorded with no route (note stale or
// same_state).
//
// A spool file that is not an event is moved to spool/rejected, and gw
// opens (or retrieves) one super-agent item to look at them.
//
// A producer that cannot replay part of its source puts producer.gap,
// payload route (who should know; default the super-agent) and what it
// missed; gw delivers it as an owner delivery.

const gapKind = "producer.gap"

// observationKeys are the payload keys of an observation that are not its
// state.
var observationKeys = []string{"state_of", "observation", "observed_at"}

// observe judges a just-recorded observation e: if it repeats an earlier
// observation id, or its state is no news, it is noted with no route.
// It returns whether e is a duplicate of an observation recorded before.
func observe(ctx context.Context, db *sql.DB, e *Event, now string) (dup bool, err error) {
	item, obs := e.Payload["state_of"], e.Payload["observation"]
	if item == "" {
		return false, nil
	}
	var routed int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_routes WHERE event_id = ?`, e.ID).Scan(&routed); err != nil {
		return false, err
	}
	var mine string
	if err := db.QueryRowContext(ctx, `SELECT put_at FROM events WHERE id = ?`, e.ID).Scan(&mine); errors.Is(err, sql.ErrNoRows) || routed > 0 {
		return false, nil // a re-send of a (kind, source id) already recorded, or judged before
	} else if err != nil {
		return false, err
	}
	if obs != "" {
		var other string
		err := db.QueryRowContext(ctx, `SELECT id FROM events WHERE kind = ? AND id != ?
			AND json_extract(payload, '$.state_of') = ? AND json_extract(payload, '$.observation') = ?`,
			e.Kind, e.ID, item, obs).Scan(&other)
		if err == nil {
			_, err = db.ExecContext(ctx, `DELETE FROM events WHERE id = ?`, e.ID)
			if err == nil {
				_, err = db.ExecContext(ctx, `UPDATE events SET seen = seen + 1 WHERE id = ?`, other)
			}
			return true, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT payload FROM events WHERE kind = ? AND id != ?
		AND json_extract(payload, '$.state_of') = ? ORDER BY json_extract(payload, '$.observed_at') DESC, put_at DESC LIMIT 1`,
		e.Kind, e.ID, item)
	if err != nil {
		return false, err
	}
	var prev map[string]string
	if rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return false, err
		}
		if err := json.Unmarshal([]byte(raw), &prev); err != nil {
			rows.Close()
			return false, fmt.Errorf("event of %s: %w", item, err)
		}
	}
	rows.Close()
	if prev == nil {
		return false, nil
	}
	note := ""
	switch {
	case e.Payload["observed_at"] != "" && e.Payload["observed_at"] < prev["observed_at"]:
		note = "stale"
	case maps.Equal(stateOf(e.Payload), stateOf(prev)):
		note = "same_state"
	default:
		return false, nil
	}
	_, err = db.ExecContext(ctx, `INSERT INTO event_routes (event_id, route, rule, ambiguous, routed_at, note)
		VALUES (?, '', 0, '', ?, ?) ON CONFLICT (event_id) DO NOTHING`, e.ID, now, note)
	return false, err
}

func stateOf(p map[string]string) map[string]string {
	s := maps.Clone(p)
	for _, k := range observationKeys {
		delete(s, k)
	}
	return s
}

// producerTick delivers producer.gap events, and opens the super-agent's
// item for rejected spool files when there are any.
func producerTick(ctx context.Context, db *sql.DB, p paths, now time.Time) error {
	rows, err := db.QueryContext(ctx, `SELECT e.id, e.payload FROM events e WHERE e.kind = ?
		AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.event_id = e.id)`, gapKind)
	if err != nil {
		return err
	}
	type gap struct{ id, route string }
	var gaps []gap
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var payload map[string]string
		_ = json.Unmarshal([]byte(raw), &payload)
		route := payload["route"]
		if validName(route) != "" {
			route = superAgent
		}
		gaps = append(gaps, gap{id, route})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, g := range gaps {
		if err := queueDelivery(ctx, db, g.id, g.route, roleOwner, false, nil, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	names, err := spooled(p.rejected)
	if err != nil || len(names) == 0 {
		return err
	}
	return immediate(ctx, db, func(c *sql.Conn) error {
		var id string
		err := c.QueryRowContext(ctx, `SELECT id FROM items WHERE owner = ? AND key = 'task:check:rejected-spool' AND status = 'open'`, superAgent).Scan(&id)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, _, err = openItemConn(ctx, c, openItemRequest{Owner: superAgent, Key: "task:check:rejected-spool",
			Title: fmt.Sprintf("%d spool files were rejected as not events: see %s", len(names), p.rejected),
			By:    gwOpener, Due: now.Add(24 * time.Hour)}, now)
		return err
	})
}
