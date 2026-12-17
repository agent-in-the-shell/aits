package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

// Task items (#199, #196 T2) are work that outlives agents: what a lead was
// asked to do, or a job that needs fixing. gw keeps each with its owner
// route, who opened it, who else waits for it, a due time and its result,
// and sends the result to everyone waiting when it closes.

// itemKind is the prefix of the internal events items put: item.assigned,
// item.retrieved, item.result.
const itemKind = "item."

// Item statuses: open, then one closed status.
const (
	itemOpen      = "open"
	itemDone      = "done"
	itemRejected  = "rejected"
	itemFailed    = "failed"
	itemWithdrawn = "withdrawn"
	itemMerged    = "merged"
)

// userOpener is the opener of an item the user asked for directly; its
// result goes to the super-agent, flagged to relay.
const userOpener = "user"

// gwOpener is the opener of an item gw opens itself; gw takes no result.
const gwOpener = "gw"

// maxExtensions bounds how often an item's due time may be moved (#196
// R11): past it, the item escalates instead.
const maxExtensions = 3

// Item is a task item as item commands print it.
type Item struct {
	ID         string        `json:"id"`
	Key        string        `json:"key"`
	Title      string        `json:"title"`
	Owner      string        `json:"owner"`
	Opener     string        `json:"opener"`
	Followers  []string      `json:"followers"`
	Status     string        `json:"status"`
	Version    int           `json:"version"`
	DueAt      string        `json:"due_at"`
	RemindAt   string        `json:"remind_at,omitempty"`
	Extensions int           `json:"extensions"`
	Related    []string      `json:"related"`
	Result     string        `json:"result,omitempty"`
	MergedInto string        `json:"merged_into,omitempty"`
	ToRelay    bool          `json:"to_relay,omitempty"`
	CreatedAt  string        `json:"created_at"`
	UpdatedAt  string        `json:"updated_at"`
	ClosedAt   string        `json:"closed_at,omitempty"`
	ClosedBy   string        `json:"closed_by,omitempty"`
	History    []itemHistory `json:"history,omitempty"`
}

type itemHistory struct {
	At     string          `json:"at"`
	By     string          `json:"by"`
	Change json.RawMessage `json:"change"`
}

// errItem is an item step that cannot be taken: code is the error code
// (invalid_input, item_not_found, not_open, not_allowed, stale_version,
// extension_limit).
type errItem struct{ code, msg string }

func (e errItem) Error() string { return e.msg }

func newItemID(now time.Time) string {
	return fmt.Sprintf("item-%s-%08x", now.UTC().Format("20060102"), rand.Uint32())
}

const itemColumns = `id, key, title, owner, opener, followers, status, version, due_at, remind_at, extensions,
	related, result, merged_into, to_relay, created_at, updated_at, closed_at, closed_by`

func scanItem(row scanner) (*Item, error) {
	var it Item
	var followers, related string
	if err := row.Scan(&it.ID, &it.Key, &it.Title, &it.Owner, &it.Opener, &followers, &it.Status, &it.Version,
		&it.DueAt, &it.RemindAt, &it.Extensions, &related, &it.Result, &it.MergedInto, &it.ToRelay,
		&it.CreatedAt, &it.UpdatedAt, &it.ClosedAt, &it.ClosedBy); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(followers), &it.Followers); err != nil {
		return nil, fmt.Errorf("item %s: %w", it.ID, err)
	}
	if err := json.Unmarshal([]byte(related), &it.Related); err != nil {
		return nil, fmt.Errorf("item %s: %w", it.ID, err)
	}
	return &it, nil
}

func getItem(ctx context.Context, q queryer, id string, history bool) (*Item, error) {
	it, err := scanItem(q.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM items WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errItem{"item_not_found", "no item " + id}
	}
	if err != nil || !history {
		return it, err
	}
	rows, err := q.QueryContext(ctx, `SELECT at, by, change FROM item_history WHERE item_id = ? ORDER BY rowid`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h itemHistory
		var change string
		if err := rows.Scan(&h.At, &h.By, &change); err != nil {
			return nil, err
		}
		h.Change = json.RawMessage(change)
		it.History = append(it.History, h)
	}
	return it, rows.Err()
}

// saveItem writes it back with its version bumped, and notes change in its
// history.
func saveItem(ctx context.Context, c *sql.Conn, it *Item, by string, change map[string]any, now time.Time) error {
	it.Version++
	it.UpdatedAt = ts(now)
	_, err := c.ExecContext(ctx, `UPDATE items SET title = ?, owner = ?, followers = ?, status = ?, version = ?, due_at = ?,
		remind_at = ?, extensions = ?, related = ?, result = ?, merged_into = ?, to_relay = ?, updated_at = ?,
		closed_at = ?, closed_by = ? WHERE id = ?`,
		it.Title, it.Owner, jsonString(it.Followers), it.Status, it.Version, it.DueAt, it.RemindAt, it.Extensions,
		jsonString(it.Related), it.Result, it.MergedInto, it.ToRelay, it.UpdatedAt, it.ClosedAt, it.ClosedBy, it.ID)
	if err != nil {
		return err
	}
	return addItemHistory(ctx, c, it.ID, by, now, change)
}

func addItemHistory(ctx context.Context, c *sql.Conn, id, by string, now time.Time, change map[string]any) error {
	_, err := c.ExecContext(ctx, `INSERT INTO item_history (item_id, at, by, change) VALUES (?, ?, ?, ?)`,
		id, ts(now), by, jsonString(change))
	return err
}

// openItemRequest is what item open asks for.
type openItemRequest struct {
	Owner, Key, Title, By string
	Due, Remind           time.Time
	Events                []string
	// Ack, if not empty, is the delivery the open closes in the same
	// transaction, with the new or retrieved item as its follow-up.
	Ack      string
	AckCheck stepCheck
	Evidence map[string]string
}

func (r *openItemRequest) check(now time.Time) error {
	for name, v := range map[string]string{"--owner": r.Owner, "--by": r.By} {
		if why := validName(v); why != "" {
			return errItem{"invalid_input", fmt.Sprintf("%s %q %s", name, v, why)}
		}
	}
	if strings.TrimSpace(r.Key) == "" || strings.TrimSpace(r.Title) == "" {
		return errItem{"invalid_input", "item open needs --key and --title"}
	}
	if r.Due.IsZero() || !r.Due.After(now) {
		return errItem{"invalid_input", "item open needs --due in the future: every item has a due time"}
	}
	if !r.Remind.IsZero() && !r.Remind.Before(r.Due) {
		return errItem{"invalid_input", "--remind must be before --due"}
	}
	return nil
}

// openItem opens an item for r.Owner, or retrieves the open item of the
// same owner and key: the opener then becomes a follower, and the owner is
// told with an fyi item.retrieved event unless it opened it itself. A new
// item whose owner is not its opener is sent to the owner as an
// item.assigned event. With r.Ack, the delivery is acked with the item as
// its follow-up in the same transaction.
func openItem(ctx context.Context, db *sql.DB, r openItemRequest, now time.Time) (it *Item, retrieved bool, err error) {
	if err := r.check(now); err != nil {
		return nil, false, err
	}
	err = immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		it, retrieved, err = openItemConn(ctx, c, r, now)
		return err
	})
	return it, retrieved, err
}

// openItemConn is openItem inside c's transaction.
func openItemConn(ctx context.Context, c *sql.Conn, r openItemRequest, now time.Time) (it *Item, retrieved bool, err error) {
	err = func() error {
		events := slices.Clone(r.Events)
		var acked *delivery
		if r.Ack != "" {
			d, err := getDelivery(ctx, c, r.Ack)
			if err != nil {
				return err
			}
			acked = d
			events = append(events, d.EventID)
		}
		var id string
		err := c.QueryRowContext(ctx, `SELECT id FROM items WHERE owner = ? AND key = ? AND status = 'open'`, r.Owner, r.Key).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			id = newItemID(now)
			it = &Item{ID: id, Key: r.Key, Title: r.Title, Owner: r.Owner, Opener: r.By, Followers: []string{},
				Status: itemOpen, Version: 1, DueAt: ts(r.Due), Related: addAll(nil, events), CreatedAt: ts(now), UpdatedAt: ts(now)}
			if !r.Remind.IsZero() {
				it.RemindAt = ts(r.Remind)
			}
			if _, err := c.ExecContext(ctx, `INSERT INTO items (`+itemColumns+`) VALUES
				(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				it.ID, it.Key, it.Title, it.Owner, it.Opener, "[]", it.Status, it.Version, it.DueAt, it.RemindAt, 0,
				jsonString(it.Related), "", "", false, it.CreatedAt, it.UpdatedAt, "", ""); err != nil {
				return err
			}
			if err := addItemHistory(ctx, c, id, r.By, now, map[string]any{"opened": true, "related": it.Related}); err != nil {
				return err
			}
			if r.By != r.Owner {
				if err := putInternal(ctx, c, itemKind+"assigned", id, it.Version, it.Owner, roleOwner, itemPayload(it), now); err != nil {
					return err
				}
			}
		case err == nil:
			retrieved = true
			if it, err = getItem(ctx, c, id, false); err != nil {
				return err
			}
			if r.By != it.Owner && r.By != it.Opener {
				it.Followers = addAll(it.Followers, []string{r.By})
			}
			it.Related = addAll(it.Related, events)
			if err := saveItem(ctx, c, it, r.By, map[string]any{"retrieved": true, "related": events}, now); err != nil {
				return err
			}
			if r.By != it.Owner {
				if err := putInternal(ctx, c, itemKind+"retrieved", id, it.Version, it.Owner, roleFYI, itemPayload(it), now); err != nil {
					return err
				}
			}
		default:
			return err
		}
		if acked != nil {
			if _, err := ackConn(ctx, c, acked.ID, r.Evidence, followUp{item: id}, r.AckCheck, now); err != nil {
				return err
			}
		}
		return nil
	}()
	return it, retrieved, err
}

// addAll appends to list each of more it lacks.
func addAll(list, more []string) []string {
	if list == nil {
		list = []string{}
	}
	for _, m := range more {
		if m != "" && !slices.Contains(list, m) {
			list = append(list, m)
		}
	}
	return list
}

func itemPayload(it *Item) map[string]string {
	return map[string]string{"item": it.ID, "key": it.Key, "title": it.Title, "owner": it.Owner,
		"opener": it.Opener, "status": it.Status, "version": fmt.Sprint(it.Version), "due_at": it.DueAt}
}

// itemStep loads open item id at version for a change by by, which only
// allowed(it) may make.
func itemStep(ctx context.Context, c *sql.Conn, id, by string, version int, allowed func(*Item) bool, who string) (*Item, error) {
	it, err := getItem(ctx, c, id, false)
	if err != nil {
		return nil, err
	}
	if it.Status != itemOpen {
		return nil, errItem{"not_open", fmt.Sprintf("item %s is %s", id, it.Status)}
	}
	if !allowed(it) {
		return nil, errItem{"not_allowed", fmt.Sprintf("item %s: only %s may do that, not %s", id, who, by)}
	}
	if version != it.Version {
		return nil, errItem{"stale_version", fmt.Sprintf("item %s is at version %d, not %d; read it again", id, it.Version, version)}
	}
	return it, nil
}

func ownedBy(by string) func(*Item) bool { return func(it *Item) bool { return it.Owner == by } }

// closeItem closes open item id as status (done, rejected, failed, or
// withdrawn by its opener) with text as its result or reason, and sends an
// item.result event to everyone waiting for it but the closer.
func closeItem(ctx context.Context, db *sql.DB, id, status, by, text string, version int, now time.Time) (*Item, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errItem{"invalid_input", "a result or reason is required"}
	}
	var it *Item
	err := immediate(ctx, db, func(c *sql.Conn) error {
		allowed, who := ownedBy(by), "its owner"
		if status == itemWithdrawn {
			allowed = func(it *Item) bool { return it.Opener == by || it.Opener == userOpener && by == superAgent }
			who = "its opener (the super-agent for the user)"
		}
		var err error
		if it, err = itemStep(ctx, c, id, by, version, allowed, who); err != nil {
			return err
		}
		if err := anomalyHolds(ctx, c, id); err != nil {
			return err
		}
		it.Status, it.Result, it.ClosedAt, it.ClosedBy = status, text, ts(now), by
		if err := finishItem(ctx, c, it, by, map[string]any{"closed": status, "result": text}, now); err != nil {
			return err
		}
		if err := endDispatches(ctx, c, it.ID, now); err != nil {
			return err
		}
		if err := endLinks(ctx, c, it.ID, "item "+status, now); err != nil {
			return err
		}
		return itemDecisions(ctx, c, it, "", "", now)
	})
	return it, err
}

// finishItem saves closed item it and sends its result to its owner, its
// opener and its followers, except by and gw; the user's goes to the
// super-agent and the item is flagged to relay.
func finishItem(ctx context.Context, c *sql.Conn, it *Item, by string, change map[string]any, now time.Time) error {
	var to []string
	for _, r := range append([]string{it.Owner, it.Opener}, it.Followers...) {
		if r == userOpener {
			it.ToRelay = true
			r = superAgent
		}
		if r != by && r != gwOpener && !slices.Contains(to, r) {
			to = append(to, r)
		}
	}
	if err := saveItem(ctx, c, it, by, change, now); err != nil {
		return err
	}
	for _, r := range to {
		if err := putInternal(ctx, c, itemKind+"result", it.ID, it.Version, r, roleOwner, itemPayload(it), now); err != nil {
			return err
		}
	}
	return nil
}

// extendItem moves open item id's due time to due, at most maxExtensions
// times.
func extendItem(ctx context.Context, db *sql.DB, id, by, reason string, due time.Time, version int, now time.Time) (*Item, error) {
	if strings.TrimSpace(reason) == "" || !due.After(now) {
		return nil, errItem{"invalid_input", "item extend needs --reason and a --due in the future"}
	}
	var it *Item
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if it, err = itemStep(ctx, c, id, by, version, ownedBy(by), "its owner"); err != nil {
			return err
		}
		if it.Extensions >= maxExtensions {
			return errItem{"extension_limit", fmt.Sprintf("item %s was extended %d times already; it escalates instead", id, it.Extensions)}
		}
		it.DueAt, it.Extensions = ts(due), it.Extensions+1
		return saveItem(ctx, c, it, by, map[string]any{"extended": it.DueAt, "reason": reason}, now)
	})
	return it, err
}

// transferItem hands open item id to route to. When to already has an open
// item with the same key, id is merged into it instead.
func transferItem(ctx context.Context, db *sql.DB, id, by, to, reason string, version int, now time.Time) (it *Item, merged bool, err error) {
	if why := validName(to); why != "" {
		return nil, false, errItem{"invalid_input", fmt.Sprintf("--to %q %s", to, why)}
	}
	if strings.TrimSpace(reason) == "" {
		return nil, false, errItem{"invalid_input", "item transfer needs --reason"}
	}
	err = immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if it, err = itemStep(ctx, c, id, by, version, ownedBy(by), "its owner"); err != nil {
			return err
		}
		if to == it.Owner {
			return errItem{"invalid_input", fmt.Sprintf("item %s is already %s's", id, to)}
		}
		if err := anomalyHolds(ctx, c, id); err != nil {
			return err
		}
		var into string
		err = c.QueryRowContext(ctx, `SELECT id FROM items WHERE owner = ? AND key = ? AND status = 'open'`, to, it.Key).Scan(&into)
		switch {
		case err == nil:
			merged = true
			_, err = mergeConn(ctx, c, it, into, by, reason, now)
			return err
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		from := it.Owner
		it.Owner = to
		if err := saveItem(ctx, c, it, by, map[string]any{"transferred": to, "from": from, "reason": reason}, now); err != nil {
			return err
		}
		if err := moveRelated(ctx, c, it, from, now); err != nil {
			return err
		}
		if err := itemDecisions(ctx, c, it, from, "", now); err != nil {
			return err
		}
		return putInternal(ctx, c, itemKind+"assigned", it.ID, it.Version, to, roleOwner, itemPayload(it), now)
	})
	return it, merged, err
}

// mergeItem closes open item id as merged into open item into: its opener
// and followers follow into, and its related events move there.
func mergeItem(ctx context.Context, db *sql.DB, id, into, by, reason string, version int, now time.Time) (*Item, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, errItem{"invalid_input", "item merge needs --reason"}
	}
	var it *Item
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if it, err = itemStep(ctx, c, id, by, version, ownedBy(by), "its owner"); err != nil {
			return err
		}
		if err := anomalyHolds(ctx, c, id); err != nil {
			return err
		}
		_, err = mergeConn(ctx, c, it, into, by, reason, now)
		return err
	})
	return it, err
}

func mergeConn(ctx context.Context, c *sql.Conn, it *Item, into, by, reason string, now time.Time) (*Item, error) {
	if into == it.ID {
		return nil, errItem{"invalid_input", "an item cannot be merged into itself"}
	}
	y, err := getItem(ctx, c, into, false)
	if err != nil {
		return nil, err
	}
	if y.Status != itemOpen {
		return nil, errItem{"not_open", fmt.Sprintf("item %s is %s", into, y.Status)}
	}
	for _, f := range append([]string{it.Opener}, it.Followers...) {
		if f != y.Owner && f != y.Opener && f != gwOpener {
			y.Followers = addAll(y.Followers, []string{f})
		}
	}
	y.Related = addAll(y.Related, it.Related)
	if err := saveItem(ctx, c, y, by, map[string]any{"merged_from": it.ID, "reason": reason}, now); err != nil {
		return nil, err
	}
	if it.Owner != y.Owner {
		if err := moveRelated(ctx, c, &Item{ID: y.ID, Owner: y.Owner, Related: it.Related}, it.Owner, now); err != nil {
			return nil, err
		}
	}
	if err := itemDecisions(ctx, c, &Item{ID: it.ID, Owner: y.Owner, Status: itemOpen}, it.Owner, y.ID, now); err != nil {
		return nil, err
	}
	if err := moveDispatches(ctx, c, it.ID, y.ID, now); err != nil {
		return nil, err
	}
	if err := moveLinks(ctx, c, it.ID, y.ID); err != nil {
		return nil, err
	}
	if by != y.Owner {
		if err := putInternal(ctx, c, itemKind+"assigned", y.ID, y.Version, y.Owner, roleOwner, itemPayload(y), now); err != nil {
			return nil, err
		}
	}
	it.Status, it.MergedInto, it.Result, it.ClosedAt, it.ClosedBy = itemMerged, y.ID, reason, ts(now), by
	if err := saveItem(ctx, c, it, by, map[string]any{"merged_into": y.ID, "reason": reason}, now); err != nil {
		return nil, err
	}
	return y, nil
}

// relayedItem clears the to-relay flag of item id once the super-agent has
// told the user its result.
func relayedItem(ctx context.Context, db *sql.DB, id, by string, now time.Time) (*Item, error) {
	if by != superAgent {
		return nil, errItem{"not_allowed", fmt.Sprintf("only %s relays results to the user, not %s", superAgent, by)}
	}
	var it *Item
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if it, err = getItem(ctx, c, id, false); err != nil {
			return err
		}
		if !it.ToRelay {
			return errItem{"not_open", fmt.Sprintf("item %s has no result to relay", id)}
		}
		it.ToRelay = false
		return saveItem(ctx, c, it, by, map[string]any{"relayed": true}, now)
	})
	return it, err
}

// listItems lists items, newest first: status is open, closed or all;
// owner and opener narrow it; toRelay keeps only results the super-agent
// has to relay.
func listItems(ctx context.Context, db *sql.DB, status, owner, opener string, toRelay bool) ([]*Item, error) {
	cond := map[string]string{"open": "status = 'open'", "closed": "status != 'open'", "all": "1"}[status]
	if cond == "" {
		return nil, errItem{"invalid_input", fmt.Sprintf("--status %q is not open, closed or all", status)}
	}
	rows, err := db.QueryContext(ctx, `SELECT `+itemColumns+` FROM items WHERE `+cond+`
		AND (? = '' OR owner = ?) AND (? = '' OR opener = ?) AND (? = 0 OR to_relay = 1)
		ORDER BY created_at DESC, id`, owner, owner, opener, opener, toRelay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []*Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, it)
	}
	return list, rows.Err()
}
