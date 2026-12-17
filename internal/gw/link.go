package gw

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// Item links (#206, #196 R6): a task item tied to a source item we created,
// such as a PR a worker opened. Events whose payload names that source item
// in "source_item" go to the item's owner, before the routes file's rules;
// the route the rules give gets an fyi copy. A link wins over a dispatch
// id hint read off the same source item. A source item has at most one
// active link, and a link ends in the same write that closes its item.
// Events recorded before a link was made keep their routing (no backfill).

// Link is an item link as link commands print it.
type Link struct {
	ID        string `json:"id"`
	Item      string `json:"item"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	CreatedBy string `json:"created_by"`
	CreatedAt string `json:"created_at"`
	EndedAt   string `json:"ended_at,omitempty"`
	EndedWhy  string `json:"ended_why,omitempty"`
}

type errLink struct{ code, msg string }

func (e errLink) Error() string { return e.msg }

const linkColumns = `id, item, source, status, created_by, created_at, ended_at, ended_why`

func scanLink(row scanner) (*Link, error) {
	var l Link
	err := row.Scan(&l.ID, &l.Item, &l.Source, &l.Status, &l.CreatedBy, &l.CreatedAt, &l.EndedAt, &l.EndedWhy)
	return &l, err
}

// addLink ties open item to source, by the item's owner.
func addLink(ctx context.Context, db *sql.DB, item, source, by string, now time.Time) (*Link, error) {
	if strings.TrimSpace(source) == "" || validSource(source) != "" {
		return nil, errLink{"invalid_input", fmt.Sprintf("--source %q is not a source item id", source)}
	}
	var l *Link
	err := immediate(ctx, db, func(c *sql.Conn) error {
		it, err := getItem(ctx, c, item, false)
		if err != nil {
			return err
		}
		if it.Status != itemOpen {
			return errLink{"not_open", fmt.Sprintf("item %s is %s: link an open item", item, it.Status)}
		}
		if by != it.Owner {
			return errLink{"not_allowed", fmt.Sprintf("only item %s's owner %s links it, not %s", item, it.Owner, by)}
		}
		var other string
		err = c.QueryRowContext(ctx, `SELECT item FROM links WHERE source = ? AND status = 'active'`, source).Scan(&other)
		switch {
		case err == nil:
			return errLink{"already_linked", fmt.Sprintf("%s is linked to item %s already; remove that link first", source, other)}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		id := fmt.Sprintf("lnk-%s-%08x", now.UTC().Format("20060102"), rand.Uint32())
		if _, err := c.ExecContext(ctx, `INSERT INTO links (`+linkColumns+`) VALUES (?, ?, ?, 'active', ?, ?, '', '')`,
			id, item, source, by, ts(now)); err != nil {
			return err
		}
		l, err = scanLink(c.QueryRowContext(ctx, `SELECT `+linkColumns+` FROM links WHERE id = ?`, id))
		return err
	})
	return l, err
}

// removeLink ends the active link of source, by its item's owner.
func removeLink(ctx context.Context, db *sql.DB, source, by, why string, now time.Time) (*Link, error) {
	var l *Link
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		l, err = scanLink(c.QueryRowContext(ctx, `SELECT `+linkColumns+` FROM links WHERE source = ? AND status = 'active'`, source))
		if errors.Is(err, sql.ErrNoRows) {
			return errLink{"link_not_found", "no active link of " + source}
		}
		if err != nil {
			return err
		}
		owner, _, err := objectOwner(ctx, c, l.Item)
		if err != nil {
			return err
		}
		if by != owner {
			return errLink{"not_allowed", fmt.Sprintf("only item %s's owner %s removes its link, not %s", l.Item, owner, by)}
		}
		l.Status, l.EndedAt, l.EndedWhy = "ended", ts(now), why
		_, err = c.ExecContext(ctx, `UPDATE links SET status = 'ended', ended_at = ?, ended_why = ? WHERE id = ?`, l.EndedAt, why, l.ID)
		return err
	})
	return l, err
}

// endLinks ends the active links of item, which closed.
func endLinks(ctx context.Context, c *sql.Conn, item, why string, now time.Time) error {
	_, err := c.ExecContext(ctx, `UPDATE links SET status = 'ended', ended_at = ?, ended_why = ? WHERE item = ? AND status = 'active'`,
		ts(now), why, item)
	return err
}

// moveLinks puts the active links of item from on item into (a merge).
func moveLinks(ctx context.Context, c *sql.Conn, from, into string) error {
	_, err := c.ExecContext(ctx, `UPDATE links SET item = ? WHERE item = ? AND status = 'active'`, into, from)
	return err
}

// linkRoute is the owner of the item that source is linked to, if any.
func linkRoute(ctx context.Context, q queryer, source string) (string, error) {
	if source == "" {
		return "", nil
	}
	var item string
	err := q.QueryRowContext(ctx, `SELECT item FROM links WHERE source = ? AND status = 'active'`, source).Scan(&item)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	owner, open, err := objectOwner(ctx, q, item)
	if err != nil || !open {
		return "", err
	}
	return owner, nil
}

// listLinks lists links of item and source ("" for any), newest first;
// active keeps the active ones.
func listLinks(ctx context.Context, db *sql.DB, item, source string, active bool) ([]*Link, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+linkColumns+` FROM links WHERE (? = '' OR item = ?) AND (? = '' OR source = ?)
		AND (? = 0 OR status = 'active') ORDER BY created_at DESC, id`, item, item, source, source, active)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []*Link{}
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, l)
	}
	return list, rows.Err()
}
