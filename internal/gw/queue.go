package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Deliveries (#186): each routed inbox.file event is one delivery to its
// route. A consumer claims the oldest queued one with wait, for a lease, and
// acks it when done or releases it; a lease that runs out puts it back.
// serve acks a delivery itself when the inbox's consumer filed the file
// (done_dir), moved it to another inbox (that copy is an event and a
// delivery of its own) or removed it. aits-gw never changes an inbox.

// tsFormat is the time format of the deliveries table: fixed width, so its
// strings sort as the times do.
const tsFormat = "2006-01-02T15:04:05.000000000Z"

func ts(t time.Time) string { return t.UTC().Format(tsFormat) }

// DefaultLease is how long a claim lasts unless wait is given --lease.
const DefaultLease = 30 * time.Minute

// queueDelivery puts the delivery of event eventID to route, once.
func queueDelivery(ctx context.Context, db *sql.DB, eventID, route string, requires map[string]string, at string) error {
	if requires == nil {
		requires = map[string]string{}
	}
	req, _ := json.Marshal(requires) // cannot fail: strings only
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO deliveries (id, event_id, route, state, requires, queued_at)
		VALUES (?, ?, ?, 'queued', ?, ?) ON CONFLICT DO NOTHING`, "d-"+eventID, eventID, route, string(req), ts(t))
	return err
}

// errDelivery is a delivery that cannot take the step asked: code is the
// error code (not_found, not_open, not_claimed, missing_evidence).
type errDelivery struct{ code, msg string }

func (e errDelivery) Error() string { return e.msg }

// delivery is one delivery as wait, ack and queue print it.
type delivery struct {
	ID         string            `json:"delivery"`
	Route      string            `json:"route"`
	State      string            `json:"state"`
	QueuedAt   string            `json:"queued_at"`
	LeaseUntil string            `json:"lease_until,omitempty"`
	Claims     int               `json:"claims"`
	Released   string            `json:"released,omitempty"`
	Requires   map[string]string `json:"requires"`
	AckedAt    string            `json:"acked_at,omitempty"`
	AckedHow   string            `json:"acked_how,omitempty"`
	SourceID   string            `json:"source_id"`
	Event      *eventView        `json:"event,omitempty"`
}

// eventView is the event a delivery carries.
type eventView struct {
	ID       string            `json:"id"`
	Kind     string            `json:"kind"`
	SourceID string            `json:"source_id"`
	Payload  map[string]string `json:"payload"`
	PutAt    string            `json:"put_at"`
}

const deliveryColumns = `d.id, d.route, d.state, d.queued_at, d.lease_until, d.claims, d.released,
	d.requires, d.acked_at, d.acked_how, e.id, e.kind, e.source_id, e.payload, e.put_at`

type scanner interface{ Scan(...any) error }

func scanDelivery(row scanner, withEvent bool) (*delivery, error) {
	var d delivery
	var req, payload string
	var e eventView
	if err := row.Scan(&d.ID, &d.Route, &d.State, &d.QueuedAt, &d.LeaseUntil, &d.Claims, &d.Released,
		&req, &d.AckedAt, &d.AckedHow, &e.ID, &e.Kind, &e.SourceID, &payload, &e.PutAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(req), &d.Requires); err != nil {
		return nil, fmt.Errorf("delivery %s: %w", d.ID, err)
	}
	d.SourceID = e.SourceID
	if withEvent {
		if err := json.Unmarshal([]byte(payload), &e.Payload); err != nil {
			return nil, fmt.Errorf("delivery %s: %w", d.ID, err)
		}
		d.Event = &e
	}
	return &d, nil
}

// immediate runs fn in a transaction that takes the write lock first
// (BEGIN IMMEDIATE), so a claim never fails halfway for a busy database.
func immediate(ctx context.Context, db *sql.DB, fn func(*sql.Conn) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

// claim takes the oldest delivery of route that is queued or whose lease ran
// out, for lease; nil if there is none.
func claim(ctx context.Context, db *sql.DB, route string, where map[string]string, lease time.Duration, now time.Time) (*delivery, error) {
	var d *delivery
	err := immediate(ctx, db, func(c *sql.Conn) error {
		cond, args := whereSQL(where)
		row := c.QueryRowContext(ctx, `SELECT `+deliveryColumns+` FROM deliveries d JOIN events e ON e.id = d.event_id
			WHERE d.route = ? AND (d.state = 'queued' OR d.state = 'claimed' AND d.lease_until < ?)`+cond+`
			ORDER BY d.queued_at, d.id LIMIT 1`, append([]any{route, ts(now)}, args...)...)
		var err error
		if d, err = scanDelivery(row, true); errors.Is(err, sql.ErrNoRows) {
			d = nil
			return nil
		} else if err != nil {
			return err
		}
		d.State, d.LeaseUntil, d.Claims = "claimed", ts(now.Add(lease)), d.Claims+1
		_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'claimed', claimed_at = ?, lease_until = ?, claims = ?
			WHERE id = ?`, ts(now), d.LeaseUntil, d.Claims, d.ID)
		return err
	})
	return d, err
}

// getDelivery reads delivery id inside a transaction.
func getDelivery(ctx context.Context, c *sql.Conn, id string) (*delivery, error) {
	row := c.QueryRowContext(ctx, `SELECT `+deliveryColumns+` FROM deliveries d JOIN events e ON e.id = d.event_id
		WHERE d.id = ?`, id)
	d, err := scanDelivery(row, false)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errDelivery{"not_found", "no delivery " + id}
	}
	return d, err
}

// ack marks delivery id handled, with evidence; it must be open and the
// evidence must hold every key its route requires, each value containing
// what the key requires.
func ack(ctx context.Context, db *sql.DB, id string, evidence map[string]string, now time.Time) (*delivery, error) {
	var d *delivery
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDelivery(ctx, c, id); err != nil {
			return err
		}
		if d.State == "acked" {
			return errDelivery{"not_open", fmt.Sprintf("delivery %s is already acked (%s at %s)", id, d.AckedHow, d.AckedAt)}
		}
		var missing []string
		for k, want := range d.Requires {
			if v, ok := evidence[k]; !ok || !strings.Contains(v, want) {
				missing = append(missing, fmt.Sprintf("%s=<value containing %q>", k, want))
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			return errDelivery{"missing_evidence", fmt.Sprintf("delivery %s needs --evidence %s", id, strings.Join(missing, " --evidence "))}
		}
		ev, _ := json.Marshal(evidence) // cannot fail: strings only
		d.State, d.AckedAt, d.AckedHow = "acked", ts(now), "ack"
		_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'acked', acked_at = ?, acked_how = 'ack', evidence = ?,
			lease_until = '' WHERE id = ?`, d.AckedAt, string(ev), id)
		return err
	})
	return d, err
}

// release puts claimed delivery id back in its queue, noting why.
func release(ctx context.Context, db *sql.DB, id, reason string, now time.Time) (*delivery, error) {
	var d *delivery
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDelivery(ctx, c, id); err != nil {
			return err
		}
		if d.State != "claimed" {
			return errDelivery{"not_claimed", fmt.Sprintf("delivery %s is %s, not claimed", id, d.State)}
		}
		note := ts(now)
		if reason != "" {
			note += " " + reason
		}
		d.State, d.LeaseUntil, d.Released = "queued", "", note
		_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'queued', lease_until = '', released = ? WHERE id = ?`, note, id)
		return err
	})
	return d, err
}

// routeQueue is one route in queue's output.
type routeQueue struct {
	Route          string `json:"route"`
	Queued         int    `json:"queued"`
	Claimed        int    `json:"claimed"`
	LeaseExpired   int    `json:"lease_expired"`
	OldestQueuedAt string `json:"oldest_queued_at"`
	OldestWaitS    int64  `json:"oldest_wait_s"`
}

// queueResult is what queue prints.
type queueResult struct {
	Status     string       `json:"status"`
	Routes     []routeQueue `json:"routes"`
	Deliveries []*delivery  `json:"deliveries,omitempty"`
}

// readQueue counts the open deliveries of every route, or of route, and
// lists those of route. A claim whose lease ran out waits again, so it
// counts as lease_expired and its queued_at in the oldest wait.
func readQueue(ctx context.Context, db *sql.DB, route string, where map[string]string, now time.Time) (queueResult, error) {
	res := queueResult{Status: "ok", Routes: []routeQueue{}}
	cond, args := whereSQL(where)
	rows, err := db.QueryContext(ctx, `SELECT `+deliveryColumns+` FROM deliveries d JOIN events e ON e.id = d.event_id
		WHERE d.state != 'acked' AND (? = '' OR d.route = ?)`+cond+` ORDER BY d.route, d.queued_at, d.id`,
		append([]any{route, route}, args...)...)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	byRoute := map[string]*routeQueue{}
	for rows.Next() {
		d, err := scanDelivery(rows, false)
		if err != nil {
			return res, err
		}
		q := byRoute[d.Route]
		if q == nil {
			q = &routeQueue{Route: d.Route}
			byRoute[d.Route] = q
		}
		waiting := d.State == "queued"
		switch {
		case waiting:
			q.Queued++
		case d.LeaseUntil < ts(now):
			q.LeaseExpired++
			waiting = true
		default:
			q.Claimed++
		}
		if waiting && (q.OldestQueuedAt == "" || d.QueuedAt < q.OldestQueuedAt) {
			q.OldestQueuedAt = d.QueuedAt
			if t, err := time.Parse(tsFormat, d.QueuedAt); err == nil {
				q.OldestWaitS = int64(now.Sub(t) / time.Second)
			}
		}
		if route != "" {
			res.Deliveries = append(res.Deliveries, d)
		}
	}
	if err := rows.Err(); err != nil {
		return res, err
	}
	for _, q := range byRoute {
		res.Routes = append(res.Routes, *q)
	}
	slices.SortFunc(res.Routes, func(a, b routeQueue) int { return strings.Compare(a.Route, b.Route) })
	if route != "" && len(res.Routes) == 0 {
		res.Routes = append(res.Routes, routeQueue{Route: route})
	}
	return res, nil
}

// settleDeliveries acks each open delivery whose file its inbox's consumer
// handled without aits-gw: filed under doneDir of its inbox (done), moved to
// another of dirs (moved) or removed (gone). Deliveries of an inbox not in
// dirs are left alone. It returns how many it acked.
func settleDeliveries(ctx context.Context, db *sql.DB, dirs []string, doneDir string, now time.Time) (int, error) {
	type open struct {
		id, inbox string
		payload   map[string]string
	}
	var list []open
	rows, err := db.QueryContext(ctx, `SELECT d.id, e.payload FROM deliveries d JOIN events e ON e.id = d.event_id
		WHERE d.state != 'acked' AND e.kind = ?`, inboxKind)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		var p map[string]string
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			rows.Close()
			return 0, fmt.Errorf("delivery %s: %w", id, err)
		}
		if slices.Contains(dirs, p["inbox"]) {
			list = append(list, open{id, p["inbox"], p})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(list) == 0 {
		return 0, err
	}
	byName := map[string][]inboxFile{}
	for _, dir := range dirs {
		if err := walkInbox(dir, func(path string, d fs.DirEntry) error {
			if uncopyable(d) == "" {
				byName[d.Name()] = append(byName[d.Name()], inboxFile{dir, d.Name(), path})
			}
			return nil
		}); err != nil {
			return 0, err
		}
	}
	n := 0
	for _, o := range list {
		how := "gone"
		for _, f := range byName[o.payload["name"]] {
			if f.dir == o.inbox {
				how = ""
				if sub, err := filepath.Rel(f.dir, f.path); doneDir != "" && err == nil && strings.HasPrefix(sub, doneDir+string(filepath.Separator)) {
					how = "done"
				}
				break
			}
			if how == "gone" {
				if same, err := sameFile(f, o.payload, now); err != nil {
					return n, err
				} else if same {
					how = "moved"
				}
			}
		}
		if how == "" {
			continue
		}
		res, err := db.ExecContext(ctx, `UPDATE deliveries SET state = 'acked', acked_at = ?, acked_how = ?, lease_until = ''
			WHERE id = ? AND state != 'acked'`, ts(now), how, o.id)
		if err != nil {
			return n, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n++
		}
	}
	return n, nil
}

// whereSQL is the condition that the payload of event e has every KEY=VALUE
// of where (#194); keys are valid names, quoted in the JSON path.
func whereSQL(where map[string]string) (string, []any) {
	keys := make([]string, 0, len(where))
	for k := range where {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	var args []any
	for _, k := range keys {
		b.WriteString(" AND json_extract(e.payload, ?) = ?")
		args = append(args, `$."`+k+`"`, where[k])
	}
	return b.String(), args
}

// expireDeliveries acks, as expired, each delivery of a kind with an
// expire_after in r that waited longer than that unclaimed (queued, or
// claimed with a lease that ran out): nobody took it (#194). It returns how
// many it acked.
func expireDeliveries(ctx context.Context, db *sql.DB, r *Routes, now time.Time) (int, error) {
	n := 0
	for kind, spec := range r.Kinds {
		if spec.expireAfter == 0 {
			continue
		}
		res, err := db.ExecContext(ctx, `UPDATE deliveries SET state = 'acked', acked_at = ?, acked_how = 'expired', lease_until = ''
			WHERE state != 'acked' AND NOT (state = 'claimed' AND lease_until >= ?) AND queued_at < ?
			AND event_id IN (SELECT id FROM events WHERE kind = ?)`, ts(now), ts(now), ts(now.Add(-spec.expireAfter)), kind)
		if err != nil {
			return n, err
		}
		k, _ := res.RowsAffected()
		n += int(k)
	}
	return n, nil
}
