package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/agent-in-the-shell/aits/internal/store"
	_ "modernc.org/sqlite" // the "sqlite" driver: pure Go, no cgo (P3)
)

// migrations are the schema, one step per user_version (P7): migrations[i]
// takes the database from version i to i+1. Steps are only ever appended.
var migrations = []string{
	// 1: events, one row per (kind, source_id); seen counts every put of it,
	// so seen-1 re-sends were deduplicated.
	`CREATE TABLE events (
		id          TEXT PRIMARY KEY,
		kind        TEXT NOT NULL,
		source_id   TEXT NOT NULL,
		payload     TEXT NOT NULL,
		put_at      TEXT NOT NULL,
		ingested_at TEXT NOT NULL,
		seen        INTEGER NOT NULL DEFAULT 1,
		UNIQUE (kind, source_id)
	) STRICT`,
	// 2: the route serve --routes gave each inbox.file event (#184); rule
	// is the 1-based rule that matched, 0 if none did.
	`CREATE TABLE event_routes (
		event_id  TEXT PRIMARY KEY REFERENCES events (id),
		route     TEXT NOT NULL,
		rule      INTEGER NOT NULL,
		ambiguous TEXT NOT NULL DEFAULT '',
		routed_at TEXT NOT NULL
	) STRICT`,
	// 3: one delivery per routed inbox.file event (#186): queued until a
	// consumer claims it (aits-gw wait) for a lease and acks it, or serve
	// sees its file handled (done), moved to another inbox (moved) or gone.
	`CREATE TABLE deliveries (
		id          TEXT PRIMARY KEY,
		event_id    TEXT NOT NULL UNIQUE REFERENCES events (id),
		route       TEXT NOT NULL,
		state       TEXT NOT NULL CHECK (state IN ('queued', 'claimed', 'acked')),
		requires    TEXT NOT NULL DEFAULT '{}',
		queued_at   TEXT NOT NULL,
		claimed_at  TEXT NOT NULL DEFAULT '',
		lease_until TEXT NOT NULL DEFAULT '',
		claims      INTEGER NOT NULL DEFAULT 0,
		released    TEXT NOT NULL DEFAULT '',
		acked_at    TEXT NOT NULL DEFAULT '',
		acked_how   TEXT NOT NULL DEFAULT '',
		evidence    TEXT NOT NULL DEFAULT '{}'
	) STRICT`,
	// 4: decisions waiting for the user (#188), kept here so they outlive
	// conversations and rewritten status files. JSON columns: options
	// [{"id","label"}], recommendation {"option","why"}, links
	// [{"label","url"}], answer {"option","text","by","via","at"}.
	`CREATE TABLE decisions (
		id             TEXT PRIMARY KEY,
		key            TEXT NOT NULL,
		owner          TEXT NOT NULL,
		raised_by      TEXT NOT NULL,
		question       TEXT NOT NULL,
		options        TEXT NOT NULL,
		recommendation TEXT NOT NULL,
		links          TEXT NOT NULL,
		executor       TEXT NOT NULL,
		supersedes     TEXT NOT NULL DEFAULT '',
		status         TEXT NOT NULL CHECK (status IN ('open', 'answered', 'withdrawn', 'expired')),
		created_at     TEXT NOT NULL,
		updated_at     TEXT NOT NULL,
		due_at         TEXT NOT NULL DEFAULT '',
		expires_at     TEXT NOT NULL DEFAULT '',
		answer         TEXT NOT NULL DEFAULT '{}',
		closed_reason  TEXT NOT NULL DEFAULT '',
		executed_at    TEXT NOT NULL DEFAULT '',
		result         TEXT NOT NULL DEFAULT ''
	) STRICT`,
	// 5: one open decision per (owner, key).
	`CREATE UNIQUE INDEX decisions_open_key ON decisions (owner, key) WHERE status = 'open'`,
	// 6: every change to a decision, appended and never edited.
	`CREATE TABLE decision_history (
		decision_id TEXT NOT NULL REFERENCES decisions (id),
		at          TEXT NOT NULL,
		by          TEXT NOT NULL,
		change      TEXT NOT NULL
	) STRICT`,
	// 7: why an event has no route (#190): "undeclared" when a version 2
	// routes file does not declare its kind; such an event is routed once
	// a routes file declares it.
	`ALTER TABLE event_routes ADD COLUMN note TEXT NOT NULL DEFAULT ''`,
	// 8–12: deliveries per (event, route) with a role (#197): one owner
	// delivery per event, which is claimed and acked, and fyi copies for
	// other routes, which are read when handed out (unread → read). version
	// counts the accepted writes, token is the claim's, urgent is from the
	// rule, and follow_up is what an owner's ack said comes next:
	// {"item":ID} or {"none":REASON}. The table is rebuilt because event_id
	// is no longer unique.
	`CREATE TABLE deliveries_v2 (
		id          TEXT PRIMARY KEY,
		event_id    TEXT NOT NULL REFERENCES events (id),
		route       TEXT NOT NULL,
		role        TEXT NOT NULL DEFAULT 'owner' CHECK (role IN ('owner', 'fyi')),
		state       TEXT NOT NULL CHECK (state IN ('queued', 'claimed', 'acked', 'unread', 'read')),
		urgent      INTEGER NOT NULL DEFAULT 0,
		version     INTEGER NOT NULL DEFAULT 1,
		token       TEXT NOT NULL DEFAULT '',
		requires    TEXT NOT NULL DEFAULT '{}',
		queued_at   TEXT NOT NULL,
		claimed_at  TEXT NOT NULL DEFAULT '',
		lease_until TEXT NOT NULL DEFAULT '',
		claims      INTEGER NOT NULL DEFAULT 0,
		released    TEXT NOT NULL DEFAULT '',
		acked_at    TEXT NOT NULL DEFAULT '',
		acked_how   TEXT NOT NULL DEFAULT '',
		evidence    TEXT NOT NULL DEFAULT '{}',
		follow_up   TEXT NOT NULL DEFAULT '{}',
		UNIQUE (event_id, route)
	) STRICT`,
	`INSERT INTO deliveries_v2 (id, event_id, route, state, requires, queued_at, claimed_at, lease_until,
		claims, released, acked_at, acked_how, evidence, follow_up)
		SELECT id, event_id, route, state, requires, queued_at, claimed_at, lease_until, claims, released,
		acked_at, acked_how, evidence, CASE WHEN state = 'acked' THEN '{"none":"migrated"}' ELSE '{}' END
		FROM deliveries`,
	`DROP TABLE deliveries`,
	`ALTER TABLE deliveries_v2 RENAME TO deliveries`,
	`CREATE INDEX deliveries_route_state ON deliveries (route, state, queued_at)`,
	// 13–15: task items (#199): work that outlives agents, with its owner
	// route, opener, followers (JSON array of routes), due time, related
	// event ids (JSON array) and result; one open item per (owner, key).
	`CREATE TABLE items (
		id          TEXT PRIMARY KEY,
		key         TEXT NOT NULL,
		title       TEXT NOT NULL,
		owner       TEXT NOT NULL,
		opener      TEXT NOT NULL,
		followers   TEXT NOT NULL DEFAULT '[]',
		status      TEXT NOT NULL CHECK (status IN ('open', 'done', 'rejected', 'failed', 'withdrawn', 'merged')),
		version     INTEGER NOT NULL DEFAULT 1,
		due_at      TEXT NOT NULL,
		remind_at   TEXT NOT NULL DEFAULT '',
		extensions  INTEGER NOT NULL DEFAULT 0,
		related     TEXT NOT NULL DEFAULT '[]',
		result      TEXT NOT NULL DEFAULT '',
		merged_into TEXT NOT NULL DEFAULT '',
		to_relay    INTEGER NOT NULL DEFAULT 0,
		created_at  TEXT NOT NULL,
		updated_at  TEXT NOT NULL,
		closed_at   TEXT NOT NULL DEFAULT '',
		closed_by   TEXT NOT NULL DEFAULT ''
	) STRICT`,
	`CREATE UNIQUE INDEX items_open_key ON items (owner, key) WHERE status = 'open'`,
	`CREATE TABLE item_history (
		item_id TEXT NOT NULL REFERENCES items (id),
		at      TEXT NOT NULL,
		by      TEXT NOT NULL,
		change  TEXT NOT NULL
	) STRICT`,
	// 16–20: failure handling and forwarding (#198): failures counts
	// releases and lapsed leases, cooldown_until holds a released delivery
	// back, hops lists the routes that owned it, handover names the route a
	// held delivery goes to once its holder is done (#196 §5), and
	// anomaly_item is the super-agent item opened when it failed too often
	// (state anomaly). Rebuilt for the new state.
	`CREATE TABLE deliveries_v3 (
		id             TEXT PRIMARY KEY,
		event_id       TEXT NOT NULL REFERENCES events (id),
		route          TEXT NOT NULL,
		role           TEXT NOT NULL DEFAULT 'owner' CHECK (role IN ('owner', 'fyi')),
		state          TEXT NOT NULL CHECK (state IN ('queued', 'claimed', 'acked', 'unread', 'read', 'anomaly')),
		urgent         INTEGER NOT NULL DEFAULT 0,
		version        INTEGER NOT NULL DEFAULT 1,
		token          TEXT NOT NULL DEFAULT '',
		requires       TEXT NOT NULL DEFAULT '{}',
		queued_at      TEXT NOT NULL,
		claimed_at     TEXT NOT NULL DEFAULT '',
		lease_until    TEXT NOT NULL DEFAULT '',
		claims         INTEGER NOT NULL DEFAULT 0,
		released       TEXT NOT NULL DEFAULT '',
		acked_at       TEXT NOT NULL DEFAULT '',
		acked_how      TEXT NOT NULL DEFAULT '',
		evidence       TEXT NOT NULL DEFAULT '{}',
		follow_up      TEXT NOT NULL DEFAULT '{}',
		failures       INTEGER NOT NULL DEFAULT 0,
		cooldown_until TEXT NOT NULL DEFAULT '',
		hops           TEXT NOT NULL DEFAULT '[]',
		handover       TEXT NOT NULL DEFAULT '',
		anomaly_item   TEXT NOT NULL DEFAULT '',
		UNIQUE (event_id, route)
	) STRICT`,
	`INSERT INTO deliveries_v3 (id, event_id, route, role, state, urgent, version, token, requires, queued_at,
		claimed_at, lease_until, claims, released, acked_at, acked_how, evidence, follow_up, hops)
		SELECT id, event_id, route, role, state, urgent, version, token, requires, queued_at, claimed_at,
		lease_until, claims, released, acked_at, acked_how, evidence, follow_up,
		CASE role WHEN 'owner' THEN json_array(route) ELSE '[]' END FROM deliveries`,
	`DROP TABLE deliveries`,
	`ALTER TABLE deliveries_v3 RENAME TO deliveries`,
	`CREATE INDEX deliveries_route_state ON deliveries (route, state, queued_at)`,
	// 21–26: decisions as asks (#200): untold until the super-agent told
	// the user, then told, answered (answer_seq counts the answers),
	// executing, and closed as executed, declined, withdrawn or expired.
	// item is the task item a decision belongs to; to_relay flags a closed
	// one whose result the super-agent still has to tell the user. Open
	// decisions become told (they were listed for the user already),
	// answered ones executed if they were.
	`CREATE TABLE decisions_v2 (
		id             TEXT PRIMARY KEY,
		key            TEXT NOT NULL,
		owner          TEXT NOT NULL,
		raised_by      TEXT NOT NULL,
		question       TEXT NOT NULL,
		options        TEXT NOT NULL,
		recommendation TEXT NOT NULL,
		links          TEXT NOT NULL,
		executor       TEXT NOT NULL,
		supersedes     TEXT NOT NULL DEFAULT '',
		status         TEXT NOT NULL CHECK (status IN ('untold', 'told', 'answered', 'executing',
			'executed', 'declined', 'withdrawn', 'expired')),
		created_at     TEXT NOT NULL,
		updated_at     TEXT NOT NULL,
		due_at         TEXT NOT NULL DEFAULT '',
		expires_at     TEXT NOT NULL DEFAULT '',
		answer         TEXT NOT NULL DEFAULT '{}',
		closed_reason  TEXT NOT NULL DEFAULT '',
		executed_at    TEXT NOT NULL DEFAULT '',
		result         TEXT NOT NULL DEFAULT '',
		version        INTEGER NOT NULL DEFAULT 1,
		answer_seq     INTEGER NOT NULL DEFAULT 0,
		told_at        TEXT NOT NULL DEFAULT '',
		item           TEXT NOT NULL DEFAULT '',
		extensions     INTEGER NOT NULL DEFAULT 0,
		urgent         INTEGER NOT NULL DEFAULT 0
	) STRICT`,
	`INSERT INTO decisions_v2 (id, key, owner, raised_by, question, options, recommendation, links, executor,
		supersedes, status, created_at, updated_at, due_at, expires_at, answer, closed_reason, executed_at, result,
		answer_seq, told_at)
		SELECT id, key, owner, raised_by, question, options, recommendation, links, executor, supersedes,
		CASE WHEN status = 'open' THEN 'told' WHEN status = 'answered' AND executed_at != '' THEN 'executed' ELSE status END,
		created_at, updated_at, due_at, expires_at, answer, closed_reason, executed_at, result,
		CASE WHEN answer != '{}' THEN 1 ELSE 0 END, created_at FROM decisions`,
	`DROP INDEX decisions_open_key`,
	`DROP TABLE decisions`,
	`ALTER TABLE decisions_v2 RENAME TO decisions`,
	`CREATE UNIQUE INDEX decisions_open_key ON decisions (owner, key)
		WHERE status IN ('untold', 'told', 'answered', 'executing')`,
	// 27–28: dispatch records (#201): one per step a worker is told to do,
	// on a task item or a decision (object). outcome notes how it ended:
	// superseded, may_have_run, item_closed.
	`CREATE TABLE dispatches (
		id         TEXT PRIMARY KEY,
		object     TEXT NOT NULL,
		worker     TEXT NOT NULL,
		step       TEXT NOT NULL DEFAULT '',
		status     TEXT NOT NULL CHECK (status IN ('preparing', 'sent', 'finished', 'interrupted')),
		outcome    TEXT NOT NULL DEFAULT '',
		version    INTEGER NOT NULL DEFAULT 1,
		created_by TEXT NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		sent_at    TEXT NOT NULL DEFAULT '',
		ended_at   TEXT NOT NULL DEFAULT ''
	) STRICT`,
	`CREATE INDEX dispatches_object ON dispatches (object, status)`,
	// 29–30: item links (#206): a task item tied to a source item we
	// created, such as a PR, named as events name it in "source_item". At
	// most one active link per source item; a link ends with its item.
	`CREATE TABLE links (
		id         TEXT PRIMARY KEY,
		item       TEXT NOT NULL,
		source     TEXT NOT NULL,
		status     TEXT NOT NULL CHECK (status IN ('active', 'ended')),
		created_by TEXT NOT NULL,
		created_at TEXT NOT NULL,
		ended_at   TEXT NOT NULL DEFAULT '',
		ended_why  TEXT NOT NULL DEFAULT ''
	) STRICT`,
	`CREATE UNIQUE INDEX links_active_source ON links (source) WHERE status = 'active'`,
	// 31–33: escalations (#202): one per object and reason while the
	// reason holds (an item overdue, a decision untold too long, a delivery
	// queued too long). tier is the route told last, or "health" for the
	// health monitor; version is the object's when it started, so any
	// change of the object resolves it. gw_meta keeps serve's last tick, to
	// pause escalation clocks while serve was down.
	`CREATE TABLE escalations (
		id          TEXT PRIMARY KEY,
		object      TEXT NOT NULL,
		reason      TEXT NOT NULL,
		tiers       TEXT NOT NULL,
		tier        INTEGER NOT NULL DEFAULT 0,
		version     INTEGER NOT NULL,
		started_at  TEXT NOT NULL,
		next_at     TEXT NOT NULL,
		repeats     INTEGER NOT NULL DEFAULT 0,
		resolved_at TEXT NOT NULL DEFAULT ''
	) STRICT`,
	`CREATE UNIQUE INDEX escalations_active ON escalations (object, reason) WHERE resolved_at = ''`,
	`CREATE TABLE gw_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT`,
}

// openDB opens dir/gw.db, creating it 0600 (P7), and migrates it to the
// current schema. A database newer than this binary is refused.
func openDB(ctx context.Context, dir string) (*sql.DB, error) {
	path := filepath.Join(dir, "gw.db")
	if err := store.Touch(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// errSchemaTooNew means the database was written by a newer aits-gw.
type errSchemaTooNew struct{ have, know int }

func (e errSchemaTooNew) Error() string {
	return fmt.Sprintf("gw.db has schema version %d; this aits-gw knows up to %d", e.have, e.know)
}

// migrate applies the steps the database lacks in one transaction, which
// takes the write lock first, so two processes never apply the same step.
func migrate(ctx context.Context, db *sql.DB) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	var have int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&have); err != nil {
		return err
	}
	if have > len(migrations) {
		return errSchemaTooNew{have, len(migrations)}
	}
	for v := have; v < len(migrations); v++ {
		if _, err := conn.ExecContext(ctx, migrations[v]); err != nil {
			return fmt.Errorf("schema step %d: %w", v+1, err)
		}
	}
	if have < len(migrations) {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

// record stores e, ingested at now. A put of an id already recorded (a spool
// file read twice) changes nothing; another put of a recorded (kind,
// source_id) only counts as seen once more.
func record(ctx context.Context, db *sql.DB, e *Event, now string) error {
	payload, err := json.Marshal(e.Payload)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO events (id, kind, source_id, payload, put_at, ingested_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO NOTHING
		ON CONFLICT (kind, source_id) DO UPDATE SET seen = seen + 1`,
		e.ID, e.Kind, e.SourceID, string(payload), e.PutAt, now)
	return err
}
