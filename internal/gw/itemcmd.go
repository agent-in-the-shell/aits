package gw

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/agent-in-the-shell/aits/internal/cli"
)

func itemGroup() *cli.Command {
	return &cli.Command{Name: "item", Summary: "Keep task items that outlive agents, and send their results to whoever waits.",
		Children: []*cli.Command{itemOpenCommand(), itemShow(), itemList(), itemClose("done", itemDone, "result"),
			itemClose("reject", itemRejected, "reason"), itemClose("fail", itemFailed, "reason"),
			itemClose("withdraw", itemWithdrawn, "reason"), itemExtend(), itemTransfer(), itemMerge(), itemRelayed()}}
}

const itemDetails = `A task item is work that has to outlive an agent's conversation: what a lead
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
  T is a UTC time, 2006-01-02T15:04:05.000000000Z; empty fields are left out.`

// itemError maps an item or delivery error to an aits-gw error.
func itemError(err error) error {
	var ie errItem
	if errors.As(err, &ie) {
		switch ie.code {
		case "invalid_input":
			return cli.UsageError("invalid_input", "%s", ie.msg)
		case "item_not_found":
			return cli.Failure("item_not_found", "%s", ie.msg)
		case "not_open":
			return cli.Failure("not_open", "%s", ie.msg)
		case "not_allowed":
			return cli.Failure("not_allowed", "%s", ie.msg)
		case "stale_version":
			return cli.Failure("stale_version", "%s", ie.msg)
		case "extension_limit":
			return cli.Failure("extension_limit", "%s", ie.msg)
		}
	}
	var de errDelivery
	if errors.As(err, &de) {
		switch de.code {
		case "missing_evidence":
			return cli.UsageError("missing_evidence", "%s", de.msg)
		case "not_found":
			return cli.Failure("not_found", "%s", de.msg)
		case "not_owner":
			return cli.Failure("not_owner", "%s", de.msg)
		case "stale_token":
			return cli.Failure("stale_token", "%s", de.msg)
		}
	}
	return dbError(err)
}

func withItemDB(ctx context.Context, env *cli.Env, fn func(dbHandle) error) (int, error) {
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
		return 0, itemError(err)
	}
	return 0, nil
}

func printItem(env *cli.Env, status string, it *Item) {
	if env.JSON {
		cli.WriteJSON(env.Stdout, map[string]any{"status": status, "item": it})
		return
	}
	fmt.Fprintf(env.Stdout, "status: %s\n", status)
	writeItem(env.Stdout, it)
}

func writeItem(w io.Writer, it *Item) {
	fmt.Fprintf(w, "%s  %s  v%d  owner %s  key %s\n  %s\n  opener %s  due %s\n", it.ID, it.Status, it.Version,
		it.Owner, it.Key, it.Title, it.Opener, it.DueAt)
	if len(it.Followers) > 0 {
		fmt.Fprintf(w, "  followers: %s\n", strings.Join(it.Followers, " "))
	}
	if it.Result != "" {
		fmt.Fprintf(w, "  result: %s\n", it.Result)
	}
	if it.MergedInto != "" {
		fmt.Fprintf(w, "  merged into: %s\n", it.MergedInto)
	}
	if it.ToRelay {
		fmt.Fprintf(w, "  to relay to the user\n")
	}
}

// parseWhen reads a time as a duration from now (48h) or an RFC 3339 time.
func parseWhen(flagName, s string, now time.Time) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return now.Add(d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, cli.UsageError("invalid_input", "--%s %q is neither a duration such as 48h nor an RFC 3339 time", flagName, s)
}

func noArgs(name string, args []string) error {
	if len(args) != 0 {
		return cli.UsageError("invalid_input", "%s takes no arguments", name)
	}
	return nil
}

func oneItem(name string, args []string) error {
	if len(args) != 1 {
		return cli.UsageError("invalid_input", "%s takes one ITEM", name)
	}
	return nil
}

func needVersion(v int) error {
	if v < 1 {
		return cli.UsageError("invalid_input", "--version N is required: the version you read")
	}
	return nil
}

func itemOpenCommand() *cli.Command {
	return &cli.Command{
		Name:    "open",
		Summary: "Open a task item, or retrieve the open one with the same owner and key.",
		Details: itemDetails + `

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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			owner := cli.NonEmpty(fs, "owner", "The `ROUTE` that owns the item; required.", "a route")
			key := cli.NonEmpty(fs, "key", "Dedup `KEY`: kind, action and object, e.g. task:fix:job-x; required.", "a key")
			title := cli.NonEmpty(fs, "title", "What is to be done, as `TEXT`; required.", "text")
			by := cli.NonEmpty(fs, "by", "Who opens it: a route `NAME`, user or gw; required.", "a name")
			due := cli.NonEmpty(fs, "due", "When it is due, as a `DURATION` from now or an RFC 3339 time; required.", "a time")
			remind := cli.NonEmpty(fs, "remind", "When to remind its owner, as a `DURATION` or time before --due.", "a time")
			events := cli.NonEmptyList(fs, "event", "A related `EVENT_ID`.", "an event id")
			ackID := cli.NonEmpty(fs, "ack", "Ack owner `DELIVERY` in the same transaction.", "a delivery")
			token := fs.String("token", "", "With --ack: the claim's `TOKEN`.")
			dver := fs.Int("delivery-version", 0, "With --ack: refuse unless the delivery is at version `N`.")
			given := cli.NonEmptyList(fs, "evidence", "With --ack: evidence `KEY=VALUE`.", "KEY=VALUE")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := noArgs("item open", args); err != nil {
					return 0, err
				}
				now := time.Now()
				d, err := parseWhen("due", *due, now)
				if err != nil {
					return 0, err
				}
				rm, err := parseWhen("remind", *remind, now)
				if err != nil {
					return 0, err
				}
				evidence, err := parseEvidence(*given)
				if err != nil {
					return 0, err
				}
				if *ackID == "" && (*token != "" || *dver != 0 || len(evidence) > 0) {
					return 0, cli.UsageError("invalid_input", "--token, --delivery-version and --evidence go with --ack")
				}
				r := openItemRequest{Owner: *owner, Key: *key, Title: *title, By: *by, Due: d, Remind: rm,
					Events: *events, Ack: *ackID, AckCheck: stepCheck{*dver, *token}, Evidence: evidence}
				return withItemDB(ctx, env, func(db dbHandle) error {
					it, retrieved, err := openItem(ctx, db, r, now)
					if err != nil {
						return err
					}
					printItem(env, map[bool]string{false: "opened", true: "retrieved"}[retrieved], it)
					return nil
				})
			}
		},
	}
}

// parseEvidence reads repeated --evidence KEY=VALUE.
func parseEvidence(given []string) (map[string]string, error) {
	evidence := map[string]string{}
	for _, kv := range given {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || validName(k) != "" || v == "" {
			return nil, cli.UsageError("invalid_input", "--evidence %q is not KEY=VALUE", kv)
		}
		if _, dup := evidence[k]; dup {
			return nil, cli.UsageError("invalid_input", "--evidence %s is given twice", k)
		}
		evidence[k] = v
	}
	return evidence, nil
}

func itemShow() *cli.Command {
	return &cli.Command{
		Name:    "show",
		Args:    "ITEM",
		Summary: "Show one task item.",
		Details: `show prints ITEM; --history adds every change to it.

Output (--json): {"status":"ok","item":ITEM}; ITEM as in "aits-gw item open
--help".

Exit codes:
  0  Shown.
  1  No such item, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found,
schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			history := fs.Bool("history", false, "Add the item's history.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := oneItem("item show", args); err != nil {
					return 0, err
				}
				return withItemDB(ctx, env, func(db dbHandle) error {
					it, err := getItem(ctx, db, args[0], *history)
					if err != nil {
						return err
					}
					printItem(env, "ok", it)
					return nil
				})
			}
		},
	}
}

func itemList() *cli.Command {
	return &cli.Command{
		Name:    "list",
		Summary: "List task items.",
		Details: `list prints the items with --status (open, the default; closed; all),
newest first, narrowed by --owner and --opener. --to-relay lists only the
results the super-agent still has to tell the user.

Output (--json): {"status":"ok","items":[ITEM...]}; ITEM as in "aits-gw item
open --help".

Exit codes:
  0  Listed.
  1  The database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			status := fs.String("status", "open", "Which items: `STATUS` open, closed or all.")
			owner := cli.NonEmpty(fs, "owner", "Only items owned by `ROUTE`.", "a route")
			opener := cli.NonEmpty(fs, "opener", "Only items opened by `NAME`.", "a name")
			toRelay := fs.Bool("to-relay", false, "Only results still to relay to the user.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := noArgs("item list", args); err != nil {
					return 0, err
				}
				return withItemDB(ctx, env, func(db dbHandle) error {
					list, err := listItems(ctx, db, *status, *owner, *opener, *toRelay)
					if err != nil {
						return err
					}
					if env.JSON {
						cli.WriteJSON(env.Stdout, map[string]any{"status": "ok", "items": list})
						return nil
					}
					for _, it := range list {
						writeItem(env.Stdout, it)
					}
					return nil
				})
			}
		},
	}
}

func itemClose(name, status, textName string) *cli.Command {
	who, summary := "its owner", map[string]string{
		"done":     "Close a task item as done, with its result.",
		"reject":   "Close a task item its owner will not do, with the reason.",
		"fail":     "Close a task item its owner could not do, with the reason.",
		"withdraw": "Withdraw a task item nobody needs any more, with the reason.",
	}[name]
	if name == "withdraw" {
		who = `its opener (the super-agent for an item the user opened)`
	}
	return &cli.Command{
		Name:    name,
		Args:    "ITEM",
		Summary: summary,
		Details: name + ` closes open ITEM as ` + status + ` with --` + textName + `. Only ` + who + `
may, as --by. The result goes to the owner, the opener and the followers,
except --by, as item.result events.

Output (--json): {"status":"` + status + `","item":ITEM}; ITEM as in "aits-gw
item open --help".

Exit codes:
  0  Closed.
  1  No such item, not open, not allowed, stale, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Who closes it, as a route `NAME`; required.", "a name")
			text := cli.NonEmpty(fs, textName, "The "+textName+", as `TEXT`; required.", "text")
			version := fs.Int("version", 0, "The item's version you read, `N`; required.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := oneItem("item "+name, args); err != nil {
					return 0, err
				}
				if err := needVersion(*version); err != nil {
					return 0, err
				}
				return withItemDB(ctx, env, func(db dbHandle) error {
					it, err := closeItem(ctx, db, args[0], status, *by, *text, *version, time.Now())
					if err != nil {
						return err
					}
					printItem(env, status, it)
					return nil
				})
			}
		},
	}
}

func itemExtend() *cli.Command {
	return &cli.Command{
		Name:    "extend",
		Args:    "ITEM",
		Summary: "Move a task item's due time, with the reason.",
		Details: `extend moves open ITEM's due time to --due, noting --reason. Only its owner
may, as --by, and at most 3 times; after that it fails with
extension_limit, and an overdue item escalates instead.

Output (--json): {"status":"extended","item":ITEM}.

Exit codes:
  0  Extended.
  1  No such item, not open, not allowed, stale, at the limit, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, extension_limit, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Its owner's route `NAME`; required.", "a name")
			due := cli.NonEmpty(fs, "due", "The new due time, as a `DURATION` from now or an RFC 3339 time; required.", "a time")
			reason := cli.NonEmpty(fs, "reason", "Why, as `TEXT`; required.", "text")
			version := fs.Int("version", 0, "The item's version you read, `N`; required.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := oneItem("item extend", args); err != nil {
					return 0, err
				}
				if err := needVersion(*version); err != nil {
					return 0, err
				}
				now := time.Now()
				d, err := parseWhen("due", *due, now)
				if err != nil {
					return 0, err
				}
				return withItemDB(ctx, env, func(db dbHandle) error {
					it, err := extendItem(ctx, db, args[0], *by, *reason, d, *version, now)
					if err != nil {
						return err
					}
					printItem(env, "extended", it)
					return nil
				})
			}
		},
	}
}

func itemTransfer() *cli.Command {
	return &cli.Command{
		Name:    "transfer",
		Args:    "ITEM",
		Summary: "Hand a task item to another route.",
		Details: `transfer makes --to the owner of open ITEM, noting --reason, and sends --to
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
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Its owner's route `NAME`; required.", "a name")
			to := cli.NonEmpty(fs, "to", "The new owner `ROUTE`; required.", "a route")
			reason := cli.NonEmpty(fs, "reason", "Why, as `TEXT`; required.", "text")
			version := fs.Int("version", 0, "The item's version you read, `N`; required.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := oneItem("item transfer", args); err != nil {
					return 0, err
				}
				if err := needVersion(*version); err != nil {
					return 0, err
				}
				return withItemDB(ctx, env, func(db dbHandle) error {
					it, merged, err := transferItem(ctx, db, args[0], *by, *to, *reason, *version, time.Now())
					if err != nil {
						return err
					}
					if merged {
						into, err := getItem(ctx, db, it.MergedInto, false)
						if err != nil {
							return err
						}
						printItem(env, "merged", into)
						return nil
					}
					printItem(env, "transferred", it)
					return nil
				})
			}
		},
	}
}

func itemMerge() *cli.Command {
	return &cli.Command{
		Name:    "merge",
		Args:    "ITEM",
		Summary: "Close a task item into another open item that does the same work.",
		Details: `merge closes open ITEM as merged into open item --into, noting --reason:
ITEM's opener and followers follow --into, and its related events move
there, so its result reaches them. Only ITEM's owner may, as --by.

Output (--json): {"status":"merged","item":ITEM}, ITEM now merged.

Exit codes:
  0  Merged.
  1  No such item, not open, not allowed, stale, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, stale_version, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "Its owner's route `NAME`; required.", "a name")
			into := cli.NonEmpty(fs, "into", "The open `ITEM` that takes the work; required.", "an item")
			reason := cli.NonEmpty(fs, "reason", "Why, as `TEXT`; required.", "text")
			version := fs.Int("version", 0, "The item's version you read, `N`; required.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := oneItem("item merge", args); err != nil {
					return 0, err
				}
				if err := needVersion(*version); err != nil {
					return 0, err
				}
				return withItemDB(ctx, env, func(db dbHandle) error {
					it, err := mergeItem(ctx, db, args[0], *into, *by, *reason, *version, time.Now())
					if err != nil {
						return err
					}
					printItem(env, "merged", it)
					return nil
				})
			}
		},
	}
}

func itemRelayed() *cli.Command {
	return &cli.Command{
		Name:    "relayed",
		Args:    "ITEM",
		Summary: "Note that the super-agent told the user an item's result.",
		Details: `relayed clears ITEM's to_relay flag once the super-agent has told the user
its result. Only the super-agent may, as --by super-agent; the item may be
closed.

Output (--json): {"status":"relayed","item":ITEM}.

Exit codes:
  0  Relayed.
  1  No such item, nothing to relay, not allowed, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			by := cli.NonEmpty(fs, "by", "super-agent, as a `NAME`; required.", "a name")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := oneItem("item relayed", args); err != nil {
					return 0, err
				}
				return withItemDB(ctx, env, func(db dbHandle) error {
					it, err := relayedItem(ctx, db, args[0], *by, time.Now())
					if err != nil {
						return err
					}
					printItem(env, "relayed", it)
					return nil
				})
			}
		},
	}
}
