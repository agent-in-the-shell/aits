package gw

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Internal events (#196 T6) are events gw puts itself, about its own
// objects: an item was assigned, a result is in, and so on. They never go
// through a routes file: each has a fixed recipient, queued as an owner
// delivery or an fyi copy in the same transaction as the change that put
// it. Their source id names the object, its version and the recipient, so
// putting one twice (a retried write) records it once.

// superAgent is the route of the super-agent, which takes what concerns
// the user (#196 R4) and what nobody else owns.
const superAgent = "super-agent"

// internalPrefixes are the kinds gw puts itself; a routes file never routes
// or declares them.
var internalPrefixes = []string{decisionKind, itemKind, escalationKind, "producer."}

func internalKind(kind string) bool {
	for _, p := range internalPrefixes {
		if strings.HasPrefix(kind, p) {
			return true
		}
	}
	return false
}

// putInternal records internal event kind about object at version for
// route, and queues it as role, inside c's transaction. A second put of the
// same kind, object, version and route changes nothing.
func putInternal(ctx context.Context, c execQueryer, kind, object string, version int, route, role string, payload map[string]string, now time.Time) error {
	return putInternalUrgent(ctx, c, kind, object, version, route, role, payload, false, now)
}

// putInternalUrgent is putInternal with the delivery marked urgent.
func putInternalUrgent(ctx context.Context, c execQueryer, kind, object string, version int, route, role string, payload map[string]string, urgent bool, now time.Time) error {
	return putInternalSource(ctx, c, kind, object+"@"+strconv.Itoa(version)+">"+route, route, role, payload, urgent, now)
}

// putInternalSource is putInternal with the event's source id given:
// putting one with the same kind and source again changes nothing.
func putInternalSource(ctx context.Context, c execQueryer, kind, source, route, role string, payload map[string]string, urgent bool, now time.Time) error {
	id := newID(now)
	raw, _ := json.Marshal(payload) // cannot fail: strings only
	at := now.UTC().Format(time.RFC3339Nano)
	res, err := c.ExecContext(ctx, `INSERT INTO events (id, kind, source_id, payload, put_at, ingested_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, id, kind, source, string(raw), at, at)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	did, state := "d-"+id, "queued"
	if role == roleFYI {
		did, state = "f-"+id+"-"+route, "unread"
	}
	hops := "[]"
	if role == roleOwner {
		hops = jsonString([]string{route})
	}
	_, err = c.ExecContext(ctx, `INSERT INTO deliveries (id, event_id, route, role, state, queued_at, hops, urgent)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, did, id, route, role, state, ts(now), hops, urgent && role == roleOwner)
	return err
}
