package gw

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/agent-in-the-shell/aits/internal/cli"
)

func linkGroup() *cli.Command {
	return &cli.Command{Name: "link", Summary: "Tie a task item to a source item we created, so its events reach the item's owner.",
		Children: []*cli.Command{linkAdd(), linkRemove(), linkList()}}
}

const linkDetails = `A link ties an open task item to a source item we created, such as the PR a
worker opened (#206): events whose payload names that source item in
"source_item" (as the producer names it, e.g. github:org/repo#200) go to
the item's owner before the routes file's rules, and the route the rules
give gets an fyi copy. A link wins over a dispatch id hint read off the
same source item. A source item has at most one active link; a link ends
when its item closes and moves with it when it is merged. Events recorded
before the link was made keep their routing.

LINK (--json): {"id":"lnk-YYYYMMDD-…","item":ITEM,"source":…,
  "status":"active|ended","created_by":R,"created_at":T,"ended_at":T,
  "ended_why":…}`

func linkError(err error) error {
	var le errLink
	if errors.As(err, &le) {
		switch le.code {
		case "invalid_input":
			return cli.UsageError("invalid_input", "%s", le.msg)
		case "not_open":
			return cli.Failure("not_open", "%s", le.msg)
		case "not_allowed":
			return cli.Failure("not_allowed", "%s", le.msg)
		case "already_linked":
			return cli.Failure("already_linked", "%s", le.msg)
		case "link_not_found":
			return cli.Failure("link_not_found", "%s", le.msg)
		}
	}
	return dispatchError(err)
}

func withLinkDB(ctx context.Context, env *cli.Env, fn func(dbHandle) error) (int, error) {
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
		return 0, linkError(err)
	}
	return 0, nil
}

func printLink(env *cli.Env, status string, l *Link) {
	if env.JSON {
		cli.WriteJSON(env.Stdout, map[string]any{"status": status, "link": l})
		return
	}
	fmt.Fprintf(env.Stdout, "status: %s\n%s  %s  %s → %s\n", status, l.ID, l.Status, l.Source, l.Item)
}

func linkAdd() *cli.Command {
	return &cli.Command{
		Name:    "add",
		Summary: "Link an open task item to a source item.",
		Details: linkDetails + `

add links open --item to --source, by the item's owner (--by).

Output (--json): {"status":"linked","link":LINK}.

Exit codes:
  0  Linked.
  1  No such item, closed, not --by's, already linked, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); item_not_found, not_open,
not_allowed, already_linked, schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			item := cli.NonEmpty(fs, "item", "The open task `ITEM`; required.", "an item")
			source := cli.NonEmpty(fs, "source", "The source item `ID`, as events name it in source_item; required.", "an id")
			by := cli.NonEmpty(fs, "by", "The item's owner `ROUTE`; required.", "a route")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := noArgs("link add", args); err != nil {
					return 0, err
				}
				if *item == "" || *source == "" || *by == "" {
					return 0, cli.UsageError("invalid_input", "link add needs --item, --source and --by")
				}
				return withLinkDB(ctx, env, func(db dbHandle) error {
					l, err := addLink(ctx, db, *item, *source, *by, time.Now())
					if err != nil {
						return err
					}
					printLink(env, "linked", l)
					return nil
				})
			}
		},
	}
}

func linkRemove() *cli.Command {
	return &cli.Command{
		Name:    "remove",
		Summary: "End the active link of a source item.",
		Details: `remove ends the active link of --source, by its item's owner (--by),
noting --reason. Its later events go by the routes file again.

Output (--json): {"status":"removed","link":LINK}.

Exit codes:
  0  Removed.
  1  No active link, not --by's, or the database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); link_not_found, not_allowed,
schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			source := cli.NonEmpty(fs, "source", "The source item `ID`; required.", "an id")
			by := cli.NonEmpty(fs, "by", "The item's owner `ROUTE`; required.", "a route")
			reason := fs.String("reason", "", "Why, as `TEXT`.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := noArgs("link remove", args); err != nil {
					return 0, err
				}
				if *source == "" || *by == "" {
					return 0, cli.UsageError("invalid_input", "link remove needs --source and --by")
				}
				return withLinkDB(ctx, env, func(db dbHandle) error {
					l, err := removeLink(ctx, db, *source, *by, *reason, time.Now())
					if err != nil {
						return err
					}
					printLink(env, "removed", l)
					return nil
				})
			}
		},
	}
}

func linkList() *cli.Command {
	return &cli.Command{
		Name:    "list",
		Summary: "List item links.",
		Details: `list prints the links of --item and --source (any without them), newest
first; --active keeps the active ones.

Output (--json): {"status":"ok","links":[LINK...]}.

Exit codes:
  0  Listed.
  1  The database failed.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); schema_too_new, store (exit 1).
`,
		Setup: func(fs *flag.FlagSet) cli.Runner {
			item := cli.NonEmpty(fs, "item", "Only links of `ITEM`.", "an item")
			source := cli.NonEmpty(fs, "source", "Only links of source item `ID`.", "an id")
			active := fs.Bool("active", false, "Only active links.")
			return func(ctx context.Context, env *cli.Env, args []string) (int, error) {
				if err := noArgs("link list", args); err != nil {
					return 0, err
				}
				return withLinkDB(ctx, env, func(db dbHandle) error {
					list, err := listLinks(ctx, db, *item, *source, *active)
					if err != nil {
						return err
					}
					if env.JSON {
						cli.WriteJSON(env.Stdout, map[string]any{"status": "ok", "links": list})
						return nil
					}
					for _, l := range list {
						fmt.Fprintf(env.Stdout, "%s  %s  %s → %s\n", l.ID, l.Status, l.Source, l.Item)
					}
					return nil
				})
			}
		},
	}
}
