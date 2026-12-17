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

const deliveryOutput = `{"delivery":"d-…|f-…","route":R,"role":"owner|fyi",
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
  urgent and empty fields are left out.`

func waitCommand() *cli.Command {
	return &cli.Command{
		Name:    "wait",
		Summary: "Claim the oldest queued delivery of a route, waiting until there is one.",
		Details: `wait takes the next delivery of --route that is queued, or claimed with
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
			overdue := fs.Duration("overdue", DefaultOverdue, "Hand out deliveries that waited longer than `DURATION` first, before urgent ones.")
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
				if *timeout < 0 || *lease <= 0 || *overdue <= 0 {
					return 0, cli.UsageError("invalid_input", "--timeout must be 0 or more, and --lease and --overdue more than 0")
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
					d, err := claim(ctx, db, *route, where, *lease, *overdue, time.Now())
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
		out := map[string]any{"status": status, "delivery": d.ID, "route": d.Route, "role": d.Role, "state": d.State,
			"version": d.Version, "queued_at": d.QueuedAt, "lease_until": d.LeaseUntil, "claims": d.Claims, "released": d.Released,
			"requires": d.Requires, "acked_at": d.AckedAt, "acked_how": d.AckedHow, "source_id": d.SourceID}
		if d.Urgent {
			out["urgent"] = true
		}
		if d.FollowUp != nil {
			out["follow_up"] = d.FollowUp
		}
		out["failures"] = d.Failures
		for k, v := range map[string]string{"cooldown_until": d.Cooldown, "handover": d.Handover, "anomaly_item": d.Anomaly} {
			if v != "" {
				out[k] = v
			}
		}
		if len(d.Hops) > 0 {
			out["hops"] = d.Hops
		}
		if d.Event != nil {
			out["event"], out["waited_s"] = d.Event, waited
			if d.Token != "" {
				out["token"] = d.Token
			}
		}
		cli.WriteJSON(env.Stdout, out)
		return
	}
	w := env.Stdout
	fmt.Fprintf(w, "status: %s\ndelivery: %s\nroute: %s\nrole: %s\nstate: %s\nversion: %d\nsource_id: %s\nqueued_at: %s\n",
		status, d.ID, d.Route, d.Role, d.State, d.Version, d.SourceID, d.QueuedAt)
	token := ""
	if d.Event != nil {
		token = d.Token
	}
	for _, kv := range [][2]string{{"token", token}, {"lease_until", d.LeaseUntil}, {"released", d.Released}, {"acked_at", d.AckedAt}, {"acked_how", d.AckedHow}} {
		if kv[1] != "" {
			fmt.Fprintf(w, "%s: %s\n", kv[0], kv[1])
		}
	}
	for k, v := range d.FollowUp {
		fmt.Fprintf(w, "follow_up: %s %s\n", k, v)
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
		Details: `ack marks owner DELIVERY, queued or claimed, handled. When the rule that routed it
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			given := cli.NonEmptyList(fs, "evidence", "Evidence `KEY=VALUE` of the handling, such as a link.", "KEY=VALUE")
			item := cli.NonEmpty(fs, "follow-up", "The `ITEM` that carries the work on.", "an item")
			none := cli.NonEmpty(fs, "no-follow-up", "Nothing carries the work on, because `REASON`.", "a reason")
			executing := cli.NonEmpty(fs, "executing", "Mark `DECISION` executing in the same step; it becomes the follow-up.", "a decision")
			seq := fs.Int("seq", 0, "With --executing: the answer_seq you read, `N`.")
			k := checkFlags(fs)
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "ack takes one DELIVERY")
				}
				if *item != "" && *none != "" || *executing != "" && (*item != "" || *none != "") {
					return 0, cli.UsageError("invalid_input", "give one of --follow-up, --no-follow-up and --executing")
				}
				if (*executing != "") != (*seq > 0) {
					return 0, cli.UsageError("invalid_input", "--executing DECISION goes with --seq N, the answer_seq you read")
				}
				if *k.version < 0 {
					return 0, cli.UsageError("invalid_input", "--version must be 1 or more")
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
					var d *delivery
					var err error
					if *executing != "" {
						d, err = ackExecuting(ctx, db, args[0], evidence, *executing, *seq, k.check(), time.Now())
					} else {
						d, err = ack(ctx, db, args[0], evidence, followUp{*item, *none}, k.check(), time.Now())
					}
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
		Details: `release puts claimed DELIVERY back in its route's queue, in its old place,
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			reason := fs.String("reason", "", "Why, noted on the delivery.")
			cooldown := fs.Duration("cooldown", releaseCooldown, "Hand it out again only after `DURATION`.")
			k := checkFlags(fs)
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "release takes one DELIVERY")
				}
				if *k.version < 0 || *cooldown < 0 {
					return 0, cli.UsageError("invalid_input", "--version must be 1 or more and --cooldown 0 or more")
				}
				return withDB(ctx, env, func(db dbHandle) error {
					d, err := release(ctx, db, args[0], *reason, *cooldown, k.check(), time.Now())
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
		Details: `queue counts the deliveries of each route that are not acked or read, and with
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
						fmt.Fprintf(env.Stdout, "%s: queued %d, claimed %d, lease_expired %d, unread %d, anomaly %d, oldest wait %ds\n",
							q.Route, q.Queued, q.Claimed, q.LeaseExpired, q.Unread, q.Anomaly, q.OldestWaitS)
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
			case "not_owner":
				return 0, cli.Failure("not_owner", "%s", de.msg)
			case "stale_version":
				return 0, cli.Failure("stale_version", "%s", de.msg)
			case "stale_token":
				return 0, cli.Failure("stale_token", "%s", de.msg)
			case "invalid_input":
				return 0, cli.UsageError("invalid_input", "%s", de.msg)
			case "already_owned":
				return 0, cli.Failure("already_owned", "%s", de.msg)
			case "already_held":
				return 0, cli.Failure("already_held", "%s", de.msg)
			case "hop_limit":
				return 0, cli.Failure("hop_limit", "%s", de.msg)
			case "not_anomaly":
				return 0, cli.Failure("not_anomaly", "%s", de.msg)
			case "not_allowed":
				return 0, cli.Failure("not_allowed", "%s", de.msg)
			}
		}
		var dec errDecision
		if errors.As(err, &dec) {
			return 0, decisionError(err)
		}
		return 0, dbError(err)
	}
	return 0, nil
}

// checkFlagSet holds --version and --token of ack and release.
type checkFlagSet struct {
	version *int
	token   *string
}

func checkFlags(fs *flag.FlagSet) checkFlagSet {
	return checkFlagSet{
		version: fs.Int("version", 0, "Refuse unless the delivery is still at version `N`."),
		token:   fs.String("token", "", "Refuse unless the delivery is still claimed with `TOKEN`, as wait printed it."),
	}
}

func (k checkFlagSet) check() stepCheck { return stepCheck{*k.version, *k.token} }

func forwardCommand() *cli.Command {
	return &cli.Command{
		Name:    "forward",
		Args:    "DELIVERY",
		Summary: "Hand a claimed delivery to the route that should own it.",
		Details: `forward closes claimed owner DELIVERY as forwarded, noting --reason, and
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			to := cli.NonEmpty(fs, "to", "The `ROUTE` that should own it; required.", "a route")
			reason := cli.NonEmpty(fs, "reason", "Why, as `TEXT`; required.", "text")
			k := checkFlags(fs)
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "forward takes one DELIVERY")
				}
				if *k.version < 0 {
					return 0, cli.UsageError("invalid_input", "--version must be 1 or more")
				}
				return withDB(ctx, env, func(db dbHandle) error {
					from, target, err := forward(ctx, db, args[0], *to, *reason, k.check(), time.Now())
					if err != nil {
						return err
					}
					if env.JSON {
						cli.WriteJSON(env.Stdout, map[string]any{"status": "forwarded", "delivery": from, "to": target})
						return nil
					}
					fmt.Fprintf(env.Stdout, "status: forwarded\ndelivery: %s\nto: %s %s\n", from.ID, target.Route, target.ID)
					return nil
				})
			}
		},
	}
}

func resolveCommand() *cli.Command {
	return &cli.Command{
		Name:    "resolve",
		Args:    "DELIVERY",
		Summary: "Take a delivery out of anomaly: put it back, forward it, or close it.",
		Details: `resolve is the super-agent's way out for DELIVERY in anomaly (it failed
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "super-agent, as a `NAME`; required.", "a name")
			requeue := fs.Bool("requeue", false, "Put it back in its queue.")
			to := cli.NonEmpty(fs, "to", "Forward it to `ROUTE`.", "a route")
			reason := cli.NonEmpty(fs, "reason", "With --to: why, as `TEXT`.", "text")
			item := cli.NonEmpty(fs, "follow-up", "Close it; `ITEM` carries the work on.", "an item")
			none := cli.NonEmpty(fs, "no-follow-up", "Close it; nothing carries it on, because `REASON`.", "a reason")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "resolve takes one DELIVERY")
				}
				how, n := "", 0
				for name, on := range map[string]bool{"requeue": *requeue, "forward": *to != "", "close": *item != "" || *none != ""} {
					if on {
						how, n = name, n+1
					}
				}
				if n != 1 || *item != "" && *none != "" {
					return 0, cli.UsageError("invalid_input", "give one of --requeue, --to, --follow-up or --no-follow-up")
				}
				if how == "forward" && *reason == "" {
					return 0, cli.UsageError("invalid_input", "--to needs --reason")
				}
				return withDB(ctx, env, func(db dbHandle) error {
					d, err := resolveAnomaly(ctx, db, args[0], *by, how, *to, *reason, followUp{*item, *none}, time.Now())
					if err != nil {
						return err
					}
					printDelivery(env, "resolved", d, 0)
					return nil
				})
			}
		},
	}
}
