# aits-gw CLI reference

Generated from the help output of `aits-gw` by
`go test ./cmd/aits-gw -run TestCLIDocs -update`. Do not edit by hand.

## aits-gw

```text
Usage: aits-gw COMMAND

Record events for agents and scripts (shadow mode: nothing is triggered or delivered).

Commands:
  event   Put events.
  inbox   Compare a file inbox with its events.
  route   Compare the routes of inbox events with where their files went.
  serve   Record spooled events in the database until stopped.
  status  Show whether serve is running and what is spooled and recorded.
  help    Show help for aits-gw or one of its commands.

Run 'aits-gw COMMAND --help' for details.

Errors: unknown_command, unknown_flag (exit 2).
```

## aits-gw event

```text
Usage: aits-gw event COMMAND

Put events.

Commands:
  put  Spool one event; aits-gw serve need not be running.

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
  {"version":1,
   "rules":[{"route":R, "inbox":DIR, "kind":[K...], "field":[F...],
             "glob":[G...], "group":NAME}...],
   "ambiguous":R}
  Rules are tried in order and the first that matches gives the route.
  Every condition a rule gives must hold; a rule with none matches all.
  inbox   the absolute --inbox DIR the file was first seen in
  kind    the "kind" string of the file's JSON object is one of these
  field   with glob: the first of these strings in the file's JSON object
          that is not empty matches a glob ('*' any run of characters, '?'
          one; [, ] and \ are not allowed); none, or only empty ones, does
          not match
  group   when the first matching rule has a group, every rule of the group
          is tried; if they give more than one route, the event goes to
          "ambiguous" and the routes are listed
  R and NAME are lowercase letters, digits, '.', '_' and '-'.

Where a file went (actual) is the route of the inbox rule (a rule with only
"inbox") of the DIR holding it: the DIR it was first seen in while the file
is still there (one message sent to several DIRs stays in each), else a DIR
holding a file of its name, size and content, which a program moved there.

Output (--json):
  {"status":"ok|mismatch","events":N,"matched":N,
   "mismatched":[{"source_id":…,"routed":R,"rule":N,"ambiguous":[R...],
                  "actual":R}...],
   "unrouted":[SOURCE_ID...],"unknown":[SOURCE_ID...]}
  events      inbox.file events put at or after --since (all without it)
  matched     events routed where their file is
  mismatched  events routed elsewhere; rule is the 1-based rule that matched
  unrouted    events no rule matched
  unknown     events whose file is under no DIR, or under a DIR no inbox
              rule names: listed, not a mismatch
status is mismatch when mismatched or unrouted is not empty; both exit 0.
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
  --inbox DIR    Also copy the files under DIR, read-only, into inbox.file events. Repeatable.
  --json         Print the result, or the error, as JSON on stdout.
  --routes FILE  Also record the route of each inbox.file event from the routes FILE.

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
event that has none, as FILE's rules give it (see "aits-gw route check
--help" for the file). Nothing is queued or delivered: the route is only
recorded, in gw.db, for route check and for later stages. A route once
recorded is kept when FILE changes. serve reads FILE again when its mtime or
size changes; a FILE it cannot use at start is invalid_input, and later
keeps the rules read before, reported once on stderr.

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
   "schema_version":N}
  serving     a serve holds the lock now
  spooled     events put and not yet recorded
  rejected    spool files serve could not read as an event
  events      events recorded, one per (KIND, --source-id)
  duplicates  later puts of a recorded (KIND, --source-id)
Without --json, one "name: value" line per field.

Exit codes:
  0  Printed.
  1  The spool or database could not be read.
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
