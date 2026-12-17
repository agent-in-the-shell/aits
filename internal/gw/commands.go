package gw

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/agent-in-the-shell/aits/internal/cli"
)

// Root returns the aits-gw command tree. It shares the aits grammar (P4) and
// output rules (P5) through package cli.
func Root() *cli.Command {
	return cli.NewRoot("aits-gw", "Record events for agents and scripts, route them and queue them for consumers to claim; aits-gw runs nothing.",
		&cli.Command{Name: "event", Summary: "Put and list events.", Children: []*cli.Command{eventPut(), eventList()}},
		&cli.Command{Name: "inbox", Summary: "Compare a file inbox with its events.", Children: []*cli.Command{inboxCheck()}},
		&cli.Command{Name: "route", Summary: "Compare the routes of inbox events with where their files went.", Children: []*cli.Command{routeCheckCommand()}},
		serveCommand(), statusCommand(), digestCommand(), healthCommand(), waitCommand(), ackCommand(), releaseCommand(), forwardCommand(), resolveCommand(), queueCommand(), decisionGroup(), itemGroup(), dispatchGroup(), linkGroup())
}

// storeError reports a failure to reach the gateway's files.
func storeError(err error) error { return cli.Failure("store", "%v", err) }

func eventPut() *cli.Command {
	return &cli.Command{
		Name:    "put",
		Args:    "KIND [KEY=VALUE...]",
		Summary: "Spool one event; aits-gw serve need not be running.",
		Details: `KIND and each KEY hold only lowercase letters, digits, '.', '_' and '-',
starting with a letter or digit, up to 128 bytes. --source-id names the
event at its source: serve records each (KIND, --source-id) once and counts
a later put of the same pair as a duplicate. VALUEs are strings; a KEY is
given once. The event, encoded, is at most 64 KiB.

The event is written to $AITS_HOME/gw/spool (default
~/.local/share/aits/gw/spool) through a temporary file and a rename, so
put succeeds whether or not serve is running.

Output: the event id; with --json
{"status":"spooled","id":"…","kind":"…","source_id":"…"}.

Exit codes:
  0  Spooled.
  1  The spool could not be written.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			source := fs.String("source-id", "", "The event's `ID` at its source; required. Deduplicates re-sends.")
			return func(_ context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) == 0 {
					return 0, cli.UsageError("invalid_input", "event put needs a KIND")
				}
				if *source == "" {
					return 0, cli.UsageError("invalid_input", "event put needs --source-id")
				}
				now := time.Now()
				e := &Event{ID: newID(now), Kind: args[0], SourceID: *source, Payload: map[string]string{}, PutAt: now.UTC().Format(time.RFC3339Nano)}
				for _, kv := range args[1:] {
					k, v, ok := strings.Cut(kv, "=")
					if !ok {
						return 0, cli.UsageError("invalid_input", "argument %q is not KEY=VALUE", kv)
					}
					if _, dup := e.Payload[k]; dup {
						return 0, cli.UsageError("invalid_input", "payload key %q is given more than once", k)
					}
					e.Payload[k] = v
				}
				if err := e.check(); err != nil {
					return 0, cli.UsageError("invalid_input", "%v", err)
				}
				p, err := resolve(env.Environ)
				if err != nil {
					return 0, storeError(err)
				}
				if err := put(p, e); errors.Is(err, errTooLarge) {
					return 0, cli.UsageError("invalid_input", "%v", err)
				} else if err != nil {
					return 0, storeError(err)
				}
				if env.JSON {
					cli.WriteJSON(env.Stdout, map[string]string{"status": "spooled", "id": e.ID, "kind": e.Kind, "source_id": e.SourceID})
				} else {
					fmt.Fprintln(env.Stdout, e.ID)
				}
				return 0, nil
			}
		},
	}
}

func serveCommand() *cli.Command {
	return &cli.Command{
		Name:    "serve",
		Summary: "Record spooled events in the database until stopped.",
		Details: `serve runs in the foreground and never detaches; run it under a supervisor
such as launchd or systemd. It reads the spool every 0.5s, records each event
in $AITS_HOME/gw/gw.db (SQLite) and removes its spool file. An event whose
(KIND, --source-id) is already recorded is counted as a duplicate, not
recorded again. A spool file that is not an event is moved to
spool/rejected and reported on stderr; serve keeps going. Only one serve
runs at a time: a serve that finds the lock taken tries again for 2s, since
status takes it for an instant to see whether serve is running, and then
exits with already_serving.

With --inbox DIR, each poll also walks DIR and its subdirectories, which
another program owns, and copies each regular file whose name does not start
with "." into an event, once its mtime is 2s old:
  kind       inbox.file
  source_id  DIR/NAME: the absolute DIR and the file's name, so a file the
             other program moves into a subdirectory (such as done/) stays
             one event
  payload    name; inbox, the absolute DIR; dir, the subdirectory of DIR it
             was first seen in ("." for DIR itself); size; content, the
             bytes if valid UTF-8 and at most 32 KiB, else content_omitted:
             too_large or not_utf8
  put_at     the file's mtime
--inbox may be given more than once, for several programs' inboxes. Each
DIR's files are their own events: the same name in two DIRs, such as one
message sent to two programs, is two events, and a file one program moves
into another's DIR is an event in each. A DIR given twice, or inside another
DIR, is invalid_input.

Events recorded before source ids held the DIR (bare NAME) are rewritten to
DIR/NAME when serve starts with --inbox: DIR is the inbox in their payload,
else the first --inbox. gw.db is first copied to
$AITS_HOME/gw/gw.db.before-inbox-ids, unless that file exists; serve reports
how many it rewrote on stderr. Rewritten events are not touched again.
serve only reads each DIR: it never creates, moves, rewrites, removes or
changes the mode of anything there. Each name is copied once; a restart does
not copy recorded names again. A file that cannot be copied (a symlink, an unreadable
file) is reported once on stderr and skipped.

With --routes FILE, each poll also records the route of every inbox.file
event that has none, and with a version 2 FILE of every event of a kind it
declares, as FILE's rules give it (see "aits-gw route check --help" for the
file; an event of a kind a version 2 FILE does not declare gets no route
and no delivery, and status counts it as undeclared), and queues the event as one delivery to that route,
for a consumer to claim with "aits-gw wait" (#186). serve also acks each
open delivery whose file the inbox's consumer filed under FILE's done_dir
(done), moved to another --inbox (moved; that copy is a delivery of its
own) or removed (gone). Nothing is run, and no inbox is changed. A route
once recorded is kept when FILE changes. serve reads FILE again when its mtime or
size changes; a FILE it cannot use at start is invalid_input, and later
keeps the rules read before, reported once on stderr.

Each poll also turns time into internal events (#202): an item whose
--remind time came gets an item.reminder delivery to its owner, once; and
while a reason holds it escalates: an item past its due time ("overdue"),
a decision untold for --timer untold (default 26h) ("untold"), an answered
or executing decision past its expiry ("not_closed"), an owner delivery
queued for --timer queue (default 4h) on a route that claimed a delivery
in the last 7 days, so has a consumer ("queued"). An escalation tells its
tiers in turn, one per --timer escalate (default 1h): the owner, the
super-agent, then the health monitor, as escalation.raised deliveries (the
health tier is read by "aits-gw digest"); something of the super-agent's,
or a delivery of gw's own events, starts at the super-agent. Only a change
of the object (a new version; a delivery claimed) resolves it. At the
health tier it repeats every --timer repeat (default 24h), 3 times at
most, then stays in the digest. Escalation clocks pause while serve was
down for more than a minute.
SIGTERM, SIGINT or SIGHUP stops it after the event in hand, also while it
is still starting.

Output: on stop, "stopped: N events ingested"; with --json
{"status":"stopped","ingested":N}, where N counts events read from the spool,
duplicates included, and files copied from the inbox.

Exit codes:
  0  Stopped by a signal.
  1  Another serve is running, the inbox could not be walked, or the spool
     or database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); already_serving, inbox,
schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			given := cli.NonEmptyList(fs, "inbox", "Also copy the files under `DIR`, read-only, into inbox.file events.", "a directory")
			routesPath := cli.NonEmpty(fs, "routes", "Also record the route of each inbox.file event from the routes `FILE`.", "a file")
			timerFlags := cli.NonEmptyList(fs, "timer", "Set an escalation period, `KEY=DURATION`: escalate, queue, untold or repeat.", "KEY=DURATION")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "serve takes no arguments")
				}
				dirs, err := inboxDirs(*given)
				if err != nil {
					return 0, cli.UsageError("invalid_input", "%v", err)
				}
				if *routesPath != "" {
					if _, err := loadRoutes(*routesPath); err != nil {
						return 0, cli.UsageError("invalid_input", "%v", err)
					}
				}
				p, err := resolve(env.Environ)
				if err != nil {
					return 0, dbError(err)
				}
				t, err := parseTimers(*timerFlags)
				if err != nil {
					return 0, cli.UsageError("invalid_input", "%v", err)
				}
				n, err := serve(ctx, p, dirs, *routesPath, t, env.Stderr)
				if err != nil {
					return 0, dbError(err)
				}
				if env.JSON {
					cli.WriteJSON(env.Stdout, map[string]any{"status": "stopped", "ingested": n})
				} else {
					fmt.Fprintf(env.Stdout, "stopped: %d events ingested\n", n)
				}
				return 0, nil
			}
		},
	}
}

func inboxCheck() *cli.Command {
	return &cli.Command{
		Name:    "check",
		Summary: "Compare the files under inboxes with the events serve --inbox recorded.",
		Details: `check walks each DIR as serve --inbox does (regular files whose name does
not start with ".", outside dot-named directories) and matches each file name
with the inbox.file event of that source id in $AITS_HOME/gw/gw.db. Give it
the same --inbox list as serve, first DIR first. Each event is matched by
its source id, DIR/NAME (an event with a bare NAME is read as serve would
rewrite it; check does not rewrite it). An event whose file is gone from its
DIR is still matched when another DIR holds a file of the same name, size
and content: a program moved it there. It only
reads each DIR, works whether or not serve is running, and creates an empty
database if there is none.

Output (--json):
  {"status":"ok|mismatch","files":N,"events":N,"matched":N,"pending":N,
   "skipped":N,"missed":[NAME...],"extra":[{"name":…,"reason":…}...],
   "duplicates":[{"name":…,"reason":…}...]}
  files       files under the DIRs that serve --inbox would copy
  events      inbox.file events recorded
  matched     names with one file and one event whose size, and content
              when copied, equal the file's
  pending     unrecorded files less than 10s old; not counted as missed
  skipped     entries serve --inbox never copies (not a regular file, or a
              name it refuses)
  missed      source ids (DIR/NAME) of files older than that with no event
  extra       events with no file (reason no_file), or whose file's size or
              content differs (changed)
  duplicates  an event put more than once (reason seen), or one NAME on more
              than one file under its DIR (files)
status is ok when missed, extra and duplicates are empty, else mismatch;
both exit 0. Entries are named by source id; lists are sorted by it. Without --json, one "name: value"
line per count, then each list entry indented under its name.

Exit codes:
  0  Compared (status ok or mismatch).
  1  DIR or the database could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); inbox, schema_too_new, store
(exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			given := cli.NonEmptyList(fs, "inbox", "An inbox `DIR` that serve --inbox copies; at least one is required.", "a directory")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "check takes no arguments")
				}
				if len(*given) == 0 {
					return 0, cli.UsageError("invalid_input", "check needs --inbox")
				}
				dirs, err := inboxDirs(*given)
				if err != nil {
					return 0, cli.UsageError("invalid_input", "%v", err)
				}
				r, err := check(ctx, env.Environ, dirs, time.Now())
				if err != nil {
					return 0, dbError(err)
				}
				if env.JSON {
					cli.WriteJSON(env.Stdout, r)
					return 0, nil
				}
				fmt.Fprintf(env.Stdout, "status: %s\nfiles: %d\nevents: %d\nmatched: %d\npending: %d\nskipped: %d\nmissed: %d\n",
					r.Status, r.Files, r.Events, r.Matched, r.Pending, r.Skipped, len(r.Missed))
				for _, n := range r.Missed {
					fmt.Fprintf(env.Stdout, "  %s\n", n)
				}
				fmt.Fprintf(env.Stdout, "extra: %d\n", len(r.Extra))
				for _, e := range r.Extra {
					fmt.Fprintf(env.Stdout, "  %s  %s\n", e.Name, e.Reason)
				}
				fmt.Fprintf(env.Stdout, "duplicates: %d\n", len(r.Duplicates))
				for _, e := range r.Duplicates {
					fmt.Fprintf(env.Stdout, "  %s  %s\n", e.Name, e.Reason)
				}
				return 0, nil
			}
		},
	}
}

// dbError maps a serve, status or check failure to its error code.
func dbError(err error) error {
	var tooNew errSchemaTooNew
	var walk errInbox
	switch {
	case errors.Is(err, errServing):
		return cli.Failure("already_serving", "%v", err)
	case errors.As(err, &walk):
		return cli.Failure("inbox", "%v", err)
	case errors.As(err, &tooNew):
		return cli.Failure("schema_too_new", "%v", err)
	}
	return storeError(err)
}

func statusCommand() *cli.Command {
	return &cli.Command{
		Name:    "status",
		Summary: "Show whether serve is running and what is spooled and recorded.",
		Details: `status reads the spool and the database directly; it works whether or not
serve is running, and creates an empty database if there is none.

Output (--json):
  {"status":"ok","serving":BOOL,"spooled":N,"rejected":N,"events":N,
   "duplicates":N,"last_ingested_at":"RFC 3339 time or empty",
   "schema_version":N,"undeclared":N,
   "undeclared_kinds":[{"kind":K,"events":N,"last_put_at":T}...]}
  serving     a serve holds the lock now
  spooled     events put and not yet recorded
  rejected    spool files serve could not read as an event
  events      events recorded, one per (KIND, --source-id)
  duplicates  later puts of a recorded (KIND, --source-id)
  undeclared  events serve --routes did not route because the routes file
              (version 2) does not declare their kind (fail closed); by kind
              in undeclared_kinds, left out when there are none
Without --json, one "name: value" line per field.

Exit codes:
  0  Printed.
  1  The spool or database could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
`,
		Setup: func(*flag.FlagSet) cli.Runner {
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "status takes no arguments")
				}
				st, err := readStatus(ctx, env.Environ)
				if err != nil {
					return 0, dbError(err)
				}
				if env.JSON {
					cli.WriteJSON(env.Stdout, st)
				} else {
					fmt.Fprintf(env.Stdout, "serving: %t\nspooled: %d\nrejected: %d\nevents: %d\nduplicates: %d\nlast_ingested_at: %s\nschema_version: %d\nundeclared: %d\n",
						st.Serving, st.Spooled, st.Rejected, st.Events, st.Duplicates, st.LastIngestedAt, st.SchemaVersion, st.Undeclared)
					for _, k := range st.UndeclaredKind {
						fmt.Fprintf(env.Stdout, "  %s  %d  last %s\n", k.Kind, k.Events, k.LastPutAt)
					}
				}
				return 0, nil
			}
		},
	}
}

// statusResult is what status prints.
type statusResult struct {
	Status         string `json:"status"`
	Serving        bool   `json:"serving"`
	Spooled        int    `json:"spooled"`
	Rejected       int    `json:"rejected"`
	Events         int    `json:"events"`
	Duplicates     int    `json:"duplicates"`
	LastIngestedAt string `json:"last_ingested_at"`
	SchemaVersion  int    `json:"schema_version"`
	Undeclared     int    `json:"undeclared"`
	UndeclaredKind []struct {
		Kind      string `json:"kind"`
		Events    int    `json:"events"`
		LastPutAt string `json:"last_put_at"`
	} `json:"undeclared_kinds,omitempty"`
}

// readStatus reads the lock, the spool and the database.
func readStatus(ctx context.Context, environ []string) (statusResult, error) {
	st := statusResult{Status: "ok"}
	p, err := resolve(environ)
	if err != nil {
		return st, err
	}
	if st.Serving, err = serving(p); err != nil {
		return st, err
	}
	spool, err := spooled(p.spool)
	if err != nil {
		return st, err
	}
	rejected, err := spooled(p.rejected)
	if err != nil {
		return st, err
	}
	st.Spooled, st.Rejected = len(spool), len(rejected)
	db, err := openDB(ctx, p.dir)
	if err != nil {
		return st, err
	}
	defer db.Close()
	st.SchemaVersion = len(migrations) // openDB refuses any other version
	err = db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(seen - 1), 0), COALESCE(MAX(ingested_at), '') FROM events`).
		Scan(&st.Events, &st.Duplicates, &st.LastIngestedAt)
	if err != nil {
		return st, err
	}
	rows, err := db.QueryContext(ctx, `SELECT e.kind, COUNT(*), MAX(e.put_at) FROM events e
		JOIN event_routes r ON r.event_id = e.id WHERE r.note = ? GROUP BY e.kind ORDER BY e.kind`, undeclared)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var k struct {
			Kind      string `json:"kind"`
			Events    int    `json:"events"`
			LastPutAt string `json:"last_put_at"`
		}
		if err := rows.Scan(&k.Kind, &k.Events, &k.LastPutAt); err != nil {
			return st, err
		}
		st.Undeclared += k.Events
		st.UndeclaredKind = append(st.UndeclaredKind, k)
	}
	return st, rows.Err()
}

func routeCheckCommand() *cli.Command {
	return &cli.Command{
		Name:    "check",
		Summary: "Route inbox events with a routes file and compare with where their files went.",
		Details: `check routes every inbox.file event with the rules of FILE, as serve
--routes would, and compares each route with where the event's file is now
under the DIRs. It is the shadow comparison of stage 1 (#184): before
anything is delivered by route, the routes must agree with what the
programs that own the inboxes did. It reads FILE, the DIRs and gw.db and
writes nothing; the routes serve recorded are not used, so a new FILE can be
tried on past events.

The routes file (JSON; unknown fields are invalid):
  {"version":1|2, "kinds":{KIND:{"expire_after":DURATION}...},
   "rules":[{"route":R, "event":[KIND...], "inbox":DIR, "kind":[K...],
             "field":[F...], "glob":[G...], "group":NAME}...],
   "ambiguous":R, "done_dir":NAME}
  Version 1 routes inbox.file events only. Version 2 (#190) also routes
  the kinds "kinds" declares, such as the events producers put with "event
  put"; an event of any other kind is recorded but never routed or queued
  (fail closed): status counts it as undeclared and check lists it. It is
  routed once a routes file declares its kind. decision.* events go to
  their executor and are never routed by a file. expire_after (optional,
  e.g. 24h): serve acks a delivery of the kind that waited that long with
  nobody claiming it (acked_how expired), for events that only matter while
  someone waits for them.
  Rules are tried in order and the first that matches gives the route.
  Every condition a rule gives must hold; a rule with none matches all.
  Fields are the strings of an inbox.file event's file (a JSON object), and
  the payload of any other event.
  event   the event's kind is one of these: inbox.file or declared kinds
          (version 2)
  inbox   an inbox.file event whose file was first seen in this absolute
          --inbox DIR; never matches another kind
  kind    the "kind" field is one of these
  field   with glob: the first of these fields that is not empty matches
          a glob ('*' any run of characters, '?'
          one; [, ] and \ are not allowed); none, or only empty ones, does
          not match
  group   when the first matching rule has a group, every rule of the group
          is tried; if they give more than one route, the event goes to
          "ambiguous" and the routes are listed
  requires  {KEY:TEXT}: "aits-gw ack" of an event this rule routes needs
          --evidence KEY=VALUE with VALUE containing TEXT, for each KEY
  done_dir  the subdirectory of an inbox where its consumer files what it
          handled; serve --routes acks the delivery of a file found there
  R, NAME and KEY are lowercase letters, digits, '.', '_' and '-'.

Where a file went (actual) is the route of the inbox rule (a rule with only
"inbox") of the DIR holding it: the DIR it was first seen in while the file
is still there (one message sent to several DIRs stays in each), else a DIR
holding a file of its name, size and content, which a program moved there.

Output (--json):
  {"status":"ok|mismatch","events":N,"matched":N,
   "mismatched":[{"source_id":…,"routed":R,"rule":N,"ambiguous":[R...],
                  "actual":R}...],
   "unrouted":[SOURCE_ID...],"unknown":[SOURCE_ID...],
   "undeclared":[{"kind":K,"source_id":…}...]}
  events      inbox.file events put at or after --since (all without it)
  matched     events routed where their file is
  mismatched  events routed elsewhere; rule is the 1-based rule that matched
  unrouted    events no rule matched
  unknown     events whose file is under no DIR, or under a DIR no inbox
              rule names: listed, not a mismatch
  undeclared  version 2: events (after --since) of kinds FILE does not
              declare
events, matched, mismatched, unrouted and unknown count inbox.file events.
status is mismatch when mismatched, unrouted or undeclared is not empty;
both exit 0.
Without --json, one "name: value" line per count, each list entry indented.

Exit codes:
  0  Compared (status ok or mismatch).
  1  A DIR or the database could not be read.
  2  Usage error, or FILE is not a routes file.

Errors: unknown_flag, invalid_input (exit 2); inbox, schema_too_new, store
(exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			routesPath := cli.NonEmpty(fs, "routes", "The routes `FILE`; required.", "a file")
			given := cli.NonEmptyList(fs, "inbox", "An inbox `DIR`, as serve --inbox; at least one is required.", "a directory")
			since := fs.Duration("since", 0, "Only events put in the last `DURATION`, e.g. 168h; 0 is all.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "route check takes no arguments")
				}
				if *routesPath == "" {
					return 0, cli.UsageError("invalid_input", "route check needs --routes")
				}
				if len(*given) == 0 {
					return 0, cli.UsageError("invalid_input", "route check needs --inbox")
				}
				if *since < 0 {
					return 0, cli.UsageError("invalid_input", "--since is negative")
				}
				dirs, err := inboxDirs(*given)
				if err != nil {
					return 0, cli.UsageError("invalid_input", "%v", err)
				}
				r, err := loadRoutes(*routesPath)
				if err != nil {
					return 0, cli.UsageError("invalid_input", "%v", err)
				}
				now := time.Now()
				from := time.Time{}
				if *since > 0 {
					from = now.Add(-*since)
				}
				res, err := routeCheck(ctx, env.Environ, r, dirs, from, now)
				if err != nil {
					return 0, dbError(err)
				}
				if env.JSON {
					cli.WriteJSON(env.Stdout, res)
					return 0, nil
				}
				fmt.Fprintf(env.Stdout, "status: %s\nevents: %d\nmatched: %d\nmismatched: %d\n", res.Status, res.Events, res.Matched, len(res.Mismatched))
				for _, e := range res.Mismatched {
					fmt.Fprintf(env.Stdout, "  %s  routed %s (rule %d), actual %s\n", e.SourceID, e.Routed, e.Rule, e.Actual)
				}
				fmt.Fprintf(env.Stdout, "unrouted: %d\n", len(res.Unrouted))
				for _, id := range res.Unrouted {
					fmt.Fprintf(env.Stdout, "  %s\n", id)
				}
				fmt.Fprintf(env.Stdout, "unknown: %d\n", len(res.Unknown))
				for _, id := range res.Unknown {
					fmt.Fprintf(env.Stdout, "  %s\n", id)
				}
				fmt.Fprintf(env.Stdout, "undeclared: %d\n", len(res.Undeclared))
				for _, e := range res.Undeclared {
					fmt.Fprintf(env.Stdout, "  %s  %s\n", e.Kind, e.SourceID)
				}
				return 0, nil
			}
		},
	}
}

func digestCommand() *cli.Command {
	return &cli.Command{
		Name:    "digest",
		Summary: "Show what the daily summary needs: untold decisions, results to relay, overdue items, anomalies, escalations.",
		Details: `digest reads, for the super-agent's daily summary (#196 R11): decisions
untold (the user was not asked yet), items whose result is still to relay
to the user, open items per owner and the overdue ones, deliveries in
anomaly, active escalations, and at_user: the escalations at the health
tier, which the health monitor tells the user of. It reads gw.db and
changes nothing.

Output (--json): {"status":"ok","untold":[DECISION...],"to_relay":[ITEM...],
  "overdue":[ITEM...],"open_items":{OWNER:N},"anomalies":[DELIVERY...],
  "escalations":[ESCALATION...],"at_user":[ESCALATION...]}
  ESCALATION: {"id","object","reason","tiers":[R...|"health"],"tier":N,
  "version","started_at","next_at","repeats"}; tier indexes tiers.

Exit codes:
  0  Printed.
  1  The database could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
`,
		Setup: func(*flag.FlagSet) cli.Runner {
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "digest takes no arguments")
				}
				return withDB(ctx, env, func(db dbHandle) error {
					r, err := digest(ctx, db, time.Now())
					if err != nil {
						return err
					}
					if env.JSON {
						cli.WriteJSON(env.Stdout, r)
						return nil
					}
					fmt.Fprintf(env.Stdout, "untold decisions: %d\nresults to relay: %d\noverdue items: %d\nanomalies: %d\nescalations: %d (%d at the user)\n",
						len(r.Untold), len(r.ToRelay), len(r.Overdue), len(r.Anomalies), len(r.Escalations), len(r.AtUser))
					for _, e := range r.AtUser {
						fmt.Fprintf(env.Stdout, "  at the user: %s %s since %s\n", e.Object, e.Reason, e.StartedAt)
					}
					return nil
				})
			}
		},
	}
}
