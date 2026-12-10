package gw

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/agent-in-the-shell/aits/internal/cli"
)

const deliveryOutput = `{"delivery":"d-…","route":R,"state":"queued|claimed|acked",
   "queued_at":T,"lease_until":T,"claims":N,"released":"T REASON",
   "requires":{KEY:TEXT},"acked_at":T,"acked_how":"ack|done|moved|gone|expired",
   "source_id":…}
  T is a UTC time, 2006-01-02T15:04:05.000000000Z. claims counts the times
  it was claimed; released is the last release, if any.`

func waitCommand() *cli.Command {
	return &cli.Command{
		Name:    "wait",
		Summary: "Claim the oldest queued delivery of a route, waiting until there is one.",
		Details: `wait takes the oldest delivery of --route that is queued, or claimed with
a lease that ran out, claims it for --lease and prints it with its event,
then exits; run it again for the next. With --where KEY=VALUE (repeatable)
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
"event":{"id","kind","source_id","payload","put_at"},"waited_s":N}, where
DELIVERY is:
  ` + deliveryOutput + `
On --timeout: {"status":"timeout"}. Stopped by a signal: {"status":"stopped"}.
Without --json: the delivery's fields, one "name: value" line each, then the
event's payload.

Exit codes:
  0  Delivered, timed out or stopped.
  1  The database could not be read.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			route := cli.NonEmpty(fs, "route", "Claim deliveries of `ROUTE`; required.", "a route")
			whereFlag := cli.NonEmptyList(fs, "where", "Only deliveries whose event payload has `KEY=VALUE`, e.g. pane=w1.", "KEY=VALUE")
			timeout := fs.Duration("timeout", 0, "Give up after `DURATION`; 0 waits until stopped.")
			lease := fs.Duration("lease", DefaultLease, "Claim it for `DURATION`.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "wait takes no arguments")
				}
				if *route == "" {
					return 0, cli.UsageError("invalid_input", "wait needs --route")
				}
				if why := validName(*route); why != "" {
					return 0, cli.UsageError("invalid_input", "--route %q %s", *route, why)
				}
				where, err := parseWhere(*whereFlag)
				if err != nil {
					return 0, err
				}
				if *timeout < 0 || *lease <= 0 {
					return 0, cli.UsageError("invalid_input", "--timeout must be 0 or more and --lease more than 0")
				}
				p, err := resolve(env.Environ)
				if err != nil {
					return 0, dbError(err)
				}
				db, err := openDB(ctx, p.dir)
				if err != nil {
					return 0, dbError(err)
				}
				defer db.Close()
				start := time.Now()
				var deadline <-chan time.Time
				if *timeout > 0 {
					t := time.NewTimer(*timeout)
					defer t.Stop()
					deadline = t.C
				}
				tick := time.NewTicker(pollEvery)
				defer tick.Stop()
				for {
					d, err := claim(ctx, db, *route, where, *lease, time.Now())
					if err != nil && ctx.Err() == nil {
						return 0, dbError(err)
					}
					if d != nil {
						printDelivery(env, "delivered", d, int64(time.Since(start)/time.Second))
						return 0, nil
					}
					select {
					case <-ctx.Done():
						return 0, printStatus(env, "stopped")
					case <-deadline:
						return 0, printStatus(env, "timeout")
					case <-tick.C:
					}
				}
			}
		},
	}
}

func printStatus(env *cli.Env, status string) error {
	if env.JSON {
		cli.WriteJSON(env.Stdout, map[string]string{"status": status})
	} else {
		fmt.Fprintf(env.Stdout, "status: %s\n", status)
	}
	return nil
}

func printDelivery(env *cli.Env, status string, d *delivery, waited int64) {
	if env.JSON {
		out := map[string]any{"status": status, "delivery": d.ID, "route": d.Route, "state": d.State,
			"queued_at": d.QueuedAt, "lease_until": d.LeaseUntil, "claims": d.Claims, "released": d.Released,
			"requires": d.Requires, "acked_at": d.AckedAt, "acked_how": d.AckedHow, "source_id": d.SourceID}
		if d.Event != nil {
			out["event"], out["waited_s"] = d.Event, waited
		}
		cli.WriteJSON(env.Stdout, out)
		return
	}
	w := env.Stdout
	fmt.Fprintf(w, "status: %s\ndelivery: %s\nroute: %s\nstate: %s\nsource_id: %s\nqueued_at: %s\n", status, d.ID, d.Route, d.State, d.SourceID, d.QueuedAt)
	for _, kv := range [][2]string{{"lease_until", d.LeaseUntil}, {"released", d.Released}, {"acked_at", d.AckedAt}, {"acked_how", d.AckedHow}} {
		if kv[1] != "" {
			fmt.Fprintf(w, "%s: %s\n", kv[0], kv[1])
		}
	}
	for k, v := range d.Requires {
		fmt.Fprintf(w, "requires: %s containing %q\n", k, v)
	}
	if d.Event != nil {
		printPayload(w, d.Event)
	}
}

func printPayload(w io.Writer, e *eventView) {
	fmt.Fprintf(w, "kind: %s\nput_at: %s\n", e.Kind, e.PutAt)
	for _, k := range []string{"name", "inbox", "dir", "size", "content_omitted"} {
		if v, ok := e.Payload[k]; ok {
			fmt.Fprintf(w, "%s: %s\n", k, v)
		}
	}
	if c, ok := e.Payload["content"]; ok {
		fmt.Fprintf(w, "content:\n%s\n", c)
	}
}

func ackCommand() *cli.Command {
	return &cli.Command{
		Name:    "ack",
		Args:    "DELIVERY",
		Summary: "Mark a delivery handled.",
		Details: `ack marks DELIVERY, queued or claimed, handled. When the rule that routed it
requires evidence, each required KEY must be given with --evidence
KEY=VALUE, VALUE containing the text the rule names (such as a link's host).
It does not change the inbox: a consumer that files handled files still
does so.

Output (--json): {"status":"acked", the fields of DELIVERY as wait prints
it, without event}.

Exit codes:
  0  Acked.
  1  No such delivery, already acked, or the database failed.
  2  Usage error, invalid input, or evidence missing.

Errors: unknown_flag, invalid_input, missing_evidence (exit 2); not_found,
not_open, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			given := cli.NonEmptyList(fs, "evidence", "Evidence `KEY=VALUE` of the handling, such as a link.", "KEY=VALUE")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "ack takes one DELIVERY")
				}
				evidence := map[string]string{}
				for _, kv := range *given {
					k, v, ok := strings.Cut(kv, "=")
					if !ok || validName(k) != "" || v == "" {
						return 0, cli.UsageError("invalid_input", "--evidence %q is not KEY=VALUE", kv)
					}
					if _, dup := evidence[k]; dup {
						return 0, cli.UsageError("invalid_input", "--evidence %s is given twice", k)
					}
					evidence[k] = v
				}
				return withDB(ctx, env, func(db dbHandle) error {
					d, err := ack(ctx, db, args[0], evidence, time.Now())
					if err != nil {
						return err
					}
					printDelivery(env, "acked", d, 0)
					return nil
				})
			}
		},
	}
}

func releaseCommand() *cli.Command {
	return &cli.Command{
		Name:    "release",
		Args:    "DELIVERY",
		Summary: "Put a claimed delivery back in its queue.",
		Details: `release puts claimed DELIVERY back in its route's queue at once, in its old
place, noting --reason, for the next wait to claim.

Output (--json): {"status":"released", the fields of DELIVERY as wait
prints it, without event}.

Exit codes:
  0  Released.
  1  No such delivery, not claimed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); not_found, not_claimed,
schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			reason := fs.String("reason", "", "Why, noted on the delivery.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "release takes one DELIVERY")
				}
				return withDB(ctx, env, func(db dbHandle) error {
					d, err := release(ctx, db, args[0], *reason, time.Now())
					if err != nil {
						return err
					}
					printDelivery(env, "released", d, 0)
					return nil
				})
			}
		},
	}
}

func queueCommand() *cli.Command {
	return &cli.Command{
		Name:    "queue",
		Summary: "Show the open deliveries of each route.",
		Details: `queue counts the deliveries of each route that are not acked, and with
--route also lists them, oldest first. --where KEY=VALUE (repeatable)
counts only those whose event payload has KEY equal to VALUE. A claim whose lease ran out waits
again: it counts as lease_expired, and its queued_at is in the oldest wait.

Output (--json):
  {"status":"ok","routes":[{"route":R,"queued":N,"claimed":N,
   "lease_expired":N,"oldest_queued_at":T,"oldest_wait_s":N}...],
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			route := cli.NonEmpty(fs, "route", "Only `ROUTE`, listing its deliveries.", "a route")
			whereFlag := cli.NonEmptyList(fs, "where", "Only deliveries whose event payload has `KEY=VALUE`.", "KEY=VALUE")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "queue takes no arguments")
				}
				where, err := parseWhere(*whereFlag)
				if err != nil {
					return 0, err
				}
				return withDB(ctx, env, func(db dbHandle) error {
					res, err := readQueue(ctx, db, *route, where, time.Now())
					if err != nil {
						return err
					}
					if env.JSON {
						cli.WriteJSON(env.Stdout, res)
						return nil
					}
					for _, q := range res.Routes {
						fmt.Fprintf(env.Stdout, "%s: queued %d, claimed %d, lease_expired %d, oldest wait %ds\n",
							q.Route, q.Queued, q.Claimed, q.LeaseExpired, q.OldestWaitS)
					}
					for _, d := range res.Deliveries {
						fmt.Fprintf(env.Stdout, "  %s  %s  %s\n", d.ID, d.State, d.SourceID)
					}
					return nil
				})
			}
		},
	}
}

type dbHandle = *sql.DB

// withDB opens gw.db, runs fn and maps its error to an aits-gw error.
func withDB(ctx context.Context, env *cli.Env, fn func(dbHandle) error) (int, error) {
	p, err := resolve(env.Environ)
	if err != nil {
		return 0, dbError(err)
	}
	db, err := openDB(ctx, p.dir)
	if err != nil {
		return 0, dbError(err)
	}
	defer db.Close()
	if err := fn(db); err != nil {
		var de errDelivery
		if errors.As(err, &de) {
			switch de.code {
			case "missing_evidence":
				return 0, cli.UsageError("missing_evidence", "%s", de.msg)
			case "not_found":
				return 0, cli.Failure("not_found", "%s", de.msg)
			case "not_open":
				return 0, cli.Failure("not_open", "%s", de.msg)
			case "not_claimed":
				return 0, cli.Failure("not_claimed", "%s", de.msg)
			}
		}
		return 0, dbError(err)
	}
	return 0, nil
}
