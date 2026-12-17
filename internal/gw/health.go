package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agent-in-the-shell/aits/internal/cli"
)

// The health check (#203, #196 R13): the last line of notice, for when gw
// itself or whoever should act stops working. aits-gw runs nothing, so it
// does not notify anyone itself: "aits-gw health" checks once and fails
// with unhealthy and one line per incident; run it from the OS scheduler
// under "aits job run gw-health --on-alert PROGRAM -- aits-gw health",
// whose alerts are deduplicated, repeated with backoff and followed by a
// recovery notice. It depends on no agent and on no schedule it watches.

// heartbeatKind is the event a producer puts after each scan, so health
// can tell a producer that stopped from a source with nothing new: payload
// producer (its name) and oldest_unconfirmed_s (how long its oldest event
// not yet confirmed by gw has waited; 0 if none).
const heartbeatKind = "producer.heartbeat"

// healthLimits are health's thresholds.
type healthLimits struct {
	Spool      time.Duration
	Clock      time.Duration
	SuperAgent time.Duration
	Producers  map[string]time.Duration
}

type incident struct {
	Key     string `json:"key"`
	Message string `json:"message"`
}

// checkHealth lists the incidents at now.
func checkHealth(ctx context.Context, p paths, lim healthLimits, now time.Time) ([]incident, error) {
	var list []incident
	add := func(key, format string, a ...any) { list = append(list, incident{key, fmt.Sprintf(format, a...)}) }
	up, err := serving(p)
	if err != nil {
		return nil, err
	}
	if !up {
		add("serve_down", "aits-gw serve is not running")
	}
	names, err := spooled(p.spool)
	if err != nil {
		return nil, err
	}
	if len(names) > 0 {
		if fi, err := os.Stat(filepath.Join(p.spool, names[0])); err == nil && now.Sub(fi.ModTime()) > lim.Spool {
			add("spool_stalled", "%d events wait in the spool, the oldest for %s", len(names), now.Sub(fi.ModTime()).Round(time.Second))
		}
	}
	db, err := openDB(ctx, p.dir)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if up {
		var last string
		err := db.QueryRowContext(ctx, `SELECT value FROM gw_meta WHERE key = 'last_tick'`).Scan(&last)
		t, perr := time.Parse(tsFormat, last)
		switch {
		case errors.Is(err, sql.ErrNoRows) || perr != nil:
			add("clock_stalled", "serve is running but has not ticked")
		case err != nil:
			return nil, err
		case now.Sub(t) > lim.Clock:
			add("clock_stalled", "serve last ticked %s ago", now.Sub(t).Round(time.Second))
		}
	}
	producers := make([]string, 0, len(lim.Producers))
	for name := range lim.Producers {
		producers = append(producers, name)
	}
	slices.Sort(producers)
	for _, name := range producers {
		var raw, put string
		err := db.QueryRowContext(ctx, `SELECT payload, put_at FROM events WHERE kind = ? AND json_extract(payload, '$.producer') = ?
			ORDER BY put_at DESC LIMIT 1`, heartbeatKind, name).Scan(&raw, &put)
		if errors.Is(err, sql.ErrNoRows) {
			add("producer_silent:"+name, "producer %s never sent a heartbeat", name)
			continue
		}
		if err != nil {
			return nil, err
		}
		t, _ := time.Parse(time.RFC3339Nano, put)
		if now.Sub(t) > lim.Producers[name] {
			add("producer_silent:"+name, "producer %s last scanned %s ago", name, now.Sub(t).Round(time.Second))
			continue
		}
		var payload map[string]string
		_ = json.Unmarshal([]byte(raw), &payload)
		var behind int64
		fmt.Sscan(payload["oldest_unconfirmed_s"], &behind)
		if time.Duration(behind)*time.Second > lim.Producers[name] {
			add("producer_behind:"+name, "producer %s has an event unconfirmed for %ds", name, behind)
		}
	}
	var oldest string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MIN(queued_at), '') FROM deliveries
		WHERE route = ? AND role = 'owner' AND state = 'queued'`, superAgent).Scan(&oldest); err != nil {
		return nil, err
	}
	if t, err := time.Parse(tsFormat, oldest); err == nil && now.Sub(t) > lim.SuperAgent {
		add("super_agent_idle", "the super-agent has not claimed a delivery queued %s ago", now.Sub(t).Round(time.Minute))
	}
	esc, err := activeEscalations(ctx, db)
	if err != nil {
		return nil, err
	}
	for _, e := range esc {
		if e.Tiers[e.Tier] == healthTier {
			add("escalated:"+e.Object+":"+e.Reason, "%s: %s since %s; nobody acted", e.Object, e.Reason, e.StartedAt)
		}
	}
	return list, nil
}

func healthCommand() *cli.Command {
	return &cli.Command{
		Name:    "health",
		Summary: "Check once whether gw, its producers and the super-agent are working; fail if not.",
		Details: `health is the last line of notice (#196 R13). It checks once, and fails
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			spool := fs.Duration("spool", 5*time.Minute, "Spooled events may wait `DURATION`.")
			clock := fs.Duration("clock", 5*time.Minute, "serve may go `DURATION` without a tick.")
			sa := fs.Duration("super-agent", 6*time.Hour, "The super-agent's oldest queued delivery may wait `DURATION`.")
			producers := cli.NonEmptyList(fs, "producer", "Watch producer `NAME=DURATION`: its heartbeat interval allowed.", "NAME=DURATION")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "health takes no arguments")
				}
				lim := healthLimits{Spool: *spool, Clock: *clock, SuperAgent: *sa, Producers: map[string]time.Duration{}}
				if *spool <= 0 || *clock <= 0 || *sa <= 0 {
					return 0, cli.UsageError("invalid_input", "--spool, --clock and --super-agent must be positive")
				}
				for _, kv := range *producers {
					name, v, ok := strings.Cut(kv, "=")
					d, err := time.ParseDuration(v)
					if !ok || validName(name) != "" || err != nil || d <= 0 {
						return 0, cli.UsageError("invalid_input", "--producer %q is not NAME=DURATION", kv)
					}
					lim.Producers[name] = d
				}
				p, err := resolve(env.Environ)
				if err != nil {
					return 0, dbError(err)
				}
				list, err := checkHealth(ctx, p, lim, time.Now())
				if err != nil {
					return 0, dbError(err)
				}
				if len(list) > 0 {
					msgs := make([]string, len(list))
					for i, in := range list {
						msgs[i] = in.Key + ": " + in.Message
					}
					return 0, cli.Failure("unhealthy", "%s", strings.Join(msgs, "; "))
				}
				if env.JSON {
					cli.WriteJSON(env.Stdout, map[string]any{"status": "ok", "incidents": []incident{}})
				} else {
					fmt.Fprintln(env.Stdout, "status: ok")
				}
				return 0, nil
			}
		},
	}
}
