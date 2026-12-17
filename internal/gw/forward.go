package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Failure handling and forwarding (#198, #196 T1). A delivery that keeps
// coming back (released, or its lease lapsed) is counted; past
// maxFailures it stops being handed out (state anomaly) and gw opens a
// super-agent item to resolve it. A delivery sent to the wrong route is
// forwarded: its holder closes its copy and the target's copy becomes the
// owner, upgraded from an fyi copy or reopened if it was closed. A
// delivery may also carry a handover: the route it goes to once its holder
// is done with it (an item moved, or a link made after it was claimed).

const (
	// maxFailures is how many releases and lapsed leases a delivery takes
	// before it moves to anomaly.
	maxFailures = 5
	// releaseCooldown holds a released delivery back, so a consumer that
	// cannot handle it does not take it again at once.
	releaseCooldown = 30 * time.Second
	// maxHops bounds the routes an event's owner delivery passes through:
	// past it, a forward goes to the super-agent, which may forward once
	// more to a route that never held it.
	maxHops = 3
)

// forwardConn makes to the owner of d's event, inside c's transaction: d
// is closed as forwarded, and to's copy becomes a queued owner delivery
// (an fyi copy is upgraded, a closed copy reopened). It refuses when to
// already has an open owner delivery. hops, failures, requires, urgency
// and a handover go with it.
func forwardConn(ctx context.Context, c *sql.Conn, d *delivery, to, by, reason string, now time.Time) (*delivery, error) {
	var target *delivery
	row := c.QueryRowContext(ctx, `SELECT `+deliveryColumns+` FROM deliveries d JOIN events e ON e.id = d.event_id
		WHERE d.event_id = ? AND d.route = ?`, d.EventID, to)
	t, err := scanDelivery(row, false)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		target = t
	}
	if target != nil && target.Role == roleOwner && target.State != "acked" {
		return nil, errDelivery{"already_owned", fmt.Sprintf("%s already has an open owner delivery of this event, %s", to, target.ID)}
	}
	hops := append(slices.Clone(d.Hops), to)
	handover := d.Handover
	if handover == to {
		handover = ""
	}
	req, _ := json.Marshal(d.Requires)
	if target == nil {
		_, err = c.ExecContext(ctx, `INSERT INTO deliveries (id, event_id, route, role, state, urgent, requires, queued_at,
			failures, hops, handover) VALUES (?, ?, ?, 'owner', 'queued', ?, ?, ?, ?, ?, ?)`,
			"d-"+d.EventID+"-"+to, d.EventID, to, d.Urgent, string(req), ts(now), d.Failures, jsonString(hops), handover)
	} else {
		_, err = c.ExecContext(ctx, `UPDATE deliveries SET role = 'owner', state = 'queued', urgent = ?, requires = ?,
			queued_at = ?, claimed_at = '', lease_until = '', token = '', acked_at = '', acked_how = '',
			follow_up = '{}', failures = ?, cooldown_until = '', hops = ?, handover = ?, anomaly_item = '',
			version = version + 1 WHERE id = ?`,
			d.Urgent, string(req), ts(now), d.Failures, jsonString(hops), handover, target.ID)
	}
	if err != nil {
		return nil, err
	}
	d.Version++
	d.State, d.AckedAt, d.AckedHow, d.LeaseUntil, d.Token = "acked", ts(now), "forwarded", "", ""
	d.FollowUp = map[string]string{"forwarded": to, "by": by, "reason": reason}
	_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'acked', acked_at = ?, acked_how = 'forwarded',
		follow_up = ?, lease_until = '', token = '', handover = '', version = ? WHERE id = ?`,
		d.AckedAt, jsonString(d.FollowUp), d.Version, d.ID)
	if err != nil {
		return nil, err
	}
	return getDelivery(ctx, c, func() string {
		if target != nil {
			return target.ID
		}
		return "d-" + d.EventID + "-" + to
	}())
}

// hopTarget applies the hop limit to a forward of d by its holder to to:
// a route never owns an event twice, except the super-agent; at the limit
// the forward goes to the super-agent, which may forward once more.
func hopTarget(d *delivery, to string) (string, error) {
	if to == d.Route {
		return "", errDelivery{"invalid_input", fmt.Sprintf("delivery %s is already %s's", d.ID, to)}
	}
	if to != superAgent && slices.Contains(d.Hops, to) {
		return "", errDelivery{"already_held", fmt.Sprintf("%s already held this event (hops %s); forward it to a route that has not", to, strings.Join(d.Hops, " → "))}
	}
	if len(d.Hops) < maxHops {
		return to, nil
	}
	if d.Route != superAgent {
		return superAgent, nil
	}
	// The super-agent's one more forward: refused once it forwarded this
	// event before (a route follows it in hops).
	for i, h := range d.Hops[:len(d.Hops)-1] {
		if h == superAgent && d.Hops[i+1] != superAgent {
			return "", errDelivery{"hop_limit", fmt.Sprintf("delivery %s passed %s and the super-agent forwarded it once already; close it with a follow-up instead", d.ID, strings.Join(d.Hops, " → "))}
		}
	}
	return to, nil
}

// forward is the forward command: the holder of claimed delivery id hands
// it to to.
func forward(ctx context.Context, db *sql.DB, id, to, reason string, k stepCheck, now time.Time) (from, target *delivery, err error) {
	if why := validName(to); why != "" {
		return nil, nil, errDelivery{"invalid_input", fmt.Sprintf("--to %q %s", to, why)}
	}
	if strings.TrimSpace(reason) == "" {
		return nil, nil, errDelivery{"invalid_input", "forward needs --reason"}
	}
	err = immediate(ctx, db, func(c *sql.Conn) error {
		d, err := getDelivery(ctx, c, id)
		if err != nil {
			return err
		}
		if d.Role != roleOwner || d.State != "claimed" {
			return errDelivery{"not_claimed", fmt.Sprintf("delivery %s is %s %s; claim it before forwarding it", id, d.Role, d.State)}
		}
		if err := k.verify(d, now); err != nil {
			return err
		}
		dest, err := hopTarget(d, to)
		if err != nil {
			return err
		}
		if target, err = forwardConn(ctx, c, d, dest, d.Route, reason, now); err != nil {
			return err
		}
		from = d
		return nil
	})
	return from, target, err
}

// failConn counts one failure of owner delivery d, which is going back to
// its queue: past maxFailures it moves to anomaly instead, and a handover
// sends it on to its new owner.
func failConn(ctx context.Context, c *sql.Conn, d *delivery, cooldown time.Duration, why string, now time.Time) error {
	d.Failures++
	if d.Handover != "" {
		_, err := forwardConn(ctx, c, d, d.Handover, "gw", "handover: "+why, now)
		return err
	}
	if d.Failures > maxFailures {
		return anomalyConn(ctx, c, d, now)
	}
	d.Version++
	d.State, d.LeaseUntil, d.Token = "queued", "", ""
	if cooldown > 0 {
		d.Cooldown = ts(now.Add(cooldown))
	}
	_, err := c.ExecContext(ctx, `UPDATE deliveries SET state = 'queued', lease_until = '', token = '', failures = ?,
		cooldown_until = ?, released = ?, version = ? WHERE id = ?`, d.Failures, d.Cooldown, d.Released, d.Version, d.ID)
	return err
}

// anomalyConn stops handing out d and, unless its event is gw's own,
// opens (or retrieves) a super-agent item to resolve it.
func anomalyConn(ctx context.Context, c *sql.Conn, d *delivery, now time.Time) error {
	d.Version++
	d.State, d.LeaseUntil, d.Token = "anomaly", "", ""
	var kind, source string
	if err := c.QueryRowContext(ctx, `SELECT kind, source_id FROM events WHERE id = ?`, d.EventID).Scan(&kind, &source); err != nil {
		return err
	}
	if !internalKind(kind) {
		it, _, err := openItemConn(ctx, c, openItemRequest{Owner: superAgent, Key: "task:resolve:" + d.ID,
			Title: fmt.Sprintf("Delivery %s of %s %s to %s failed %d times", d.ID, kind, source, d.Route, d.Failures),
			By:    gwOpener, Due: now.Add(24 * time.Hour), Events: []string{d.EventID}}, now)
		if err != nil {
			return err
		}
		d.Anomaly = it.ID
	}
	_, err := c.ExecContext(ctx, `UPDATE deliveries SET state = 'anomaly', lease_until = '', token = '', failures = ?,
		released = ?, anomaly_item = ?, version = ? WHERE id = ?`, d.Failures, d.Released, d.Anomaly, d.Version, d.ID)
	return err
}

// handoverOnAck gives d's handover route its due once d's holder acked it
// (#196 §5): an fyi copy pointing at the follow-up item, or the owner
// delivery itself when nothing follows up.
func handoverOnAck(ctx context.Context, c *sql.Conn, d *delivery, now time.Time) error {
	to := d.Handover
	if to == "" {
		return nil
	}
	if _, err := c.ExecContext(ctx, `UPDATE deliveries SET handover = '' WHERE id = ?`, d.ID); err != nil {
		return err
	}
	if d.FollowUp["item"] != "" {
		_, err := c.ExecContext(ctx, `INSERT INTO deliveries (id, event_id, route, role, state, queued_at, follow_up)
			VALUES (?, ?, ?, 'fyi', 'unread', ?, ?) ON CONFLICT DO NOTHING`,
			"f-"+d.EventID+"-"+to, d.EventID, to, ts(now), jsonString(map[string]string{"item": d.FollowUp["item"]}))
		return err
	}
	_, err := forwardConn(ctx, c, &delivery{ID: d.ID, EventID: d.EventID, Route: d.Route, Requires: d.Requires,
		Urgent: d.Urgent, Hops: d.Hops, Version: d.Version, FollowUp: d.FollowUp}, to, "gw", "handover after ack", now)
	if err != nil {
		return err
	}
	// forwardConn closed d as forwarded; d was acked by its holder, so keep
	// that record.
	_, err = c.ExecContext(ctx, `UPDATE deliveries SET acked_how = 'ack', follow_up = ? WHERE id = ?`, jsonString(d.FollowUp), d.ID)
	return err
}

// resolveAnomaly is the super-agent's way out of anomaly for delivery id: put it
// back in its queue, forward it, or close it with a follow-up.
func resolveAnomaly(ctx context.Context, db *sql.DB, id, by, how, to, reason string, follow followUp, now time.Time) (*delivery, error) {
	if by != superAgent {
		return nil, errDelivery{"not_allowed", fmt.Sprintf("only %s resolves anomalies, not %s", superAgent, by)}
	}
	var d *delivery
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDelivery(ctx, c, id); err != nil {
			return err
		}
		if d.State != "anomaly" {
			return errDelivery{"not_anomaly", fmt.Sprintf("delivery %s is %s, not in anomaly", id, d.State)}
		}
		switch how {
		case "requeue":
			d.Version++
			d.State, d.Failures, d.Cooldown = "queued", 0, ""
			_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'queued', failures = 0, cooldown_until = '',
				version = ? WHERE id = ?`, d.Version, id)
			return err
		case "forward":
			if why := validName(to); why != "" {
				return errDelivery{"invalid_input", fmt.Sprintf("--to %q %s", to, why)}
			}
			d.Failures = 0
			d, err = forwardConn(ctx, c, d, to, by, reason, now)
			return err
		default:
			d.Version++
			d.FollowUp = follow.value()
			d.State, d.AckedAt, d.AckedHow = "acked", ts(now), "resolved"
			_, err = c.ExecContext(ctx, `UPDATE deliveries SET state = 'acked', acked_at = ?, acked_how = 'resolved',
				follow_up = ?, version = ? WHERE id = ?`, d.AckedAt, jsonString(d.FollowUp), d.Version, id)
			return err
		}
	})
	return d, err
}

// anomalyHolds reports the delivery still in anomaly that item id was
// opened to resolve, if any: until it is resolved, the item stays open.
func anomalyHolds(ctx context.Context, c *sql.Conn, id string) error {
	var d string
	err := c.QueryRowContext(ctx, `SELECT id FROM deliveries WHERE anomaly_item = ? AND state = 'anomaly' LIMIT 1`, id).Scan(&d)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return errItem{"not_allowed", fmt.Sprintf("item %s waits for delivery %s, still in anomaly: resolve it first (aits-gw resolve)", id, d)}
}

// moveRelated sends the open owner deliveries of it's related events that
// belonged to from on to it's owner: queued ones at once, held ones (or
// in anomaly) once their holder is done (#199 transfer, #196 T2).
func moveRelated(ctx context.Context, c *sql.Conn, it *Item, from string, now time.Time) error {
	for _, ev := range it.Related {
		row := c.QueryRowContext(ctx, `SELECT `+deliveryColumns+` FROM deliveries d JOIN events e ON e.id = d.event_id
			WHERE d.event_id = ? AND d.route = ? AND d.role = 'owner' AND d.state IN ('queued', 'claimed', 'anomaly')`, ev, from)
		d, err := scanDelivery(row, false)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if d.State == "queued" {
			if _, err := forwardConn(ctx, c, d, it.Owner, "gw", "item "+it.ID+" moved", now); err != nil && !isCode(err, "already_owned") {
				return err
			}
			continue
		}
		if _, err := c.ExecContext(ctx, `UPDATE deliveries SET handover = ?, version = version + 1 WHERE id = ?`, it.Owner, d.ID); err != nil {
			return err
		}
	}
	return nil
}

func isCode(err error, code string) bool {
	var de errDelivery
	return errors.As(err, &de) && de.code == code
}
