package gw

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/agent-in-the-shell/aits/internal/cli"
)

// listedEvent is one event as "event list" prints it (#192): what a
// producer needs to reconcile what it put with what aits-gw recorded,
// without reading gw.db, whose schema is aits-gw's own (P7).
type listedEvent struct {
	ID         string            `json:"id"`
	Kind       string            `json:"kind"`
	SourceID   string            `json:"source_id"`
	Payload    map[string]string `json:"payload,omitempty"`
	PutAt      string            `json:"put_at"`
	IngestedAt string            `json:"ingested_at"`
	Seen       int               `json:"seen"`
	Route      string            `json:"route"`
	Note       string            `json:"note,omitempty"`
}

// eventFilter selects events for "event list".
type eventFilter struct {
	kinds    []string
	prefix   string
	where    map[string]string
	since    time.Time
	limit    int
	noFields bool
}

// listEvents returns the events f selects, oldest put first, at most f.limit
// of them, and whether more were left out.
func listEvents(ctx context.Context, db dbHandle, f eventFilter) ([]listedEvent, bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT e.id, e.kind, e.source_id, e.payload, e.put_at, e.ingested_at, e.seen,
		COALESCE(r.route, ''), COALESCE(r.note, '') FROM events e LEFT JOIN event_routes r ON r.event_id = e.id
		WHERE (? = '' OR substr(e.kind, 1, length(?)) = ?) ORDER BY e.put_at, e.id`, f.prefix, f.prefix, f.prefix)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []listedEvent{}
	for rows.Next() {
		var e listedEvent
		var raw string
		if err := rows.Scan(&e.ID, &e.Kind, &e.SourceID, &raw, &e.PutAt, &e.IngestedAt, &e.Seen, &e.Route, &e.Note); err != nil {
			return nil, false, err
		}
		if len(f.kinds) > 0 && !contains(f.kinds, e.Kind) {
			continue
		}
		if !f.since.IsZero() {
			if t, err := time.Parse(time.RFC3339Nano, e.PutAt); err == nil && t.Before(f.since) {
				continue
			}
		}
		if err := json.Unmarshal([]byte(raw), &e.Payload); err != nil {
			return nil, false, fmt.Errorf("event %s: %w", e.ID, err)
		}
		if !matches(e.Payload, f.where) {
			continue
		}
		if f.noFields {
			e.Payload = nil
		}
		if len(out) == f.limit {
			return out, true, rows.Err()
		}
		out = append(out, e)
	}
	return out, false, rows.Err()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// matches reports whether payload holds every KEY=VALUE of where.
func matches(payload, where map[string]string) bool {
	for k, v := range where {
		if got, ok := payload[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// parseWhere reads repeated --where KEY=VALUE flags.
func parseWhere(given []string) (map[string]string, error) {
	where := map[string]string{}
	for _, kv := range given {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || validName(k) != "" {
			return nil, cli.UsageError("invalid_input", "--where %q is not KEY=VALUE", kv)
		}
		if _, dup := where[k]; dup {
			return nil, cli.UsageError("invalid_input", "--where %s is given twice", k)
		}
		where[k] = v
	}
	return where, nil
}

func eventList() *cli.Command {
	return &cli.Command{
		Name:    "list",
		Summary: "List recorded events, oldest first.",
		Details: `list prints the events gw.db holds, oldest put first, with their route.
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			kinds := cli.NonEmptyList(fs, "kind", "Only events of `KIND`.", "a kind")
			prefix := cli.NonEmpty(fs, "kind-prefix", "Only kinds starting with `PREFIX`, e.g. pane.", "a prefix")
			where := cli.NonEmptyList(fs, "where", "Only events whose payload has `KEY=VALUE`.", "KEY=VALUE")
			since := fs.Duration("since", 0, "Only events put in the last `DURATION`; 0 is all.")
			limit := fs.Int("limit", 1000, "Print at most `N` events.")
			noPayload := fs.Bool("no-payload", false, "Leave out each event's payload.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "event list takes no arguments")
				}
				if *since < 0 || *limit < 1 {
					return 0, cli.UsageError("invalid_input", "--since must be 0 or more and --limit at least 1")
				}
				for _, k := range *kinds {
					if why := validName(k); why != "" {
						return 0, cli.UsageError("invalid_input", "--kind %q %s", k, why)
					}
				}
				w, err := parseWhere(*where)
				if err != nil {
					return 0, err
				}
				f := eventFilter{kinds: *kinds, prefix: *prefix, where: w, limit: *limit, noFields: *noPayload}
				if *since > 0 {
					f.since = time.Now().Add(-*since)
				}
				return withDB(ctx, env, func(db dbHandle) error {
					list, truncated, err := listEvents(ctx, db, f)
					if err != nil {
						return err
					}
					if env.JSON {
						cli.WriteJSON(env.Stdout, map[string]any{"status": "ok", "events": list, "truncated": truncated})
						return nil
					}
					for _, e := range list {
						fmt.Fprintf(env.Stdout, "%s  %s  %s  %s\n", e.PutAt, e.Kind, e.SourceID, e.Route)
					}
					if truncated {
						fmt.Fprintf(env.Stdout, "(more than %d; raise --limit)\n", *limit)
					}
					return nil
				})
			}
		},
	}
}
