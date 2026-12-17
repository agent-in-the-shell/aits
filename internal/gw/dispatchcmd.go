package gw

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/agent-in-the-shell/aits/internal/cli"
)

func dispatchGroup() *cli.Command {
	return &cli.Command{Name: "dispatch", Summary: "Record each step a worker is told to do, so a restart neither repeats nor drops it.",
		Children: []*cli.Command{dispatchRecord(), dispatchSent(), dispatchVerify(), dispatchShow(), dispatchList()}}
}

const dispatchDetails = `A dispatch record is one step a worker is told to do, on a task item or a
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
  T is a UTC time, 2006-01-02T15:04:05.000000000Z; empty fields are left out.`

func dispatchError(err error) error {
	var de errDispatch
	if errors.As(err, &de) {
		switch de.code {
		case "invalid_input":
			return cli.UsageError("invalid_input", "%s", de.msg)
		case "dispatch_not_found":
			return cli.Failure("dispatch_not_found", "%s", de.msg)
		case "not_open":
			return cli.Failure("not_open", "%s", de.msg)
		case "not_allowed":
			return cli.Failure("not_allowed", "%s", de.msg)
		}
	}
	return itemError(err)
}

func withDispatchDB(ctx context.Context, env *cli.Env, fn func(dbHandle) error) (int, error) {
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
		return 0, dispatchError(err)
	}
	return 0, nil
}

func printDispatch(env *cli.Env, out map[string]any, d *Dispatch) {
	if env.JSON {
		out["dispatch"] = d
		cli.WriteJSON(env.Stdout, out)
		return
	}
	for k, v := range out {
		fmt.Fprintf(env.Stdout, "%s: %v\n", k, v)
	}
	fmt.Fprintf(env.Stdout, "%s  %s  %s  worker %s  on %s (%s)\n", d.ID, d.Status, d.Outcome, d.Worker, d.Object, d.Owner)
}

func dispatchRecord() *cli.Command {
	return &cli.Command{
		Name:    "record",
		Summary: "Record a step before telling a worker to do it.",
		Details: dispatchDetails + `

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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			item := cli.NonEmpty(fs, "item", "The task `ITEM` or decision the step is for; required.", "an item")
			worker := cli.NonEmpty(fs, "worker", "The worker `NAME`; required.", "a name")
			step := cli.NonEmpty(fs, "step", "What the step is, as `TEXT`.", "text")
			by := cli.NonEmpty(fs, "by", "The item's owner `ROUTE`; required.", "a route")
			ackID := cli.NonEmpty(fs, "ack", "Ack owner `DELIVERY` in the same transaction.", "a delivery")
			token := fs.String("token", "", "With --ack: the claim's `TOKEN`.")
			dver := fs.Int("delivery-version", 0, "With --ack: refuse unless the delivery is at version `N`.")
			given := cli.NonEmptyList(fs, "evidence", "With --ack: evidence `KEY=VALUE`.", "KEY=VALUE")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := noArgs("dispatch record", args); err != nil {
					return 0, err
				}
				if *item == "" || *worker == "" || *by == "" {
					return 0, cli.UsageError("invalid_input", "dispatch record needs --item, --worker and --by")
				}
				evidence, err := parseEvidence(*given)
				if err != nil {
					return 0, err
				}
				if *ackID == "" && (*token != "" || *dver != 0 || len(evidence) > 0) {
					return 0, cli.UsageError("invalid_input", "--token, --delivery-version and --evidence go with --ack")
				}
				r := dispatchRequest{Object: *item, Worker: *worker, Step: *step, By: *by, Ack: *ackID,
					AckCheck: stepCheck{*dver, *token}, Evidence: evidence}
				return withDispatchDB(ctx, env, func(db dbHandle) error {
					d, err := recordDispatch(ctx, db, r, time.Now())
					if err != nil {
						return err
					}
					printDispatch(env, map[string]any{"status": "recorded"}, d)
					return nil
				})
			}
		},
	}
}

func dispatchSent() *cli.Command {
	return &cli.Command{
		Name:    "sent",
		Args:    "DISPATCH",
		Summary: "Confirm the worker got the step.",
		Details: `sent marks preparing DISPATCH sent: its owner (--by) saw the worker take the
step. A worker event carrying the id does the same by itself.

Output (--json): {"status":"sent","dispatch":DISPATCH}.

Exit codes:
  0  Marked.
  1  No such dispatch, not preparing, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); dispatch_not_found, not_open,
not_allowed, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "The owner `ROUTE`; required.", "a route")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "dispatch sent takes one DISPATCH")
				}
				return withDispatchDB(ctx, env, func(db dbHandle) error {
					d, err := sentDispatch(ctx, db, args[0], *by, time.Now())
					if err != nil {
						return err
					}
					printDispatch(env, map[string]any{"status": "sent"}, d)
					return nil
				})
			}
		},
	}
}

func dispatchVerify() *cli.Command {
	return &cli.Command{
		Name:    "verify",
		Args:    "DISPATCH",
		Summary: "After a restart, find out what became of a preparing step.",
		Details: `verify is for an owner that restarted with DISPATCH still preparing: it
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "The owner `ROUTE`; required.", "a route")
			seen := cli.NonEmpty(fs, "seen-until", "The producer's confirmed position, an RFC 3339 `TIME`; required.", "a time")
			alive := fs.Bool("worker-alive", false, "The worker exists.")
			gone := fs.Bool("worker-gone", false, "The worker does not exist.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "dispatch verify takes one DISPATCH")
				}
				if *alive == *gone {
					return 0, cli.UsageError("invalid_input", "give one of --worker-alive and --worker-gone")
				}
				t, err := time.Parse(time.RFC3339, *seen)
				if err != nil {
					return 0, cli.UsageError("invalid_input", "--seen-until %q is not an RFC 3339 time", *seen)
				}
				return withDispatchDB(ctx, env, func(db dbHandle) error {
					d, verdict, err := verifyDispatch(ctx, db, args[0], *by, t, *alive, time.Now())
					if err != nil {
						return err
					}
					printDispatch(env, map[string]any{"status": "ok", "verdict": verdict}, d)
					return nil
				})
			}
		},
	}
}

func dispatchShow() *cli.Command {
	return &cli.Command{
		Name:    "show",
		Args:    "DISPATCH",
		Summary: "Show one dispatch record.",
		Details: `show prints DISPATCH.

Output (--json): {"status":"ok","dispatch":DISPATCH}.

Exit codes:
  0  Shown.
  1  No such dispatch, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); dispatch_not_found,
schema_too_new, store (exit 1).
`,
		Setup: func(*flag.FlagSet) cli.Runner {
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "dispatch show takes one DISPATCH")
				}
				return withDispatchDB(ctx, env, func(db dbHandle) error {
					d, err := getDispatch(ctx, db, args[0])
					if err != nil {
						return err
					}
					printDispatch(env, map[string]any{"status": "ok"}, d)
					return nil
				})
			}
		},
	}
}

func dispatchList() *cli.Command {
	return &cli.Command{
		Name:    "list",
		Summary: "List dispatch records.",
		Details: `list prints the dispatches of --item (every one without it), newest first;
--active keeps the preparing and sent ones.

Output (--json): {"status":"ok","dispatches":[DISPATCH...]}.

Exit codes:
  0  Listed.
  1  The database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			item := cli.NonEmpty(fs, "item", "Only those of `ITEM`.", "an item")
			active := fs.Bool("active", false, "Only preparing and sent ones.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := noArgs("dispatch list", args); err != nil {
					return 0, err
				}
				return withDispatchDB(ctx, env, func(db dbHandle) error {
					list, err := listDispatches(ctx, db, *item, *active)
					if err != nil {
						return err
					}
					if env.JSON {
						cli.WriteJSON(env.Stdout, map[string]any{"status": "ok", "dispatches": list})
						return nil
					}
					for _, d := range list {
						fmt.Fprintf(env.Stdout, "%s  %s  %s  worker %s  on %s\n", d.ID, d.Status, d.Outcome, d.Worker, d.Object)
					}
					return nil
				})
			}
		},
	}
}
