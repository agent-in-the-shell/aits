# aits-gw CLI reference

Generated from the help output of `aits-gw` by
`go test ./cmd/aits-gw -run TestCLIDocs -update`. Do not edit by hand.

## aits-gw

```text
Usage: aits-gw COMMAND

Record events for agents and scripts, route them and queue them for consumers to claim; aits-gw runs nothing.

Commands:
  event     Put and list events.
  inbox     Compare a file inbox with its events.
  route     Compare the routes of inbox events with where their files went.
  serve     Record spooled events in the database until stopped.
  status    Show whether serve is running and what is spooled and recorded.
  digest    Show what the daily summary needs: untold decisions, results to relay, overdue items, anomalies, escalations.
  health    Check once whether gw, its producers and the super-agent are working; fail if not.
  wait      Claim the oldest queued delivery of a route, waiting until there is one.
  ack       Mark a delivery handled.
  release   Put a claimed delivery back in its queue.
  forward   Hand a claimed delivery to the route that should own it.
  resolve   Take a delivery out of anomaly: put it back, forward it, or close it.
  queue     Show the open deliveries of each route.
  decision  Keep decisions that wait for the user.
  item      Keep task items that outlive agents, and send their results to whoever waits.
  dispatch  Record each step a worker is told to do, so a restart neither repeats nor drops it.
  link      Tie a task item to a source item we created, so its events reach the item's owner.
  help      Show help for aits-gw or one of its commands.

Run 'aits-gw COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw event

```text
Usage: aits-gw event COMMAND

Put and list events.

Commands:
  put   Spool one event; aits-gw serve need not be running.
  list  List recorded events, oldest first.

Run 'aits-gw event COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw event put

```text
Usage: aits-gw event put [flags] KIND [KEY=VALUE...]

Spool one event; aits-gw serve need not be running.

Flags:
  --json          Print the result, or the error, as JSON on stdout.
  --source-id ID  The event's ID at its source; required. Deduplicates re-sends.

KIND and each KEY hold only lowercase letters, digits, '.', '_' and '-',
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
```

## aits-gw event list

```text
Usage: aits-gw event list [flags]

List recorded events, oldest first.

Flags:
  --json                Print the result, or the error, as JSON on stdout.
  --kind KIND           Only events of KIND. Repeatable.
  --kind-prefix PREFIX  Only kinds starting with PREFIX, e.g. pane.
  --limit N             Print at most N events. (default 1000)
  --no-payload          Leave out each event's payload.
  --since DURATION      Only events put in the last DURATION; 0 is all. (default 0s)
  --where KEY=VALUE     Only events whose payload has KEY=VALUE. Repeatable.

list prints the events gw.db holds, oldest put first, with their route.
A producer reconciles what it put with what aits-gw recorded through it,
never by reading gw.db, whose schema is aits-gw's own (P7).

--kind (repeatable) keeps those kinds; --kind-prefix keeps kinds that start
with it; --where KEY=VALUE (repeatable) keeps events whose payload has KEY
equal to VALUE; --since keeps events put in the last DURATION. At most
--limit events are printed; "truncated" says more matched.

Output (--json):
  {"status":"ok","events":[{"id","kind","source_id","payload":{…},
   "put_at","ingested_at","seen":N,"route":R,"note":…}...],
   "truncated":BOOL}
  seen        puts of this (kind, source_id); seen-1 were duplicates
  route       the route serve --routes recorded, "" if none
  note        "undeclared" when the routes file does not declare the kind
  payload     left out with --no-payload
Without --json, one line per event: put_at, kind, source_id, route.

Exit codes:
  0  Printed.
  1  The database could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
```

## aits-gw inbox

```text
Usage: aits-gw inbox COMMAND

Compare a file inbox with its events.

Commands:
  check  Compare the files under inboxes with the events serve --inbox recorded.

Run 'aits-gw inbox COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw inbox check

```text
Usage: aits-gw inbox check [flags]

Compare the files under inboxes with the events serve --inbox recorded.

Flags:
  --inbox DIR  An inbox DIR that serve --inbox copies; at least one is required. Repeatable.
  --json       Print the result, or the error, as JSON on stdout.

check walks each DIR as serve --inbox does (regular files whose name does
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
```

## aits-gw route

```text
Usage: aits-gw route COMMAND

Compare the routes of inbox events with where their files went.

Commands:
  check  Route inbox events with a routes file and compare with where their files went.

Run 'aits-gw route COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw route check

```text
Usage: aits-gw route check [flags]

Route inbox events with a routes file and compare with where their files went.

Flags:
  --inbox DIR       An inbox DIR, as serve --inbox; at least one is required. Repeatable.
  --json            Print the result, or the error, as JSON on stdout.
  --routes FILE     The routes FILE; required.
  --since DURATION  Only events put in the last DURATION, e.g. 168h; 0 is all. (default 0s)

check routes every inbox.file event with the rules of FILE, as serve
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
```

## aits-gw serve

```text
Usage: aits-gw serve [flags]

Record spooled events in the database until stopped.

Flags:
  --inbox DIR           Also copy the files under DIR, read-only, into inbox.file events. Repeatable.
  --json                Print the result, or the error, as JSON on stdout.
  --routes FILE         Also record the route of each inbox.file event from the routes FILE.
  --timer KEY=DURATION  Set an escalation period, KEY=DURATION: escalate, queue, untold or repeat. Repeatable.

serve runs in the foreground and never detaches; run it under a supervisor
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
```

## aits-gw status

```text
Usage: aits-gw status [flags]

Show whether serve is running and what is spooled and recorded.

Flags:
  --json  Print the result, or the error, as JSON on stdout.

status reads the spool and the database directly; it works whether or not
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
```

## aits-gw digest

```text
Usage: aits-gw digest [flags]

Show what the daily summary needs: untold decisions, results to relay, overdue items, anomalies, escalations.

Flags:
  --json  Print the result, or the error, as JSON on stdout.

digest reads, for the super-agent's daily summary (#196 R11): decisions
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
```

## aits-gw health

```text
Usage: aits-gw health [flags]

Check once whether gw, its producers and the super-agent are working; fail if not.

Flags:
  --clock DURATION          serve may go DURATION without a tick. (default 5m0s)
  --json                    Print the result, or the error, as JSON on stdout.
  --producer NAME=DURATION  Watch producer NAME=DURATION: its heartbeat interval allowed. Repeatable.
  --spool DURATION          Spooled events may wait DURATION. (default 5m0s)
  --super-agent DURATION    The super-agent's oldest queued delivery may wait DURATION. (default 6h0m0s)

health is the last line of notice (#196 R13). It checks once, and fails
with unhealthy, one line per incident, when:
  serve_down             serve is not running
  spool_stalled          spooled events wait longer than --spool (default 5m)
  clock_stalled          serve has not ticked for --clock (default 5m)
  producer_silent:NAME   producer NAME sent no producer.heartbeat event within
                         its --producer NAME=DURATION
  producer_behind:NAME   its last heartbeat says an event has waited longer
                         than that for gw's confirmation
  super_agent_idle       the super-agent's oldest queued delivery waited longer
                         than --super-agent (default 6h)
  escalated:OBJECT:WHY   an escalation reached the health tier: nobody acted
aits-gw runs nothing, so health notifies nobody itself. Run it from the OS
scheduler under aits job, whose alerts are deduplicated, repeated with
backoff and followed by a recovery notice, for example every 5 minutes:
  aits job run gw-health --on-alert NOTIFIER -- aits-gw health
A producer reports its scans with
  aits-gw event put producer.heartbeat --source-id NAME-TIME producer=NAME
    oldest_unconfirmed_s=N
which gw records and never routes.

Output (--json): {"status":"ok","incidents":[]} when healthy. Unhealthy:
{"error":{"code":"unhealthy","message":"KEY: MESSAGE; ..."}}, exit 1.

Exit codes:
  0  Healthy.
  1  Unhealthy, or gw.db could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); unhealthy, schema_too_new,
store (exit 1).
```

## aits-gw wait

```text
Usage: aits-gw wait [flags]

Claim the oldest queued delivery of a route, waiting until there is one.

Flags:
  --json              Print the result, or the error, as JSON on stdout.
  --lease DURATION    Claim it for DURATION. (default 30m0s)
  --overdue DURATION  Hand out deliveries that waited longer than DURATION first, before urgent ones. (default 1h0m0s)
  --route ROUTE       Claim deliveries of ROUTE; required.
  --timeout DURATION  Give up after DURATION; 0 waits until stopped. (default 0s)
  --where KEY=VALUE   Only deliveries whose event payload has KEY=VALUE, e.g. pane=w1. Repeatable.

wait takes the next delivery of --route that is queued, or claimed with
a lease that ran out, claims it for --lease and prints it with its event,
then exits; run it again for the next. Deliveries that waited longer than
--overdue come first, then urgent ones (a rule with "urgent":true), each
oldest first. An unread fyi copy is handed out the same way and is read as
it is: it has no lease and is never acked. A claim prints a token: give it
to ack or release, so a claim whose lease ran out and was claimed again
cannot be acked by mistake. With --where KEY=VALUE (repeatable)
it takes only deliveries whose event payload has each KEY equal to VALUE,
such as the one pane it waits for (pane=w1) among a shared route's events;
the others stay queued for their own consumers. Each inbox.file event that serve
--routes routes is one delivery (stage 1, #186). Nothing else is delivered:
aits-gw does not run anything or change any inbox.

A claimed delivery is the caller's until its lease runs out: "aits-gw ack"
when it is handled, "aits-gw release" to put it back at once. A delivery
whose file the inbox's consumer files under the routes file's done_dir,
moves to another inbox or removes is acked by serve (done, moved, gone), as
is one of a kind with expire_after in the routes file that nobody claimed
in time (expired), so
a consumer that still handles the files itself and one that uses wait can
share an inbox.

wait reads gw.db; it does not need serve, but without serve nothing new is
queued.

Output (--json): {"status":"delivered", the fields of DELIVERY,
"token":TOKEN (owner deliveries only),
"event":{"id","kind","source_id","payload","put_at"},"waited_s":N}, where
DELIVERY is:
  {"delivery":"d-…|f-…","route":R,"role":"owner|fyi",
   "state":"queued|claimed|acked|unread|read","urgent":true,"version":N,
   "queued_at":T,"lease_until":T,"claims":N,"released":"T REASON",
   "requires":{KEY:TEXT},"acked_at":T,
   "acked_how":"ack|done|moved|gone|expired|read",
   "follow_up":{"item":ID}|{"none":REASON}|{"forwarded":R,…},
   "failures":N,"cooldown_until":T,"hops":[R...],"handover":R,
   "anomaly_item":ID,"source_id":…}
  T is a UTC time, 2006-01-02T15:04:05.000000000Z. An event has one owner
  delivery (d-…), claimed and acked, and an fyi copy (f-…) for each other
  route a rule with "role":"fyi" names, read when wait hands it out.
  version counts the changes to the delivery. claims counts the times it was
  claimed; released is the last release, if any; follow_up is what its ack
  said comes next. failures counts releases and lapsed leases; past 5 the
  delivery goes to anomaly (no longer handed out) and gw opens a
  super-agent item, anomaly_item, to resolve it. hops are the routes that
  owned it; handover is the route it goes to once its holder is done.
  urgent and empty fields are left out.
On --timeout: {"status":"timeout"}. Stopped by a signal: {"status":"stopped"}.
Without --json: the delivery's fields, one "name: value" line each, then the
event's payload.

Exit codes:
  0  Delivered, timed out or stopped.
  1  The database could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
```

## aits-gw ack

```text
Usage: aits-gw ack [flags] DELIVERY

Mark a delivery handled.

Flags:
  --evidence KEY=VALUE   Evidence KEY=VALUE of the handling, such as a link. Repeatable.
  --executing DECISION   Mark DECISION executing in the same step; it becomes the follow-up.
  --follow-up ITEM       The ITEM that carries the work on.
  --json                 Print the result, or the error, as JSON on stdout.
  --no-follow-up REASON  Nothing carries the work on, because REASON.
  --seq N                With --executing: the answer_seq you read, N.
  --token TOKEN          Refuse unless the delivery is still claimed with TOKEN, as wait printed it.
  --version N            Refuse unless the delivery is still at version N.

ack marks owner DELIVERY, queued or claimed, handled. When the rule that routed it
requires evidence, each required KEY must be given with --evidence
KEY=VALUE, VALUE containing the text the rule names (such as a link's host).
It does not change the inbox: a consumer that files handled files still
does so.

Say what comes next with --follow-up ITEM (the task or decision that
carries the work on) or --no-follow-up REASON (nothing does, and why). Give
neither and it is recorded as {"none":"not given"}; a later aits-gw will
require one. --version N refuses the ack if the delivery changed since it
was read at version N, and --token TOKEN if it is no longer claimed with
the token wait printed (its lease ran out, or it was claimed again).

--executing DECISION --seq N marks that decision executing, as "aits-gw
decision executing" does with --by this delivery's route, and acks the
delivery with the decision as its follow-up, in one step: neither happens
if either fails (stale_answer, not_answered, not_allowed).

Output (--json): {"status":"acked", the fields of DELIVERY as wait prints
it, without event}.

Exit codes:
  0  Acked.
  1  No such delivery, already acked, an fyi copy, stale, or the database failed.
  2  Usage error, invalid input, or evidence missing.

Errors: unknown_flag, invalid_input, missing_evidence (exit 2); not_found,
not_open, not_owner, stale_version, stale_token, decision_not_found,
not_answered, stale_answer, not_allowed, schema_too_new, store (exit 1).
```

## aits-gw release

```text
Usage: aits-gw release [flags] DELIVERY

Put a claimed delivery back in its queue.

Flags:
  --cooldown DURATION  Hand it out again only after DURATION. (default 30s)
  --json               Print the result, or the error, as JSON on stdout.
  --reason string      Why, noted on the delivery.
  --token TOKEN        Refuse unless the delivery is still claimed with TOKEN, as wait printed it.
  --version N          Refuse unless the delivery is still at version N.

release puts claimed DELIVERY back in its route's queue, in its old place,
noting --reason, for the next wait to claim once --cooldown (default 30s)
has passed, so a consumer that cannot handle it does not take it again at
once; --cooldown 0s puts it back at once. Each
release counts as a failure, as does a lease that lapsed; past 5 the
delivery goes to anomaly instead, and gw opens a super-agent item to
resolve it. A delivery with a handover goes to that route instead.
--version and --token refuse it as for ack.

Output (--json): {"status":"released", the fields of DELIVERY as wait
prints it, without event}.

Exit codes:
  0  Released.
  1  No such delivery, not claimed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); not_found, not_claimed,
stale_version, stale_token, schema_too_new, store (exit 1).
```

## aits-gw forward

```text
Usage: aits-gw forward [flags] DELIVERY

Hand a claimed delivery to the route that should own it.

Flags:
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  Why, as TEXT; required.
  --to ROUTE     The ROUTE that should own it; required.
  --token TOKEN  Refuse unless the delivery is still claimed with TOKEN, as wait printed it.
  --version N    Refuse unless the delivery is still at version N.

forward closes claimed owner DELIVERY as forwarded, noting --reason, and
makes --to the owner of its event: --to's fyi copy, if it has one, becomes
its owner delivery, a closed one is reopened, and otherwise one is queued.
Failures, hops, requires and urgency go with it.

A route never owns the same event twice (already_held), except the
super-agent. After 3 routes, a forward goes to the super-agent whatever
--to says; the super-agent may forward once more to a route that never
held it (hop_limit after that: close it with a follow-up). --to that
already has an open owner delivery of the event is refused
(already_owned). --version and --token refuse it as for ack.

Output (--json): {"status":"forwarded","delivery":DELIVERY,"to":DELIVERY},
the closed delivery and --to's, as wait prints them without event.

Exit codes:
  0  Forwarded.
  1  No such delivery, not claimed, stale, refused by the hop rules, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); not_found, not_claimed,
stale_version, stale_token, already_owned, already_held, hop_limit,
schema_too_new, store (exit 1).
```

## aits-gw resolve

```text
Usage: aits-gw resolve [flags] DELIVERY

Take a delivery out of anomaly: put it back, forward it, or close it.

Flags:
  --by NAME              super-agent, as a NAME; required.
  --follow-up ITEM       Close it; ITEM carries the work on.
  --json                 Print the result, or the error, as JSON on stdout.
  --no-follow-up REASON  Close it; nothing carries it on, because REASON.
  --reason TEXT          With --to: why, as TEXT.
  --requeue              Put it back in its queue.
  --to ROUTE             Forward it to ROUTE.

resolve is the super-agent's way out for DELIVERY in anomaly (it failed
too often and is no longer handed out): --requeue puts it back in its
queue with its failures reset; --to ROUTE --reason TEXT forwards it, as
forward does without the hop rules; --follow-up ITEM or --no-follow-up
REASON closes it (acked_how resolved). Only --by super-agent may. The
super-agent item gw opened for it can be closed once it is resolved.

Output (--json): {"status":"resolved","delivery":DELIVERY}: the delivery
after a requeue or close, --to's after a forward.

Exit codes:
  0  Resolved.
  1  No such delivery, not in anomaly, not allowed, already owned, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); not_found, not_anomaly,
not_allowed, already_owned, schema_too_new, store (exit 1).
```

## aits-gw queue

```text
Usage: aits-gw queue [flags]

Show the open deliveries of each route.

Flags:
  --json             Print the result, or the error, as JSON on stdout.
  --route ROUTE      Only ROUTE, listing its deliveries.
  --where KEY=VALUE  Only deliveries whose event payload has KEY=VALUE. Repeatable.

queue counts the deliveries of each route that are not acked or read, and with
--route also lists them, oldest first. Owner deliveries count as queued,
claimed, lease_expired or anomaly, fyi copies as unread. --where KEY=VALUE (repeatable)
counts only those whose event payload has KEY equal to VALUE. A claim whose lease ran out waits
again: it counts as lease_expired, and its queued_at is in the oldest wait.

Output (--json):
  {"status":"ok","routes":[{"route":R,"queued":N,"claimed":N,
   "lease_expired":N,"unread":N,"anomaly":N,"oldest_queued_at":T,
   "oldest_wait_s":N}...],
   "deliveries":[DELIVERY...]}
  deliveries  only with --route; DELIVERY as wait prints it, without event
Routes with no open delivery are not listed, except --route.
Without --json, one line per route, then each delivery's id, state and
source id.

Exit codes:
  0  Printed.
  1  The database could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
```

## aits-gw decision

```text
Usage: aits-gw decision COMMAND

Keep decisions that wait for the user.

Commands:
  open       Open a decision for the user, or update the open one with the same key.
  told       Record that the super-agent told the user of a decision.
  answer     Record the user's answer and queue it to the executor.
  executing  Mark an answered decision executing, with the answer you read.
  executed   Close an executing decision as carried out.
  decline    Close an answered or executing decision without carrying it out.
  withdraw   Withdraw a decision that no longer needs the user.
  extend     Move a decision's expiry, with the reason.
  show       Show a decision with its history.
  list       List decisions, open ones by default.

Run 'aits-gw decision COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw decision open

```text
Usage: aits-gw decision open [flags]

Open a decision for the user, or update the open one with the same key.

Flags:
  --due DURATION      Remind after DURATION. (default 0s)
  --executor ROUTE    The ROUTE that carries the answer out (default: --owner).
  --expires DURATION  Expire after DURATION. (default 0s)
  --item ITEM         The task ITEM it belongs to: it moves with it, and is withdrawn when it closes.
  --json              Print the result, or the error, as JSON on stdout.
  --key KEY           Dedup KEY, e.g. lead#I12 (default: a hash of the question).
  --link LABEL=URL    A related link LABEL=URL. Repeatable.
  --option ID=LABEL   An option ID=LABEL. Repeatable.
  --owner ROUTE       The ROUTE that owns the decision; required.
  --question TEXT     What the user decides, as TEXT; required.
  --raised-by NAME    Who raises it, a lead or worker NAME; required.
  --recommend ID      The recommended option ID.
  --supersedes ID     The closed decision ID this one asks again.
  --urgent            The super-agent tells the user at once, not in the next digest.
  --why TEXT          Why that is recommended, as TEXT; required.

A decision is a question that waits for the user, kept in gw.db so it
outlives conversations, compaction and rewritten status files (#188, #200).
The program that raises one opens it; gw sends the super-agent a
decision.to_tell delivery (urgent with --urgent), since only the
super-agent tells the user; it runs "decision told" once it has. The user
answers, through this CLI or through the agent it answered, which records
the answer on the user's behalf; each answer is queued to the executor as a
decision.answered event, which "aits-gw wait --route EXECUTOR" delivers.
The executor marks it executing with the answer it read, then executed or
declined. aits-gw never acts on an answer and never takes a recommendation
for one.

Statuses: untold, told, answered, executing; then executed, declined,
withdrawn or expired. An untold decision never expires: the user was never
asked. When one closes, its owner and executor (except whoever closed it)
get a decision.result event, and the super-agent an fyi copy if it told
the user. An answer to a closed decision is refused but recorded, and the
super-agent gets a decision.late_answer delivery to decide whether to ask
again (open a new one with --supersedes).

DECISION (--json): {"id":"dec-YYYYMMDD-…","key":…,"owner":R,"raised_by":…,
  "question":…,"options":[{"id","label"}],"recommendation":{"option","why"},
  "links":[{"label","url"}],"executor":R,"supersedes":ID,"status":…,
  "created_at":T,"updated_at":T,"due_at":T,"expires_at":T,
  "answer":{"option","text","by","via","at"},"closed_reason":…,
  "executed_at":T,"result":…,"version":N,"answer_seq":N,"told_at":T,
  "item":ITEM,"extensions":N,"urgent":true}
  T is a UTC time, 2006-01-02T15:04:05.000000000Z; empty fields are left out.

open records a decision for --owner, the route the answer goes to unless
--executor names another. --why is required: a recommendation is only
useful with its reason. Options are optional (an open question); with
options, --recommend names one. One decision per (--owner, --key) is open
at a time: opening one whose key is open updates that decision (status
"updated") and records the change in its history. Without --key, the key
is a hash of the question. --due is when to remind the user (see list
--due); --expires is when serve closes it as expired, once the user was
told of it. --item ties it to a task item; --urgent marks its to_tell
delivery urgent.

Output (--json): {"status":"opened|updated","decision":DECISION}.

Exit codes:
  0  Opened or updated.
  1  The database failed, or --supersedes names no decision.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found,
schema_too_new, store (exit 1).
```

## aits-gw decision told

```text
Usage: aits-gw decision told [flags] DECISION

Record that the super-agent told the user of a decision.

Flags:
  --by NAME  super-agent, as a NAME; required.
  --json     Print the result, or the error, as JSON on stdout.

told marks untold DECISION told: the super-agent asked the user. Only --by
super-agent may. From then on it can expire; one that would expire within
an hour gets an hour from now.

Output (--json): {"status":"told","decision":DECISION}.

Exit codes:
  0  Recorded.
  1  No such decision, not untold, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found, not_open,
not_allowed, schema_too_new, store (exit 1).
```

## aits-gw decision answer

```text
Usage: aits-gw decision answer [flags] DECISION

Record the user's answer and queue it to the executor.

Flags:
  --by NAME    Who answered, as a NAME. (default user)
  --json       Print the result, or the error, as JSON on stdout.
  --option ID  The chosen option ID.
  --text TEXT  The answer in the user's words, as TEXT.
  --via NAME   How the answer was given, e.g. cli or chat, as a NAME. (default cli)

answer records the user's answer to DECISION: one of its options, free
text, or both. Run it only with an answer the user gave; the agent the
user answered records it on the user's behalf with --via chat (or how it
was given). An untold, told or answered decision becomes answered (a later
answer replaces an earlier one); an executing one stays executing. Each
answer bumps answer_seq and queues a decision.answered event, with the
question, the recommendation and the answer, to its executor. An answer to
a closed decision fails with not_open, but is recorded, and the
super-agent gets a decision.late_answer delivery.

Output (--json): {"status":"answered","decision":DECISION}; DECISION as in
"aits-gw decision open --help".

Exit codes:
  0  Answered.
  1  No such decision, not open, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found, not_open,
schema_too_new, store (exit 1).
```

## aits-gw decision executing

```text
Usage: aits-gw decision executing [flags] DECISION

Mark an answered decision executing, with the answer you read.

Flags:
  --by ROUTE  Its owner or executor ROUTE; required.
  --json      Print the result, or the error, as JSON on stdout.
  --seq N     The answer_seq you read, N; required.

executing marks answered DECISION executing by its owner or executor
(--by). --seq is the answer_seq you read: if the user answered again since,
it fails with stale_answer; read the latest answer and decide again. An
answer that arrives while executing is recorded and sent to the executor;
it decides whether to stop. "aits-gw ack DELIVERY --executing DECISION
--seq N" does this and acks the answer's delivery in one step.

Output (--json): {"status":"executing","decision":DECISION}.

Exit codes:
  0  Marked.
  1  No such decision, not answered, stale, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found,
not_answered, stale_answer, not_allowed, schema_too_new, store (exit 1).
```

## aits-gw decision executed

```text
Usage: aits-gw decision executed [flags] DECISION

Close an executing decision as carried out.

Flags:
  --by NAME      Who carried it out, as a NAME; required.
  --json         Print the result, or the error, as JSON on stdout.
  --result TEXT  The result, a link or a line of TEXT.

executed closes executing DECISION as executed, with an optional --result
(a link or a line). Mark it executing first, with the answer you read.

Output (--json): {"status":"executed","decision":DECISION}.

Exit codes:
  0  Recorded.
  1  No such decision, not executing, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found,
not_executing, schema_too_new, store (exit 1).
```

## aits-gw decision decline

```text
Usage: aits-gw decision decline [flags] DECISION

Close an answered or executing decision without carrying it out.

Flags:
  --by ROUTE     Its owner or executor ROUTE; required.
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  Why, as TEXT; required.

decline closes answered or executing DECISION as declined, noting
--reason: its owner or executor (--by) will not carry the answer out, for
example because the user answered no.

Output (--json): {"status":"declined","decision":DECISION}.

Exit codes:
  0  Declined.
  1  No such decision, not answered, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found,
not_answered, not_allowed, schema_too_new, store (exit 1).
```

## aits-gw decision withdraw

```text
Usage: aits-gw decision withdraw [flags] DECISION

Withdraw a decision that no longer needs the user.

Flags:
  --by NAME      Who withdraws it, as a NAME; required.
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  Why, as TEXT; required.

withdraw closes DECISION, untold, told or answered, without carrying it out,
noting --reason.

Output (--json): {"status":"withdrawn","decision":DECISION}.

Exit codes:
  0  Withdrawn.
  1  No such decision, not open, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found, not_open,
schema_too_new, store (exit 1).
```

## aits-gw decision extend

```text
Usage: aits-gw decision extend [flags] DECISION

Move a decision's expiry, with the reason.

Flags:
  --by ROUTE          Its owner ROUTE; required.
  --expires DURATION  The new expiry, as a DURATION from now or an RFC 3339 time; required.
  --json              Print the result, or the error, as JSON on stdout.
  --reason TEXT       Why, as TEXT; required.

extend moves open DECISION's expiry to --expires (a duration from now or an
RFC 3339 time), noting --reason. Only its owner may, as --by, and at most
3 times (extension_limit).

Output (--json): {"status":"extended","decision":DECISION}.

Exit codes:
  0  Extended.
  1  No such decision, not open, not allowed, at the limit, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found, not_open,
not_allowed, extension_limit, schema_too_new, store (exit 1).
```

## aits-gw decision show

```text
Usage: aits-gw decision show [flags] DECISION

Show a decision with its history.

Flags:
  --json  Print the result, or the error, as JSON on stdout.

show prints DECISION with "history", every change to it, oldest first:
[{"at":T,"by":NAME,"change":{…}}].

Output (--json): {"status":"ok","decision":DECISION}.

Exit codes:
  0  Printed.
  1  No such decision, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found,
schema_too_new, store (exit 1).
```

## aits-gw decision list

```text
Usage: aits-gw decision list [flags]

List decisions, open ones by default.

Flags:
  --due            Only open decisions past their due time.
  --json           Print the result, or the error, as JSON on stdout.
  --owner ROUTE    Only decisions of ROUTE.
  --status STATUS  Only decisions in STATUS: open (not closed), a status, or all. (default open)

list prints decisions oldest first: open ones (not closed), or those of
--status (all for every one), of --owner. With --due, only open decisions
whose due time has passed: the ones to remind the user of. --status untold
lists the ones the super-agent has not told the user yet.

Output (--json): {"status":"ok","decisions":[DECISION...]}; DECISION as in
"aits-gw decision open --help". Without --json, each decision's id,
status, owner, key and question, its options (the recommended one marked
*), why, links and due time.

Exit codes:
  0  Printed.
  1  The database could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
```

## aits-gw item

```text
Usage: aits-gw item COMMAND

Keep task items that outlive agents, and send their results to whoever waits.

Commands:
  open      Open a task item, or retrieve the open one with the same owner and key.
  show      Show one task item.
  list      List task items.
  done      Close a task item as done, with its result.
  reject    Close a task item its owner will not do, with the reason.
  fail      Close a task item its owner could not do, with the reason.
  withdraw  Withdraw a task item nobody needs any more, with the reason.
  extend    Move a task item's due time, with the reason.
  transfer  Hand a task item to another route.
  merge     Close a task item into another open item that does the same work.
  relayed   Note that the super-agent told the user an item's result.

Run 'aits-gw item COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw item open

```text
Usage: aits-gw item open [flags]

Open a task item, or retrieve the open one with the same owner and key.

Flags:
  --ack DELIVERY        Ack owner DELIVERY in the same transaction.
  --by NAME             Who opens it: a route NAME, user or gw; required.
  --delivery-version N  With --ack: refuse unless the delivery is at version N.
  --due DURATION        When it is due, as a DURATION from now or an RFC 3339 time; required.
  --event EVENT_ID      A related EVENT_ID. Repeatable.
  --evidence KEY=VALUE  With --ack: evidence KEY=VALUE. Repeatable.
  --json                Print the result, or the error, as JSON on stdout.
  --key KEY             Dedup KEY: kind, action and object, e.g. task:fix:job-x; required.
  --owner ROUTE         The ROUTE that owns the item; required.
  --remind DURATION     When to remind its owner, as a DURATION or time before --due.
  --title TEXT          What is to be done, as TEXT; required.
  --token TOKEN         With --ack: the claim's TOKEN.

A task item is work that has to outlive an agent's conversation: what a lead
was asked to do, or a job that needs fixing (#199). gw keeps it with its
owner route, its opener (a route, "user" for what the user asked directly,
or "gw"), its followers, a due time, the events related to it and its
result. When it closes, gw sends an item.result event to its owner, its
opener and its followers, except whoever closed it; a result for the user
goes to the super-agent and the item is flagged to_relay until "item
relayed". A new item whose owner did not open it is sent to the owner as
an item.assigned event; "aits-gw wait --route OWNER" delivers both.

Every change bumps the item's version. done, reject, fail, withdraw,
extend, transfer and merge take --version N, the version you read, and fail
with stale_version if the item changed since (for example a new related
event arrived): read it again and decide again.

Statuses: open, then done, rejected, failed, withdrawn or merged.

ITEM (--json): {"id":"item-YYYYMMDD-…","key":…,"title":…,"owner":R,
  "opener":R|"user"|"gw","followers":[R...],"status":…,"version":N,
  "due_at":T,"remind_at":T,"extensions":N,"related":[EVENT_ID...],
  "result":…,"merged_into":ID,"to_relay":true,"created_at":T,
  "updated_at":T,"closed_at":T,"closed_by":NAME,
  "history":[{"at","by","change"}...] (show --history only)}
  T is a UTC time, 2006-01-02T15:04:05.000000000Z; empty fields are left out.

open records an item for --owner. --key names the work as kind, action and
object without any one occurrence's id, such as "task:fix:job-x", so the
same work met again finds the same item: opening one whose (--owner, --key)
is open retrieves it (status "retrieved"), adds --by as a follower, adds
--event to its related events, and tells the owner with an fyi
item.retrieved event unless --by is the owner. --due is required.

--ack DELIVERY acks that owner delivery in the same transaction, with the
item as its follow-up and its event among the item's related events, so a
crash leaves either both or neither (#196 R3). --token, --delivery-version
and --evidence check and complete the ack as for "aits-gw ack".

Output (--json): {"status":"opened|retrieved","item":ITEM}.

Exit codes:
  0  Opened or retrieved.
  1  The --ack delivery is missing, an fyi copy, stale or acked, or the database failed.
  2  Usage error, invalid input, or evidence missing.

Errors: unknown_flag, invalid_input, missing_evidence (exit 2); not_found,
not_owner, not_open, stale_version, stale_token, schema_too_new, store
(exit 1).
```

## aits-gw item show

```text
Usage: aits-gw item show [flags] ITEM

Show one task item.

Flags:
  --history  Add the item's history.
  --json     Print the result, or the error, as JSON on stdout.

show prints ITEM; --history adds every change to it.

Output (--json): {"status":"ok","item":ITEM}; ITEM as in "aits-gw item open
--help".

Exit codes:
  0  Shown.
  1  No such item, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found,
schema_too_new, store (exit 1).
```

## aits-gw item list

```text
Usage: aits-gw item list [flags]

List task items.

Flags:
  --json           Print the result, or the error, as JSON on stdout.
  --opener NAME    Only items opened by NAME.
  --owner ROUTE    Only items owned by ROUTE.
  --status STATUS  Which items: STATUS open, closed or all. (default open)
  --to-relay       Only results still to relay to the user.

list prints the items with --status (open, the default; closed; all),
newest first, narrowed by --owner and --opener. --to-relay lists only the
results the super-agent still has to tell the user.

Output (--json): {"status":"ok","items":[ITEM...]}; ITEM as in "aits-gw item
open --help".

Exit codes:
  0  Listed.
  1  The database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
```

## aits-gw item done

```text
Usage: aits-gw item done [flags] ITEM

Close a task item as done, with its result.

Flags:
  --by NAME      Who closes it, as a route NAME; required.
  --json         Print the result, or the error, as JSON on stdout.
  --result TEXT  The result, as TEXT; required.
  --version N    The item's version you read, N; required.

done closes open ITEM as done with --result. Only its owner
may, as --by. The result goes to the owner, the opener and the followers,
except --by, as item.result events.

Output (--json): {"status":"done","item":ITEM}; ITEM as in "aits-gw
item open --help".

Exit codes:
  0  Closed.
  1  No such item, not open, not allowed, stale, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, schema_too_new, store (exit 1).
```

## aits-gw item reject

```text
Usage: aits-gw item reject [flags] ITEM

Close a task item its owner will not do, with the reason.

Flags:
  --by NAME      Who closes it, as a route NAME; required.
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  The reason, as TEXT; required.
  --version N    The item's version you read, N; required.

reject closes open ITEM as rejected with --reason. Only its owner
may, as --by. The result goes to the owner, the opener and the followers,
except --by, as item.result events.

Output (--json): {"status":"rejected","item":ITEM}; ITEM as in "aits-gw
item open --help".

Exit codes:
  0  Closed.
  1  No such item, not open, not allowed, stale, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, schema_too_new, store (exit 1).
```

## aits-gw item fail

```text
Usage: aits-gw item fail [flags] ITEM

Close a task item its owner could not do, with the reason.

Flags:
  --by NAME      Who closes it, as a route NAME; required.
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  The reason, as TEXT; required.
  --version N    The item's version you read, N; required.

fail closes open ITEM as failed with --reason. Only its owner
may, as --by. The result goes to the owner, the opener and the followers,
except --by, as item.result events.

Output (--json): {"status":"failed","item":ITEM}; ITEM as in "aits-gw
item open --help".

Exit codes:
  0  Closed.
  1  No such item, not open, not allowed, stale, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, schema_too_new, store (exit 1).
```

## aits-gw item withdraw

```text
Usage: aits-gw item withdraw [flags] ITEM

Withdraw a task item nobody needs any more, with the reason.

Flags:
  --by NAME      Who closes it, as a route NAME; required.
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  The reason, as TEXT; required.
  --version N    The item's version you read, N; required.

withdraw closes open ITEM as withdrawn with --reason. Only its opener (the super-agent for an item the user opened)
may, as --by. The result goes to the owner, the opener and the followers,
except --by, as item.result events.

Output (--json): {"status":"withdrawn","item":ITEM}; ITEM as in "aits-gw
item open --help".

Exit codes:
  0  Closed.
  1  No such item, not open, not allowed, stale, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, schema_too_new, store (exit 1).
```

## aits-gw item extend

```text
Usage: aits-gw item extend [flags] ITEM

Move a task item's due time, with the reason.

Flags:
  --by NAME       Its owner's route NAME; required.
  --due DURATION  The new due time, as a DURATION from now or an RFC 3339 time; required.
  --json          Print the result, or the error, as JSON on stdout.
  --reason TEXT   Why, as TEXT; required.
  --version N     The item's version you read, N; required.

extend moves open ITEM's due time to --due, noting --reason. Only its owner
may, as --by, and at most 3 times; after that it fails with
extension_limit, and an overdue item escalates instead.

Output (--json): {"status":"extended","item":ITEM}.

Exit codes:
  0  Extended.
  1  No such item, not open, not allowed, stale, at the limit, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, extension_limit, schema_too_new, store (exit 1).
```

## aits-gw item transfer

```text
Usage: aits-gw item transfer [flags] ITEM

Hand a task item to another route.

Flags:
  --by NAME      Its owner's route NAME; required.
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  Why, as TEXT; required.
  --to ROUTE     The new owner ROUTE; required.
  --version N    The item's version you read, N; required.

transfer makes --to the owner of open ITEM, noting --reason, and sends --to
an item.assigned event. Only its owner may, as --by. When --to already has
an open item with the same key, ITEM is merged into that one instead
(status "merged"), and that one is printed.

Output (--json): {"status":"transferred|merged","item":ITEM}.

Exit codes:
  0  Transferred or merged.
  1  No such item, not open, not allowed, stale, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, schema_too_new, store (exit 1).
```

## aits-gw item merge

```text
Usage: aits-gw item merge [flags] ITEM

Close a task item into another open item that does the same work.

Flags:
  --by NAME      Its owner's route NAME; required.
  --into ITEM    The open ITEM that takes the work; required.
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  Why, as TEXT; required.
  --version N    The item's version you read, N; required.

merge closes open ITEM as merged into open item --into, noting --reason:
ITEM's opener and followers follow --into, and its related events move
there, so its result reaches them. Only ITEM's owner may, as --by.

Output (--json): {"status":"merged","item":ITEM}, ITEM now merged.

Exit codes:
  0  Merged.
  1  No such item, not open, not allowed, stale, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, schema_too_new, store (exit 1).
```

## aits-gw item relayed

```text
Usage: aits-gw item relayed [flags] ITEM

Note that the super-agent told the user an item's result.

Flags:
  --by NAME  super-agent, as a NAME; required.
  --json     Print the result, or the error, as JSON on stdout.

relayed clears ITEM's to_relay flag once the super-agent has told the user
its result. Only the super-agent may, as --by super-agent; the item may be
closed.

Output (--json): {"status":"relayed","item":ITEM}.

Exit codes:
  0  Relayed.
  1  No such item, nothing to relay, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, schema_too_new, store (exit 1).
```

## aits-gw dispatch

```text
Usage: aits-gw dispatch COMMAND

Record each step a worker is told to do, so a restart neither repeats nor drops it.

Commands:
  record  Record a step before telling a worker to do it.
  sent    Confirm the worker got the step.
  verify  After a restart, find out what became of a preparing step.
  show    Show one dispatch record.
  list    List dispatch records.

Run 'aits-gw dispatch COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw dispatch record

```text
Usage: aits-gw dispatch record [flags]

Record a step before telling a worker to do it.

Flags:
  --ack DELIVERY        Ack owner DELIVERY in the same transaction.
  --by ROUTE            The item's owner ROUTE; required.
  --delivery-version N  With --ack: refuse unless the delivery is at version N.
  --evidence KEY=VALUE  With --ack: evidence KEY=VALUE. Repeatable.
  --item ITEM           The task ITEM or decision the step is for; required.
  --json                Print the result, or the error, as JSON on stdout.
  --step TEXT           What the step is, as TEXT.
  --token TOKEN         With --ack: the claim's TOKEN.
  --worker NAME         The worker NAME; required.

A dispatch record is one step a worker is told to do, on a task item or a
decision (#201). Record it before telling the worker, give the worker its
id with the step, and have the worker's events carry it as payload
"dispatch": gw then routes them to the owner of the step's item, before
the routes file's rules, and moves the record on: any event of the step
marks it sent, "dispatch_state":"done" finished, "gone" interrupted. A work
item has one active step: recording a new one ends the active one as
superseded. Events with a dispatch id never expire. A worker may also
leave the id on what it creates, such as a PR trailer "AITS-Dispatch:
dsp-…"; a producer that reads it puts it as "dispatch_hint", used only
while its item is open. When the item closes, its active dispatches end as
item_closed, and later events of theirs reach its last owner as fyi.

Statuses: preparing, sent, then finished or interrupted.

DISPATCH (--json): {"id":"dsp-YYYYMMDD-…","object":ITEM|DECISION,
  "owner":R,"worker":NAME,"step":…,"status":…,"outcome":…,"version":N,
  "created_by":R,"created_at":T,"updated_at":T,"sent_at":T,"ended_at":T}
  T is a UTC time, 2006-01-02T15:04:05.000000000Z; empty fields are left out.

record notes that --worker is to do --step on --item (a task item or a
decision), by its owner (--by), and prints the dispatch id to give the
worker. The item's active dispatch, if any, ends as superseded.

--ack DELIVERY acks that owner delivery in the same transaction, with the
item as its follow-up (#196 R3: record before acting). --token,
--delivery-version and --evidence check and complete the ack as for
"aits-gw ack".

Output (--json): {"status":"recorded","dispatch":DISPATCH}.

Exit codes:
  0  Recorded.
  1  The item is closed, not --by's, or the --ack delivery cannot be acked, or the database failed.
  2  Usage error, invalid input, or evidence missing.

Errors: unknown_flag, invalid_input, missing_evidence (exit 2); not_open,
not_allowed, not_found, not_owner, stale_version, stale_token,
schema_too_new, store (exit 1).
```

## aits-gw dispatch sent

```text
Usage: aits-gw dispatch sent [flags] DISPATCH

Confirm the worker got the step.

Flags:
  --by ROUTE  The owner ROUTE; required.
  --json      Print the result, or the error, as JSON on stdout.

sent marks preparing DISPATCH sent: its owner (--by) saw the worker take the
step. A worker event carrying the id does the same by itself.

Output (--json): {"status":"sent","dispatch":DISPATCH}.

Exit codes:
  0  Marked.
  1  No such dispatch, not preparing, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); dispatch_not_found, not_open,
not_allowed, schema_too_new, store (exit 1).
```

## aits-gw dispatch verify

```text
Usage: aits-gw dispatch verify [flags] DISPATCH

After a restart, find out what became of a preparing step.

Flags:
  --by ROUTE         The owner ROUTE; required.
  --json             Print the result, or the error, as JSON on stdout.
  --seen-until TIME  The producer's confirmed position, an RFC 3339 TIME; required.
  --worker-alive     The worker exists.
  --worker-gone      The worker does not exist.

verify is for an owner that restarted with DISPATCH still preparing: it
cannot tell whether the worker got the step. --seen-until is how far the
producer that watches the worker has confirmed its events (gw does not
know it); --worker-alive or --worker-gone says whether the worker exists.

verdict:
  wait         the producer has not seen up to now; check again later
  resend       the worker is there and never got it: resend the step with
               the same id (the worker does a given id once)
  interrupted  the worker is gone: marked interrupted, may_have_run;
               check its output before recording a new step
  known        its events already moved it on; nothing to check

Output (--json): {"status":"ok","verdict":…,"dispatch":DISPATCH}.

Exit codes:
  0  Verified.
  1  No such dispatch, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); dispatch_not_found,
not_allowed, schema_too_new, store (exit 1).
```

## aits-gw dispatch show

```text
Usage: aits-gw dispatch show [flags] DISPATCH

Show one dispatch record.

Flags:
  --json  Print the result, or the error, as JSON on stdout.

show prints DISPATCH.

Output (--json): {"status":"ok","dispatch":DISPATCH}.

Exit codes:
  0  Shown.
  1  No such dispatch, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); dispatch_not_found,
schema_too_new, store (exit 1).
```

## aits-gw dispatch list

```text
Usage: aits-gw dispatch list [flags]

List dispatch records.

Flags:
  --active     Only preparing and sent ones.
  --item ITEM  Only those of ITEM.
  --json       Print the result, or the error, as JSON on stdout.

list prints the dispatches of --item (every one without it), newest first;
--active keeps the preparing and sent ones.

Output (--json): {"status":"ok","dispatches":[DISPATCH...]}.

Exit codes:
  0  Listed.
  1  The database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
```

## aits-gw link

```text
Usage: aits-gw link COMMAND

Tie a task item to a source item we created, so its events reach the item's owner.

Commands:
  add     Link an open task item to a source item.
  remove  End the active link of a source item.
  list    List item links.

Run 'aits-gw link COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw link add

```text
Usage: aits-gw link add [flags]

Link an open task item to a source item.

Flags:
  --by ROUTE   The item's owner ROUTE; required.
  --item ITEM  The open task ITEM; required.
  --json       Print the result, or the error, as JSON on stdout.
  --source ID  The source item ID, as events name it in source_item; required.

A link ties an open task item to a source item we created, such as the PR a
worker opened (#206): events whose payload names that source item in
"source_item" (as the producer names it, e.g. github:org/repo#200) go to
the item's owner before the routes file's rules, and the route the rules
give gets an fyi copy. A link wins over a dispatch id hint read off the
same source item. A source item has at most one active link; a link ends
when its item closes and moves with it when it is merged. Events recorded
before the link was made keep their routing.

LINK (--json): {"id":"lnk-YYYYMMDD-…","item":ITEM,"source":…,
  "status":"active|ended","created_by":R,"created_at":T,"ended_at":T,
  "ended_why":…}

add links open --item to --source, by the item's owner (--by).

Output (--json): {"status":"linked","link":LINK}.

Exit codes:
  0  Linked.
  1  No such item, closed, not --by's, already linked, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, already_linked, schema_too_new, store (exit 1).
```

## aits-gw link remove

```text
Usage: aits-gw link remove [flags]

End the active link of a source item.

Flags:
  --by ROUTE     The item's owner ROUTE; required.
  --json         Print the result, or the error, as JSON on stdout.
  --reason TEXT  Why, as TEXT.
  --source ID    The source item ID; required.

remove ends the active link of --source, by its item's owner (--by),
noting --reason. Its later events go by the routes file again.

Output (--json): {"status":"removed","link":LINK}.

Exit codes:
  0  Removed.
  1  No active link, not --by's, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); link_not_found, not_allowed,
schema_too_new, store (exit 1).
```

## aits-gw link list

```text
Usage: aits-gw link list [flags]

List item links.

Flags:
  --active     Only active links.
  --item ITEM  Only links of ITEM.
  --json       Print the result, or the error, as JSON on stdout.
  --source ID  Only links of source item ID.

list prints the links of --item and --source (any without them), newest
first; --active keeps the active ones.

Output (--json): {"status":"ok","links":[LINK...]}.

Exit codes:
  0  Listed.
  1  The database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
```

## aits-gw help

```text
Usage: aits-gw help [flags] [COMMAND...]

Show help for aits-gw or one of its commands.

Flags:
  --json  Print the result, or the error, as JSON on stdout.

Errors: unknown_command, unknown_flag (exit 2).
```
