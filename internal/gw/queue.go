package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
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

// DefaultOverdue is how long a delivery waits before wait hands it out
// ahead of urgent ones, unless wait is given --overdue (#197).
const DefaultOverdue = time.Hour

// queueDelivery puts the delivery of event eventID to route, once: the
// owner's, queued and named d-EVENT, or an fyi copy, unread and named
// f-EVENT-ROUTE.
func queueDelivery(ctx context.Context, db *sql.DB, eventID, route, role string, urgent bool, requires map[string]string, at string) error {
	if requires == nil {
		requires = map[string]string{}
	}
	req, _ := json.Marshal(requires) // cannot fail: strings only
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return err
	}
	id, state := "d-"+eventID, "queued"
	if role == roleFYI {
		id, state = "f-"+eventID+"-"+route, "unread"
	}
	hops := "[]"
	if role == roleOwner {
		hops = jsonString([]string{route})
	}
	_, err = db.ExecContext(ctx, `INSERT INTO deliveries (id, event_id, route, role, state, urgent, requires, queued_at, hops)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, id, eventID, route, role, state, urgent, string(req), ts(t), hops)
	return err
}

// errDelivery is a delivery that cannot take the step asked: code is the
// error code (not_found, not_open, not_claimed, not_owner, stale_version,
// stale_token, missing_evidence).
type errDelivery struct{ code, msg string }

func (e errDelivery) Error() string { return e.msg }

// delivery is one delivery as wait, ack and queue print it.
type delivery struct {
	ID         string            `json:"delivery"`
	Route      string            `json:"route"`
	Role       string            `json:"role"`
	State      string            `json:"state"`
	Urgent     bool              `json:"urgent,omitempty"`
	Version    int               `json:"version"`
	Token      string            `json:"-"` // printed only to the claimer
	FollowUp   map[string]string `json:"follow_up,omitempty"`
	Failures   int               `json:"failures"`
	Cooldown   string            `json:"cooldown_until,omitempty"`
	Hops       []string          `json:"hops,omitempty"`
	Handover   string            `json:"handover,omitempty"`
	Anomaly    string            `json:"anomaly_item,omitempty"`
	QueuedAt   string            `json:"queued_at"`
	LeaseUntil string            `json:"lease_until,omitempty"`
	Claims     int               `json:"claims"`
	Released   string            `json:"released,omitempty"`
	Requires   map[string]string `json:"requires"`
	AckedAt    string            `json:"acked_at,omitempty"`
	AckedHow   string            `json:"acked_how,omitempty"`
	SourceID   string            `json:"source_id"`
	EventID    string            `json:"-"`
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

const deliveryColumns = `d.id, d.route, d.role, d.state, d.urgent, d.version, d.token, d.follow_up,
	d.failures, d.cooldown_until, d.hops, d.handover, d.anomaly_item,
	d.queued_at, d.lease_until, d.claims, d.released,
	d.requires, d.acked_at, d.acked_how, e.id, e.kind, e.source_id, e.payload, e.put_at`

type scanner interface{ Scan(...any) error }

func scanDelivery(row scanner, withEvent bool) (*delivery, error) {
	var d delivery
	var req, payload, follow, hops string
	var e eventView
	if err := row.Scan(&d.ID, &d.Route, &d.Role, &d.State, &d.Urgent, &d.Version, &d.Token, &follow,
		&d.Failures, &d.Cooldown, &hops, &d.Handover, &d.Anomaly,
		&d.QueuedAt, &d.LeaseUntil, &d.Claims, &d.Released,
		&req, &d.AckedAt, &d.AckedHow, &e.ID, &e.Kind, &e.SourceID, &payload, &e.PutAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(req), &d.Requires); err != nil {
		return nil, fmt.Errorf("delivery %s: %w", d.ID, err)
	}
	if err := json.Unmarshal([]byte(follow), &d.FollowUp); err != nil {
		return nil, fmt.Errorf("delivery %s: %w", d.ID, err)
	}
	if len(d.FollowUp) == 0 {
		d.FollowUp = nil
	}
	if err := json.Unmarshal([]byte(hops), &d.Hops); err != nil {
		return nil, fmt.Errorf("delivery %s: %w", d.ID, err)
	}
	d.SourceID, d.EventID = e.SourceID, e.ID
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

// claim hands out the next delivery of route for lease; nil if there is
// none. Candidates are owner deliveries that are queued or whose lease ran
// out, and unread fyi copies. Those that waited longer than overdue come
// first, then urgent ones, each oldest first (#197). An owner delivery is
// claimed with a new token; an fyi copy is read as it is handed out, since
// nobody acks it.
func claim(ctx context.Context, db *sql.DB, route string, where map[string]string, lease, overdue time.Duration, now time.Time) (*delivery, error) {
	var d *delivery
	err := immediate(ctx, db, func(c *sql.Conn) error {
		cond, args := whereSQL(where)
		for {
			row := c.QueryRowContext(ctx, `SELECT `+deliveryColumns+` FROM deliveries d JOIN events e ON e.id = d.event_id
				WHERE d.route = ? AND (d.state IN ('queued', 'unread') OR d.state = 'claimed' AND d.lease_until < ?)
				AND d.cooldown_until <= ?`+cond+`
				ORDER BY d.queued_at < ? DESC, CASE WHEN d.queued_at < ? THEN 0 ELSE d.urgent END DESC, d.queued_at, d.id LIMIT 1`,
				append(append([]any{route, ts(now), ts(now)}, args...), ts(now.Add(-overdue)), ts(now.Add(-overdue)))...)
			var err error
			if d, err = scanDelivery(row, true); errors.Is(err, sql.ErrNoRows) {
				d = nil
				return nil
			} else if err != nil {
				return err
			}
			if d.State == "claimed" {
				// Its lease lapsed: a failure (#198). It may move to
				// anomaly or to its handover, so look again.
				if err := failConn(ctx, c, d, 0, "lease lapsed", now); err != nil {
					return err
				}
				if d.State != "queued" {
					continue
				}
			}
			d.Version++
			if d.Role == roleFYI {
				d.State, d.AckedAt, d.AckedHow = "read", ts(now), "read"
				_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'read', acked_at = ?, acked_how = 'read', version = ?
					WHERE id = ?`, d.AckedAt, d.Version, d.ID)
				return err
			}
			d.State, d.LeaseUntil, d.Claims, d.Token = "claimed", ts(now.Add(lease)), d.Claims+1, newToken()
			_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'claimed', claimed_at = ?, lease_until = ?, claims = ?,
				token = ?, version = ? WHERE id = ?`, ts(now), d.LeaseUntil, d.Claims, d.Token, d.Version, d.ID)
			return err
		}
	})
	return d, err
}

// newToken is a claim's token: 16 random hex digits.
func newToken() string { return fmt.Sprintf("%016x", rand.Uint64()) }

// stepCheck is what a step on a delivery asserts about it: the version and the
// claim's token the caller read; zero values are not checked.
type stepCheck struct {
	version int
	token   string
}

// verify refuses a step on d, which is open, when k does not hold.
func (k stepCheck) verify(d *delivery, now time.Time) error {
	if k.version != 0 && k.version != d.Version {
		return errDelivery{"stale_version", fmt.Sprintf("delivery %s is at version %d, not %d; read it again", d.ID, d.Version, k.version)}
	}
	if k.token != "" && (d.State != "claimed" || k.token != d.Token || d.LeaseUntil < ts(now)) {
		return errDelivery{"stale_token", fmt.Sprintf("delivery %s is no longer claimed with this token; its lease ran out or it was claimed again", d.ID)}
	}
	return nil
}

// followUp is what an owner's ack says comes next (#197): an item, or
// nothing and why. Neither given is recorded as {"none":"not given"} until
// consumers send one (#197 is phased).
type followUp struct{ item, none string }

func (f followUp) value() map[string]string {
	switch {
	case f.item != "":
		return map[string]string{"item": f.item}
	case f.none != "":
		return map[string]string{"none": f.none}
	}
	return map[string]string{"none": "not given"}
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
func ack(ctx context.Context, db *sql.DB, id string, evidence map[string]string, follow followUp, k stepCheck, now time.Time) (*delivery, error) {
	var d *delivery
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		d, err = ackConn(ctx, c, id, evidence, follow, k, now)
		return err
	})
	return d, err
}

// ackConn is ack inside c's transaction, so another change (opening an
// item, #199) can take place with it or not at all.
func ackConn(ctx context.Context, c *sql.Conn, id string, evidence map[string]string, follow followUp, k stepCheck, now time.Time) (*delivery, error) {
	d, err := getDelivery(ctx, c, id)
	if err != nil {
		return nil, err
	}
	if d.Role == roleFYI {
		return nil, errDelivery{"not_owner", fmt.Sprintf("delivery %s is an fyi copy: it is read when wait hands it out, never acked", id)}
	}
	if d.State == "acked" {
		return nil, errDelivery{"not_open", fmt.Sprintf("delivery %s is already acked (%s at %s)", id, d.AckedHow, d.AckedAt)}
	}
	if err := k.verify(d, now); err != nil {
		return nil, err
	}
	var missing []string
	for k, want := range d.Requires {
		if v, ok := evidence[k]; !ok || !strings.Contains(v, want) {
			missing = append(missing, fmt.Sprintf("%s=<value containing %q>", k, want))
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, errDelivery{"missing_evidence", fmt.Sprintf("delivery %s needs --evidence %s", id, strings.Join(missing, " --evidence "))}
	}
	ev, _ := json.Marshal(evidence) // cannot fail: strings only
	d.FollowUp = follow.value()
	fu, _ := json.Marshal(d.FollowUp)
	d.State, d.AckedAt, d.AckedHow, d.LeaseUntil = "acked", ts(now), "ack", ""
	d.Version++
	_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'acked', acked_at = ?, acked_how = 'ack', evidence = ?,
		follow_up = ?, lease_until = '', token = '', version = ? WHERE id = ?`, d.AckedAt, string(ev), string(fu), d.Version, id)
	if err != nil {
		return nil, err
	}
	return d, handoverOnAck(ctx, c, d, now)
}

// release puts claimed delivery id back in its queue, noting why.
func release(ctx context.Context, db *sql.DB, id, reason string, cooldown time.Duration, k stepCheck, now time.Time) (*delivery, error) {
	var d *delivery
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDelivery(ctx, c, id); err != nil {
			return err
		}
		if d.State != "claimed" {
			return errDelivery{"not_claimed", fmt.Sprintf("delivery %s is %s, not claimed", id, d.State)}
		}
		if err := k.verify(d, now); err != nil {
			return err
		}
		d.Released = ts(now)
		if reason != "" {
			d.Released += " " + reason
		}
		return failConn(ctx, c, d, cooldown, "released", now)
	})
	return d, err
}

// routeQueue is one route in queue's output.
type routeQueue struct {
	Route          string `json:"route"`
	Queued         int    `json:"queued"`
	Claimed        int    `json:"claimed"`
	LeaseExpired   int    `json:"lease_expired"`
	Unread         int    `json:"unread"`
	Anomaly        int    `json:"anomaly"`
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
		WHERE d.state NOT IN ('acked', 'read') AND (? = '' OR d.route = ?)`+cond+` ORDER BY d.route, d.queued_at, d.id`,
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
		waiting := d.State == "queued" || d.State == "unread"
		switch {
		case d.State == "unread":
			q.Unread++
		case d.State == "anomaly":
			q.Anomaly++
			waiting = false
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
		WHERE d.state IN ('queued', 'claimed') AND e.kind = ?`, inboxKind)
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
		res, err := db.ExecContext(ctx, `UPDATE deliveries SET state = 'acked', acked_at = ?, acked_how = ?, lease_until = '',
			token = '', version = version + 1 WHERE id = ? AND state IN ('queued', 'claimed')`, ts(now), how, o.id)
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
		res, err := db.ExecContext(ctx, `UPDATE deliveries SET state = CASE role WHEN 'fyi' THEN 'read' ELSE 'acked' END,
			acked_at = ?, acked_how = 'expired', lease_until = '', token = '', version = version + 1
			WHERE state IN ('queued', 'claimed', 'unread') AND NOT (state = 'claimed' AND lease_until >= ?) AND queued_at < ?
			AND event_id IN (SELECT id FROM events WHERE kind = ? AND json_extract(payload, '$.dispatch') IS NULL)`, ts(now), ts(now), ts(now.Add(-spec.expireAfter)), kind)
		if err != nil {
			return n, err
		}
		k, _ := res.RowsAffected()
		n += int(k)
	}
	return n, nil
}
