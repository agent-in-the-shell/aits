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

func decisionGroup() *cli.Command {
	return &cli.Command{Name: "decision", Summary: "Keep decisions that wait for the user.",
		Children: []*cli.Command{decisionOpen(), decisionTold(), decisionAnswer(), decisionExecuting(), decisionExecuted(),
			decisionDecline(), decisionWithdraw(), decisionExtend(), decisionShow(), decisionList()}}
}

const decisionDetails = `A decision is a question that waits for the user, kept in gw.db so it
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
  T is a UTC time, 2006-01-02T15:04:05.000000000Z; empty fields are left out.`

// decisionError maps a decision error to an aits-gw error.
func decisionError(err error) error {
	var de errDecision
	if errors.As(err, &de) {
		switch de.code {
		case "invalid_input":
			return cli.UsageError("invalid_input", "%s", de.msg)
		case "decision_not_found":
			return cli.Failure("decision_not_found", "%s", de.msg)
		case "not_open":
			return cli.Failure("not_open", "%s", de.msg)
		case "not_answered":
			return cli.Failure("not_answered", "%s", de.msg)
		case "not_executing":
			return cli.Failure("not_executing", "%s", de.msg)
		case "not_allowed":
			return cli.Failure("not_allowed", "%s", de.msg)
		case "stale_answer":
			return cli.Failure("stale_answer", "%s", de.msg)
		case "extension_limit":
			return cli.Failure("extension_limit", "%s", de.msg)
		}
	}
	return dbError(err)
}

// withDecisionDB is withDB for decision commands.
func withDecisionDB(ctx context.Context, env *cli.Env, fn func(dbHandle) error) (int, error) {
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
		return 0, decisionError(err)
	}
	return 0, nil
}

func printDecision(env *cli.Env, status string, d *Decision) {
	if env.JSON {
		cli.WriteJSON(env.Stdout, map[string]any{"status": status, "decision": d})
		return
	}
	w := env.Stdout
	fmt.Fprintf(w, "status: %s\n", status)
	writeDecision(w, d)
}

func writeDecision(w interface{ Write([]byte) (int, error) }, d *Decision) {
	fmt.Fprintf(w, "%s  %s  owner %s  key %s\n  %s\n", d.ID, d.Status, d.Owner, d.Key, d.Question)
	for _, o := range d.Options {
		mark := " "
		if o.ID == d.Recommendation.Option {
			mark = "*"
		}
		fmt.Fprintf(w, "  %s %s: %s\n", mark, o.ID, o.Label)
	}
	fmt.Fprintf(w, "  why: %s\n", d.Recommendation.Why)
	for _, l := range d.Links {
		fmt.Fprintf(w, "  %s: %s\n", l.Label, l.URL)
	}
	if d.DueAt != "" {
		fmt.Fprintf(w, "  due: %s\n", d.DueAt)
	}
	if d.Answer != nil {
		fmt.Fprintf(w, "  answer: %s %s (by %s via %s at %s)\n", d.Answer.Option, d.Answer.Text, d.Answer.By, d.Answer.Via, d.Answer.At)
	}
	if d.ExecutedAt != "" {
		fmt.Fprintf(w, "  executed: %s %s\n", d.ExecutedAt, d.Result)
	}
}

// pairs parses repeated ID=TEXT values of flag name.
func pairs(name string, values []string) ([][2]string, error) {
	var out [][2]string
	for _, v := range values {
		k, t, ok := strings.Cut(v, "=")
		if !ok || k == "" || strings.TrimSpace(t) == "" {
			return nil, cli.UsageError("invalid_input", "--%s %q is not NAME=TEXT", name, v)
		}
		out = append(out, [2]string{k, t})
	}
	return out, nil
}

func decisionOpen() *cli.Command {
	return &cli.Command{
		Name:    "open",
		Summary: "Open a decision for the user, or update the open one with the same key.",
		Details: decisionDetails + `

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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			owner := cli.NonEmpty(fs, "owner", "The `ROUTE` that owns the decision; required.", "a route")
			key := cli.NonEmpty(fs, "key", "Dedup `KEY`, e.g. lead#I12 (default: a hash of the question).", "a key")
			raisedBy := cli.NonEmpty(fs, "raised-by", "Who raises it, a lead or worker `NAME`; required.", "a name")
			question := cli.NonEmpty(fs, "question", "What the user decides, as `TEXT`; required.", "text")
			opts := cli.NonEmptyList(fs, "option", "An option `ID=LABEL`.", "ID=LABEL")
			recommend := cli.NonEmpty(fs, "recommend", "The recommended option `ID`.", "an option id")
			why := cli.NonEmpty(fs, "why", "Why that is recommended, as `TEXT`; required.", "text")
			links := cli.NonEmptyList(fs, "link", "A related link `LABEL=URL`.", "LABEL=URL")
			due := fs.Duration("due", 0, "Remind after `DURATION`.")
			expires := fs.Duration("expires", 0, "Expire after `DURATION`.")
			executor := cli.NonEmpty(fs, "executor", "The `ROUTE` that carries the answer out (default: --owner).", "a route")
			supersedes := cli.NonEmpty(fs, "supersedes", "The closed decision `ID` this one asks again.", "a decision id")
			item := cli.NonEmpty(fs, "item", "The task `ITEM` it belongs to: it moves with it, and is withdrawn when it closes.", "an item")
			urgent := fs.Bool("urgent", false, "The super-agent tells the user at once, not in the next digest.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "decision open takes no arguments")
				}
				r := openRequest{Owner: *owner, Key: *key, RaisedBy: *raisedBy, Question: *question, Executor: *executor,
					Supersedes: *supersedes, Recommendation: recommendation{*recommend, *why}, Due: *due, Expires: *expires,
					Item: *item, Urgent: *urgent}
				o, err := pairs("option", *opts)
				if err != nil {
					return 0, err
				}
				for _, p := range o {
					r.Options = append(r.Options, option{p[0], p[1]})
				}
				l, err := pairs("link", *links)
				if err != nil {
					return 0, err
				}
				for _, p := range l {
					r.Links = append(r.Links, link{p[0], p[1]})
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, updated, err := openDecision(ctx, db, r, time.Now())
					if err != nil {
						return err
					}
					printDecision(env, map[bool]string{false: "opened", true: "updated"}[updated], d)
					return nil
				})
			}
		},
	}
}

func decisionAnswer() *cli.Command {
	return &cli.Command{
		Name:    "answer",
		Args:    "DECISION",
		Summary: "Record the user's answer and queue it to the executor.",
		Details: `answer records the user's answer to DECISION: one of its options, free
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			opt := cli.NonEmpty(fs, "option", "The chosen option `ID`.", "an option id")
			text := cli.NonEmpty(fs, "text", "The answer in the user's words, as `TEXT`.", "text")
			by := fs.String("by", "user", "Who answered, as a `NAME`.")
			via := fs.String("via", "cli", "How the answer was given, e.g. cli or chat, as a `NAME`.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "answer takes one DECISION")
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, err := answerDecision(ctx, db, args[0], answer{Option: *opt, Text: *text, By: *by, Via: *via}, time.Now())
					if err != nil {
						return err
					}
					printDecision(env, "answered", d)
					return nil
				})
			}
		},
	}
}

func decisionWithdraw() *cli.Command {
	return &cli.Command{
		Name:    "withdraw",
		Args:    "DECISION",
		Summary: "Withdraw a decision that no longer needs the user.",
		Details: `withdraw closes DECISION, untold, told or answered, without carrying it out,
noting --reason.

Output (--json): {"status":"withdrawn","decision":DECISION}.

Exit codes:
  0  Withdrawn.
  1  No such decision, not open, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found, not_open,
schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Who withdraws it, as a `NAME`; required.", "a name")
			reason := cli.NonEmpty(fs, "reason", "Why, as `TEXT`; required.", "text")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "withdraw takes one DECISION")
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, err := withdrawDecision(ctx, db, args[0], *by, *reason, time.Now())
					if err != nil {
						return err
					}
					printDecision(env, "withdrawn", d)
					return nil
				})
			}
		},
	}
}

func decisionExecuted() *cli.Command {
	return &cli.Command{
		Name:    "executed",
		Args:    "DECISION",
		Summary: "Close an executing decision as carried out.",
		Details: `executed closes executing DECISION as executed, with an optional --result
(a link or a line). Mark it executing first, with the answer you read.

Output (--json): {"status":"executed","decision":DECISION}.

Exit codes:
  0  Recorded.
  1  No such decision, not executing, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found,
not_executing, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Who carried it out, as a `NAME`; required.", "a name")
			result := cli.NonEmpty(fs, "result", "The result, a link or a line of `TEXT`.", "text")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "executed takes one DECISION")
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, err := executedDecision(ctx, db, args[0], *by, *result, time.Now())
					if err != nil {
						return err
					}
					printDecision(env, "executed", d)
					return nil
				})
			}
		},
	}
}

func decisionTold() *cli.Command {
	return &cli.Command{
		Name:    "told",
		Args:    "DECISION",
		Summary: "Record that the super-agent told the user of a decision.",
		Details: `told marks untold DECISION told: the super-agent asked the user. Only --by
super-agent may. From then on it can expire; one that would expire within
an hour gets an hour from now.

Output (--json): {"status":"told","decision":DECISION}.

Exit codes:
  0  Recorded.
  1  No such decision, not untold, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found, not_open,
not_allowed, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "super-agent, as a `NAME`; required.", "a name")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "told takes one DECISION")
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, err := toldDecision(ctx, db, args[0], *by, time.Now())
					if err != nil {
						return err
					}
					printDecision(env, "told", d)
					return nil
				})
			}
		},
	}
}

func decisionExecuting() *cli.Command {
	return &cli.Command{
		Name:    "executing",
		Args:    "DECISION",
		Summary: "Mark an answered decision executing, with the answer you read.",
		Details: `executing marks answered DECISION executing by its owner or executor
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Its owner or executor `ROUTE`; required.", "a route")
			seq := fs.Int("seq", 0, "The answer_seq you read, `N`; required.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "executing takes one DECISION")
				}
				if *seq < 1 {
					return 0, cli.UsageError("invalid_input", "--seq N is required: the answer_seq you read")
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, err := executingDecision(ctx, db, args[0], *by, *seq, time.Now())
					if err != nil {
						return err
					}
					printDecision(env, "executing", d)
					return nil
				})
			}
		},
	}
}

func decisionDecline() *cli.Command {
	return &cli.Command{
		Name:    "decline",
		Args:    "DECISION",
		Summary: "Close an answered or executing decision without carrying it out.",
		Details: `decline closes answered or executing DECISION as declined, noting
--reason: its owner or executor (--by) will not carry the answer out, for
example because the user answered no.

Output (--json): {"status":"declined","decision":DECISION}.

Exit codes:
  0  Declined.
  1  No such decision, not answered, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found,
not_answered, not_allowed, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Its owner or executor `ROUTE`; required.", "a route")
			reason := cli.NonEmpty(fs, "reason", "Why, as `TEXT`; required.", "text")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "decline takes one DECISION")
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, err := declineDecision(ctx, db, args[0], *by, *reason, time.Now())
					if err != nil {
						return err
					}
					printDecision(env, "declined", d)
					return nil
				})
			}
		},
	}
}

func decisionExtend() *cli.Command {
	return &cli.Command{
		Name:    "extend",
		Args:    "DECISION",
		Summary: "Move a decision's expiry, with the reason.",
		Details: `extend moves open DECISION's expiry to --expires (a duration from now or an
RFC 3339 time), noting --reason. Only its owner may, as --by, and at most
3 times (extension_limit).

Output (--json): {"status":"extended","decision":DECISION}.

Exit codes:
  0  Extended.
  1  No such decision, not open, not allowed, at the limit, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found, not_open,
not_allowed, extension_limit, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Its owner `ROUTE`; required.", "a route")
			expires := cli.NonEmpty(fs, "expires", "The new expiry, as a `DURATION` from now or an RFC 3339 time; required.", "a time")
			reason := cli.NonEmpty(fs, "reason", "Why, as `TEXT`; required.", "text")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "extend takes one DECISION")
				}
				now := time.Now()
				t, err := parseWhen("expires", *expires, now)
				if err != nil {
					return 0, err
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, err := extendDecision(ctx, db, args[0], *by, *reason, t, now)
					if err != nil {
						return err
					}
					printDecision(env, "extended", d)
					return nil
				})
			}
		},
	}
}

func decisionShow() *cli.Command {
	return &cli.Command{
		Name:    "show",
		Args:    "DECISION",
		Summary: "Show a decision with its history.",
		Details: `show prints DECISION with "history", every change to it, oldest first:
[{"at":T,"by":NAME,"change":{…}}].

Output (--json): {"status":"ok","decision":DECISION}.

Exit codes:
  0  Printed.
  1  No such decision, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); decision_not_found,
schema_too_new, store (exit 1).
`,
		Setup: func(*flag.FlagSet) cli.Runner {
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, cli.UsageError("invalid_input", "show takes one DECISION")
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					d, err := getDecision(ctx, db, args[0], true)
					if err != nil {
						return err
					}
					printDecision(env, "ok", d)
					return nil
				})
			}
		},
	}
}

func decisionList() *cli.Command {
	return &cli.Command{
		Name:    "list",
		Summary: "List decisions, open ones by default.",
		Details: `list prints decisions oldest first: open ones (not closed), or those of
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			status := fs.String("status", "open", "Only decisions in `STATUS`: open (not closed), a status, or all.")
			owner := cli.NonEmpty(fs, "owner", "Only decisions of `ROUTE`.", "a route")
			due := fs.Bool("due", false, "Only open decisions past their due time.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, cli.UsageError("invalid_input", "list takes no arguments")
				}
				switch *status {
				case "open", "all", decUntold, decTold, decAnswered, decExecuting, decExecuted, decDeclined, decWithdrawn, decExpired:
				default:
					return 0, cli.UsageError("invalid_input", "--status %q is not open, all, or a status (untold, told, answered, executing, executed, declined, withdrawn, expired)", *status)
				}
				return withDecisionDB(ctx, env, func(db dbHandle) error {
					list, err := listDecisions(ctx, db, *status, *owner, *due, time.Now())
					if err != nil {
						return err
					}
					if env.JSON {
						cli.WriteJSON(env.Stdout, map[string]any{"status": "ok", "decisions": list})
						return nil
					}
					for _, d := range list {
						writeDecision(env.Stdout, d)
					}
					return nil
				})
			}
		},
	}
}
