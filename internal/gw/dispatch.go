package gw

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// Dispatch records (#201, #196 T3): each step a worker is told to do, on a
// task item or a decision, so a lead that restarts can tell whether a step
// was sent, finished or never started. The worker gets the dispatch id with
// the step and its events carry it (payload "dispatch"), so gw routes them
// to the owner of the step's item and moves the record on: any event of
// the step marks it sent; "dispatch_state":"done" finished, "gone"
// interrupted. A dispatch id a producer read off a source item, such as a
// PR trailer "AITS-Dispatch: dsp-…", comes as "dispatch_hint": it is only
// a routing hint, used while its item is open.

// Dispatch statuses.
const (
	dspPreparing   = "preparing"
	dspSent        = "sent"
	dspFinished    = "finished"
	dspInterrupted = "interrupted"
)

// Dispatch is a dispatch record as dispatch commands print it.
type Dispatch struct {
	ID        string `json:"id"`
	Object    string `json:"object"`
	Owner     string `json:"owner"`
	Worker    string `json:"worker"`
	Step      string `json:"step,omitempty"`
	Status    string `json:"status"`
	Outcome   string `json:"outcome,omitempty"`
	Version   int    `json:"version"`
	CreatedBy string `json:"created_by"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	SentAt    string `json:"sent_at,omitempty"`
	EndedAt   string `json:"ended_at,omitempty"`
}

type errDispatch struct{ code, msg string }

func (e errDispatch) Error() string { return e.msg }

func newDispatchID(now time.Time) string {
	return fmt.Sprintf("dsp-%s-%08x", now.UTC().Format("20060102"), rand.Uint32())
}

const dispatchColumns = `id, object, worker, step, status, outcome, version, created_by, created_at, updated_at, sent_at, ended_at`

func getDispatch(ctx context.Context, q queryer, id string) (*Dispatch, error) {
	var d Dispatch
	err := q.QueryRowContext(ctx, `SELECT `+dispatchColumns+` FROM dispatches WHERE id = ?`, id).Scan(&d.ID, &d.Object,
		&d.Worker, &d.Step, &d.Status, &d.Outcome, &d.Version, &d.CreatedBy, &d.CreatedAt, &d.UpdatedAt, &d.SentAt, &d.EndedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errDispatch{"dispatch_not_found", "no dispatch " + id}
	}
	if err != nil {
		return nil, err
	}
	owner, open, err := objectOwner(ctx, q, d.Object)
	if err != nil {
		return nil, err
	}
	_ = open
	d.Owner = owner
	return &d, nil
}

// objectOwner is the owner route of task item or decision id, and whether
// it is open.
func objectOwner(ctx context.Context, q queryer, id string) (owner string, open bool, err error) {
	var status string
	if strings.HasPrefix(id, "dec-") {
		err = q.QueryRowContext(ctx, `SELECT owner, status FROM decisions WHERE id = ?`, id).Scan(&owner, &status)
		open = decOpenStatus(status)
	} else {
		err = q.QueryRowContext(ctx, `SELECT owner, status FROM items WHERE id = ?`, id).Scan(&owner, &status)
		open = status == itemOpen
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, errDispatch{"invalid_input", fmt.Sprintf("no item or decision %s", id)}
	}
	return owner, open, err
}

// workItem is the task item a dispatch on object counts against: the item
// itself, or the item a decision belongs to (or the decision, if none).
func workItem(ctx context.Context, q queryer, object string) (string, error) {
	if !strings.HasPrefix(object, "dec-") {
		return object, nil
	}
	var item string
	if err := q.QueryRowContext(ctx, `SELECT item FROM decisions WHERE id = ?`, object).Scan(&item); err != nil {
		return "", err
	}
	if item == "" {
		return object, nil
	}
	return item, nil
}

// recordDispatchConn records a dispatch of worker to do step on object, by
// object's owner, inside c's transaction. The active dispatches (preparing
// or sent) of the same work item, its decisions included, end as
// superseded in the same write: a work item has one active step.
func recordDispatchConn(ctx context.Context, c *sql.Conn, object, worker, step, by string, now time.Time) (*Dispatch, error) {
	if why := validName(worker); why != "" {
		return nil, errDispatch{"invalid_input", fmt.Sprintf("--worker %q %s", worker, why)}
	}
	owner, open, err := objectOwner(ctx, c, object)
	if err != nil {
		return nil, err
	}
	if !open {
		return nil, errDispatch{"not_open", fmt.Sprintf("%s is closed: no new step on it", object)}
	}
	if by != owner {
		return nil, errDispatch{"not_allowed", fmt.Sprintf("only %s's owner %s records its dispatches, not %s", object, owner, by)}
	}
	work, err := workItem(ctx, c, object)
	if err != nil {
		return nil, err
	}
	if _, err := c.ExecContext(ctx, `UPDATE dispatches SET status = 'finished', outcome = 'superseded', ended_at = ?,
		updated_at = ?, version = version + 1 WHERE status IN ('preparing', 'sent') AND (object = ?
		OR object IN (SELECT id FROM decisions WHERE item = ?))`, ts(now), ts(now), work, work); err != nil {
		return nil, err
	}
	id := newDispatchID(now)
	if _, err := c.ExecContext(ctx, `INSERT INTO dispatches (`+dispatchColumns+`) VALUES (?, ?, ?, ?, 'preparing', '', 1, ?, ?, ?, '', '')`,
		id, object, worker, step, by, ts(now), ts(now)); err != nil {
		return nil, err
	}
	return getDispatch(ctx, c, id)
}

// dispatchRequest is what dispatch record asks for; Ack, if set, is the
// delivery acked with object as its follow-up in the same transaction.
type dispatchRequest struct {
	Object, Worker, Step, By string
	Ack                      string
	AckCheck                 stepCheck
	Evidence                 map[string]string
}

func recordDispatch(ctx context.Context, db *sql.DB, r dispatchRequest, now time.Time) (*Dispatch, error) {
	var d *Dispatch
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = recordDispatchConn(ctx, c, r.Object, r.Worker, r.Step, r.By, now); err != nil {
			return err
		}
		if r.Ack != "" {
			_, err = ackConn(ctx, c, r.Ack, r.Evidence, followUp{item: r.Object}, r.AckCheck, now)
		}
		return err
	})
	return d, err
}

// execQueryer is a database or a transaction's connection.
type execQueryer interface {
	queryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// stepDispatch moves dispatch id from one of from to status, noting outcome.
func stepDispatch(ctx context.Context, c execQueryer, id, status, outcome string, from []string, now time.Time) (*Dispatch, error) {
	d, err := getDispatch(ctx, c, id)
	if err != nil {
		return nil, err
	}
	ok := false
	for _, f := range from {
		ok = ok || d.Status == f
	}
	if !ok {
		return nil, errDispatch{"not_open", fmt.Sprintf("dispatch %s is %s", id, d.Status)}
	}
	d.Status, d.Outcome, d.Version, d.UpdatedAt = status, outcome, d.Version+1, ts(now)
	switch status {
	case dspSent:
		d.SentAt = ts(now)
	case dspFinished, dspInterrupted:
		d.EndedAt = ts(now)
	}
	_, err = c.ExecContext(ctx, `UPDATE dispatches SET status = ?, outcome = ?, version = ?, updated_at = ?, sent_at = ?,
		ended_at = ? WHERE id = ?`, d.Status, d.Outcome, d.Version, d.UpdatedAt, d.SentAt, d.EndedAt, id)
	return d, err
}

// sentDispatch is the owner confirming the worker got the step.
func sentDispatch(ctx context.Context, db *sql.DB, id, by string, now time.Time) (*Dispatch, error) {
	var d *Dispatch
	err := immediate(ctx, db, func(c *sql.Conn) error {
		cur, err := getDispatch(ctx, c, id)
		if err != nil {
			return err
		}
		if by != cur.Owner {
			return errDispatch{"not_allowed", fmt.Sprintf("only %s confirms dispatch %s, not %s", cur.Owner, id, by)}
		}
		d, err = stepDispatch(ctx, c, id, dspSent, "", []string{dspPreparing}, now)
		return err
	})
	return d, err
}

// Verdicts of dispatch verify.
const (
	verdictResend      = "resend"      // the worker is there but never got the step: resend it with the same id
	verdictInterrupted = "interrupted" // marked interrupted, may have run: check its output before a new step
	verdictWait        = "wait"        // the producer has not seen up to now yet
	verdictKnown       = "known"       // its events already moved it on: nothing to check
)

// verifyDispatch is a restarted owner checking preparing dispatch id
// (#196 T3). seenUntil is how far the producer that watches the worker has
// confirmed its events; alive is whether the worker exists. Until the
// producer has seen past this check, the answer is wait: gw does not know
// the producer's position, so the owner checks again later (the item's
// reminder brings it back). Then a living worker means resend; a gone one,
// interrupted (it may have run and stopped, so the owner checks its output
// before a new step).
func verifyDispatch(ctx context.Context, db *sql.DB, id, by string, seenUntil time.Time, alive bool, now time.Time) (*Dispatch, string, error) {
	var d *Dispatch
	verdict := ""
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDispatch(ctx, c, id); err != nil {
			return err
		}
		if by != d.Owner {
			return errDispatch{"not_allowed", fmt.Sprintf("only %s verifies dispatch %s, not %s", d.Owner, id, by)}
		}
		if d.Status != dspPreparing {
			verdict = verdictKnown
			return nil
		}
		if seenUntil.Before(now) {
			verdict = verdictWait
			_, err = c.ExecContext(ctx, `UPDATE dispatches SET outcome = 'waiting_for_producer', updated_at = ? WHERE id = ?`, ts(now), id)
			return err
		}
		if alive {
			verdict = verdictResend
			return nil
		}
		verdict = verdictInterrupted
		d, err = stepDispatch(ctx, c, id, dspInterrupted, "may_have_run", []string{dspPreparing}, now)
		return err
	})
	return d, verdict, err
}

// dispatchOfEvent applies an event with a dispatch id to its record: any
// event of the step marks it sent; dispatch_state done finishes it, gone
// interrupts it. Records already ended are left as they are (#196 T3: an
// external event is never refused for a missing row).
func dispatchOfEvent(ctx context.Context, c execQueryer, payload map[string]string, now time.Time) error {
	id := payload["dispatch"]
	if id == "" {
		return nil
	}
	d, err := getDispatch(ctx, c, id)
	if err != nil {
		var de errDispatch
		if errors.As(err, &de) {
			return nil
		}
		return err
	}
	switch payload["dispatch_state"] {
	case "done":
		_, err = stepDispatch(ctx, c, id, dspFinished, "", []string{dspPreparing, dspSent}, now)
	case "gone":
		_, err = stepDispatch(ctx, c, id, dspInterrupted, "worker_gone", []string{dspPreparing, dspSent}, now)
	default:
		if d.Status == dspPreparing {
			_, err = stepDispatch(ctx, c, id, dspSent, "", []string{dspPreparing}, now)
		}
	}
	var de errDispatch
	if errors.As(err, &de) {
		return nil
	}
	return err
}

// dispatchRoute is where an event with a dispatch id goes (#196 R2 rule 3):
// the owner of its step's item while that is open. A worker's own event of
// a closed item goes to the routes file's owner, and the item's last owner
// gets an fyi copy; a hint read off a source item is ignored then.
func dispatchRoute(ctx context.Context, q queryer, payload map[string]string) (owner, fyi string, err error) {
	id, hint := payload["dispatch"], false
	if id == "" {
		id, hint = payload["dispatch_hint"], true
	}
	if id == "" {
		return "", "", nil
	}
	var object string
	if err := q.QueryRowContext(ctx, `SELECT object FROM dispatches WHERE id = ?`, id).Scan(&object); errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	} else if err != nil {
		return "", "", err
	}
	o, open, err := objectOwner(ctx, q, object)
	if err != nil {
		var de errDispatch
		if errors.As(err, &de) {
			return "", "", nil
		}
		return "", "", err
	}
	switch {
	case open:
		return o, "", nil
	case hint:
		return "", "", nil
	}
	return "", o, nil
}

// endDispatches ends the active dispatches of object, which closed, as
// item_closed; later events of theirs go to its last owner as fyi.
func endDispatches(ctx context.Context, c *sql.Conn, object string, now time.Time) error {
	_, err := c.ExecContext(ctx, `UPDATE dispatches SET status = 'finished', outcome = 'item_closed', ended_at = ?,
		updated_at = ?, version = version + 1 WHERE object = ? AND status IN ('preparing', 'sent')`, ts(now), ts(now), object)
	return err
}

// listDispatches lists the dispatches of object, newest first; active keeps
// preparing and sent ones.
func listDispatches(ctx context.Context, db *sql.DB, object string, active bool) ([]*Dispatch, error) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM dispatches WHERE (? = '' OR object = ?)
		AND (? = 0 OR status IN ('preparing', 'sent')) ORDER BY created_at DESC, id`, object, object, active)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	list := []*Dispatch{}
	for _, id := range ids {
		d, err := getDispatch(ctx, db, id)
		if err != nil {
			return nil, err
		}
		list = append(list, d)
	}
	return list, nil
}

// moveDispatches puts the dispatches of item from on item into (a merge).
func moveDispatches(ctx context.Context, c *sql.Conn, from, into string, now time.Time) error {
	_, err := c.ExecContext(ctx, `UPDATE dispatches SET object = ?, updated_at = ?, version = version + 1 WHERE object = ?`, into, ts(now), from)
	return err
}
