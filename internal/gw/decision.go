package gw

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
	"unicode"
)

// Decisions (#188): questions waiting for the user, kept in gw.db so they
// outlive conversations, compaction and rewritten status files. The program
// that raises one (a lead or a worker) opens it; the user's answer, given
// through the CLI or recorded by an agent on the user's behalf, becomes a
// decision.answered event queued to the decision's executor, which "aits-gw
// wait" delivers like any other. aits-gw never acts on an answer, and never
// takes a recommendation as one.

// Limits on a decision.
const (
	maxQuestion = 2000
	maxText     = 4000
	maxOptions  = 20
	maxLinks    = 20
)

// Decision statuses.
const (
	decOpen      = "open"
	decAnswered  = "answered"
	decWithdrawn = "withdrawn"
	decExpired   = "expired"
)

// decisionKind is the kind of the events a decision puts: answered, expired.
const decisionKind = "decision."

type option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type recommendation struct {
	Option string `json:"option"`
	Why    string `json:"why"`
}

type link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type answer struct {
	Option string `json:"option,omitempty"`
	Text   string `json:"text,omitempty"`
	By     string `json:"by,omitempty"`
	Via    string `json:"via,omitempty"`
	At     string `json:"at,omitempty"`
}

// Decision is one decision as the decision commands print it.
type Decision struct {
	ID             string         `json:"id"`
	Key            string         `json:"key"`
	Owner          string         `json:"owner"`
	RaisedBy       string         `json:"raised_by"`
	Question       string         `json:"question"`
	Options        []option       `json:"options"`
	Recommendation recommendation `json:"recommendation"`
	Links          []link         `json:"links"`
	Executor       string         `json:"executor"`
	Supersedes     string         `json:"supersedes,omitempty"`
	Status         string         `json:"status"`
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
	DueAt          string         `json:"due_at,omitempty"`
	ExpiresAt      string         `json:"expires_at,omitempty"`
	Answer         *answer        `json:"answer,omitempty"`
	ClosedReason   string         `json:"closed_reason,omitempty"`
	ExecutedAt     string         `json:"executed_at,omitempty"`
	Result         string         `json:"result,omitempty"`
	History        []historyEntry `json:"history,omitempty"`
}

type historyEntry struct {
	At     string          `json:"at"`
	By     string          `json:"by"`
	Change json.RawMessage `json:"change"`
}

// errDecision is a decision step that cannot be taken; code is the error
// code (decision_not_found, not_open, not_answered, invalid_input).
type errDecision struct{ code, msg string }

func (e errDecision) Error() string { return e.msg }

func newDecisionID(now time.Time) string {
	return fmt.Sprintf("dec-%s-%08x", now.UTC().Format("20060102"), rand.Uint32())
}

// questionKey is the key of a decision opened without --key: its question,
// with case and runs of space folded, hashed.
func questionKey(q string) string {
	norm := strings.Join(strings.FieldsFunc(strings.ToLower(q), unicode.IsSpace), " ")
	sum := sha256.Sum256([]byte(norm))
	return "q-" + hex.EncodeToString(sum[:6])
}

// openRequest is what "decision open" asks for.
type openRequest struct {
	Owner, Key, RaisedBy, Question, Executor, Supersedes string
	Options                                              []option
	Recommendation                                       recommendation
	Links                                                []link
	Due, Expires                                         time.Duration
}

// check reports the first invalid field of r, or nil.
func (r *openRequest) check() error {
	bad := func(format string, a ...any) error { return errDecision{"invalid_input", fmt.Sprintf(format, a...)} }
	for _, f := range []struct{ flag, v string }{{"--owner", r.Owner}, {"--raised-by", r.RaisedBy}, {"--executor", r.Executor}} {
		if f.v == "" && f.flag == "--executor" {
			continue
		}
		if why := validName(f.v); why != "" {
			return bad("%s %q %s", f.flag, f.v, why)
		}
	}
	if r.Key != "" && validSource(r.Key) != "" {
		return bad("--key %s", validSource(r.Key))
	}
	if strings.TrimSpace(r.Question) == "" || len(r.Question) > maxQuestion {
		return bad("--question must hold text, up to %d bytes", maxQuestion)
	}
	if strings.TrimSpace(r.Recommendation.Why) == "" || len(r.Recommendation.Why) > maxText {
		return bad("--why must say why, up to %d bytes: a recommendation without its reason is not one", maxText)
	}
	if len(r.Options) > maxOptions || len(r.Links) > maxLinks {
		return bad("at most %d --option and %d --link", maxOptions, maxLinks)
	}
	seen := map[string]bool{}
	for _, o := range r.Options {
		if why := validName(o.ID); why != "" {
			return bad("--option id %q %s", o.ID, why)
		}
		if seen[o.ID] {
			return bad("--option %s is given twice", o.ID)
		}
		seen[o.ID] = true
	}
	switch {
	case len(r.Options) == 0 && r.Recommendation.Option != "":
		return bad("--recommend %s names no --option", r.Recommendation.Option)
	case len(r.Options) > 0 && !seen[r.Recommendation.Option]:
		return bad("--recommend must name one of the --option ids")
	}
	if r.Due < 0 || r.Expires < 0 || r.Due > 0 && r.Expires > 0 && r.Due >= r.Expires {
		return bad("--due and --expires must be positive, and --due before --expires")
	}
	return nil
}

func addHistory(ctx context.Context, c *sql.Conn, id, by string, at time.Time, change map[string]any) error {
	b, err := json.Marshal(change)
	if err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, "INSERT INTO decision_history (decision_id, at, by, change) VALUES (?, ?, ?, ?)", id, ts(at), by, string(b))
	return err
}

func jsonString(v any) string {
	b, _ := json.Marshal(v) // cannot fail: plain data
	return string(b)
}

// openDecision opens r, or, when (owner, key) already has an open decision,
// updates it to r and reports updated. A supersedes that names no decision,
// or an open one, is refused.
func openDecision(ctx context.Context, db *sql.DB, r openRequest, now time.Time) (d *Decision, updated bool, err error) {
	if err := r.check(); err != nil {
		return nil, false, err
	}
	if r.Key == "" {
		r.Key = questionKey(r.Question)
	}
	if r.Executor == "" {
		r.Executor = r.Owner
	}
	if r.Options == nil {
		r.Options = []option{}
	}
	if r.Links == nil {
		r.Links = []link{}
	}
	at := func(d time.Duration) string {
		if d == 0 {
			return ""
		}
		return ts(now.Add(d))
	}
	err = immediate(ctx, db, func(c *sql.Conn) error {
		if r.Supersedes != "" {
			old, err := getDecision(ctx, c, r.Supersedes, false)
			if err != nil {
				return err
			}
			if old.Status == decOpen {
				return errDecision{"invalid_input", fmt.Sprintf("--supersedes %s is still open: withdraw it first, or open with its --key to update it", old.ID)}
			}
		}
		var id string
		err := c.QueryRowContext(ctx, "SELECT id FROM decisions WHERE owner = ? AND key = ? AND status = 'open'", r.Owner, r.Key).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			id = newDecisionID(now)
			_, err = c.ExecContext(ctx, `INSERT INTO decisions (id, key, owner, raised_by, question, options, recommendation,
				links, executor, supersedes, status, created_at, updated_at, due_at, expires_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', ?, ?, ?, ?)`,
				id, r.Key, r.Owner, r.RaisedBy, r.Question, jsonString(r.Options), jsonString(r.Recommendation),
				jsonString(r.Links), r.Executor, r.Supersedes, ts(now), ts(now), at(r.Due), at(r.Expires))
			if err == nil {
				err = addHistory(ctx, c, id, r.RaisedBy, now, map[string]any{"opened": true})
			}
		case err == nil:
			updated = true
			_, err = c.ExecContext(ctx, `UPDATE decisions SET raised_by = ?, question = ?, options = ?, recommendation = ?,
				links = ?, executor = ?, updated_at = ?, due_at = ?, expires_at = ? WHERE id = ?`,
				r.RaisedBy, r.Question, jsonString(r.Options), jsonString(r.Recommendation), jsonString(r.Links),
				r.Executor, ts(now), at(r.Due), at(r.Expires), id)
			if err == nil {
				err = addHistory(ctx, c, id, r.RaisedBy, now, map[string]any{"updated": map[string]any{
					"question": r.Question, "options": r.Options, "recommendation": r.Recommendation,
					"links": r.Links, "executor": r.Executor, "due_at": at(r.Due), "expires_at": at(r.Expires)}})
			}
		}
		if err != nil {
			return err
		}
		d, err = getDecision(ctx, c, id, false)
		return err
	})
	return d, updated, err
}

const decisionColumns = `id, key, owner, raised_by, question, options, recommendation, links, executor, supersedes,
	status, created_at, updated_at, due_at, expires_at, answer, closed_reason, executed_at, result`

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanDecision(row scanner) (*Decision, error) {
	var d Decision
	var opts, rec, links, ans string
	if err := row.Scan(&d.ID, &d.Key, &d.Owner, &d.RaisedBy, &d.Question, &opts, &rec, &links, &d.Executor, &d.Supersedes,
		&d.Status, &d.CreatedAt, &d.UpdatedAt, &d.DueAt, &d.ExpiresAt, &ans, &d.ClosedReason, &d.ExecutedAt, &d.Result); err != nil {
		return nil, err
	}
	var a answer
	for _, j := range []struct {
		raw string
		v   any
	}{{opts, &d.Options}, {rec, &d.Recommendation}, {links, &d.Links}, {ans, &a}} {
		if err := json.Unmarshal([]byte(j.raw), j.v); err != nil {
			return nil, fmt.Errorf("decision %s: %w", d.ID, err)
		}
	}
	if a != (answer{}) {
		d.Answer = &a
	}
	return &d, nil
}

// getDecision reads decision id, with its history if asked.
func getDecision(ctx context.Context, q queryer, id string, history bool) (*Decision, error) {
	d, err := scanDecision(q.QueryRowContext(ctx, "SELECT "+decisionColumns+" FROM decisions WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errDecision{"decision_not_found", "no decision " + id}
	}
	if err != nil || !history {
		return d, err
	}
	rows, err := q.QueryContext(ctx, "SELECT at, by, change FROM decision_history WHERE decision_id = ? ORDER BY rowid", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h historyEntry
		var change string
		if err := rows.Scan(&h.At, &h.By, &change); err != nil {
			return nil, err
		}
		h.Change = json.RawMessage(change)
		d.History = append(d.History, h)
	}
	return d, rows.Err()
}

// putDecisionEvent records event decision.<what> of d and queues it to d's
// executor, inside c's transaction.
func putDecisionEvent(ctx context.Context, c *sql.Conn, d *Decision, what string, now time.Time) error {
	payload := map[string]string{"decision": d.ID, "key": d.Key, "owner": d.Owner, "question": d.Question,
		"recommendation": jsonString(d.Recommendation), "status": d.Status}
	if d.Answer != nil {
		payload["answer"] = jsonString(d.Answer)
	}
	e := &Event{ID: newID(now), Kind: decisionKind + what, SourceID: d.ID, Payload: payload, PutAt: now.UTC().Format(time.RFC3339Nano)}
	at := now.UTC().Format(time.RFC3339Nano)
	if _, err := c.ExecContext(ctx, `INSERT INTO events (id, kind, source_id, payload, put_at, ingested_at)
		VALUES (?, ?, ?, ?, ?, ?)`, e.ID, e.Kind, e.SourceID, jsonString(e.Payload), e.PutAt, at); err != nil {
		return err
	}
	_, err := c.ExecContext(ctx, `INSERT INTO deliveries (id, event_id, route, state, requires, queued_at)
		VALUES (?, ?, ?, 'queued', '{}', ?)`, "d-"+e.ID, e.ID, d.Executor, ts(now))
	return err
}

// answerDecision records the user's answer to open decision id: an option
// of its, free text, or both. The answer is queued to its executor as a
// decision.answered event.
func answerDecision(ctx context.Context, db *sql.DB, id string, a answer, now time.Time) (*Decision, error) {
	if a.Option == "" && strings.TrimSpace(a.Text) == "" {
		return nil, errDecision{"invalid_input", "answer needs --option, --text or both"}
	}
	if len(a.Text) > maxText {
		return nil, errDecision{"invalid_input", fmt.Sprintf("--text is longer than %d bytes", maxText)}
	}
	for _, f := range []struct{ flag, v string }{{"--by", a.By}, {"--via", a.Via}} {
		if why := validName(f.v); why != "" {
			return nil, errDecision{"invalid_input", fmt.Sprintf("%s %q %s", f.flag, f.v, why)}
		}
	}
	var d *Decision
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDecision(ctx, c, id, false); err != nil {
			return err
		}
		if d.Status != decOpen {
			return errDecision{"not_open", fmt.Sprintf("decision %s is %s, not open", id, d.Status)}
		}
		if a.Option != "" {
			found := false
			for _, o := range d.Options {
				found = found || o.ID == a.Option
			}
			if !found {
				return errDecision{"invalid_input", fmt.Sprintf("--option %s is not an option of %s", a.Option, id)}
			}
		}
		a.At = ts(now)
		d.Status, d.Answer, d.UpdatedAt = decAnswered, &a, ts(now)
		if _, err := c.ExecContext(ctx, "UPDATE decisions SET status = 'answered', answer = ?, updated_at = ? WHERE id = ?",
			jsonString(a), d.UpdatedAt, id); err != nil {
			return err
		}
		if err := addHistory(ctx, c, id, a.By, now, map[string]any{"answered": a}); err != nil {
			return err
		}
		return putDecisionEvent(ctx, c, d, "answered", now)
	})
	return d, err
}

// closeDecision withdraws open decision id, noting why.
func withdrawDecision(ctx context.Context, db *sql.DB, id, by, reason string, now time.Time) (*Decision, error) {
	if why := validName(by); why != "" {
		return nil, errDecision{"invalid_input", fmt.Sprintf("--by %q %s", by, why)}
	}
	if strings.TrimSpace(reason) == "" {
		return nil, errDecision{"invalid_input", "withdraw needs --reason"}
	}
	var d *Decision
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDecision(ctx, c, id, false); err != nil {
			return err
		}
		if d.Status != decOpen {
			return errDecision{"not_open", fmt.Sprintf("decision %s is %s, not open", id, d.Status)}
		}
		d.Status, d.ClosedReason, d.UpdatedAt = decWithdrawn, reason, ts(now)
		if _, err := c.ExecContext(ctx, "UPDATE decisions SET status = 'withdrawn', closed_reason = ?, updated_at = ? WHERE id = ?",
			reason, d.UpdatedAt, id); err != nil {
			return err
		}
		return addHistory(ctx, c, id, by, now, map[string]any{"withdrawn": reason})
	})
	return d, err
}

// executedDecision records that answered decision id was carried out.
func executedDecision(ctx context.Context, db *sql.DB, id, by, result string, now time.Time) (*Decision, error) {
	if why := validName(by); why != "" {
		return nil, errDecision{"invalid_input", fmt.Sprintf("--by %q %s", by, why)}
	}
	var d *Decision
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDecision(ctx, c, id, false); err != nil {
			return err
		}
		if d.Status != decAnswered || d.ExecutedAt != "" {
			return errDecision{"not_answered", fmt.Sprintf("decision %s is %s%s: only an answered one not yet executed can be", id, d.Status,
				map[bool]string{true: " and executed", false: ""}[d.ExecutedAt != ""])}
		}
		d.ExecutedAt, d.Result, d.UpdatedAt = ts(now), result, ts(now)
		if _, err := c.ExecContext(ctx, "UPDATE decisions SET executed_at = ?, result = ?, updated_at = ? WHERE id = ?",
			d.ExecutedAt, result, d.UpdatedAt, id); err != nil {
			return err
		}
		return addHistory(ctx, c, id, by, now, map[string]any{"executed": result})
	})
	return d, err
}

// expireDecisions marks each open decision whose expires_at passed expired,
// queuing a decision.expired event to its executor; serve runs it every
// poll. It returns how many it expired.
func expireDecisions(ctx context.Context, db *sql.DB, now time.Time) (int, error) {
	rows, err := db.QueryContext(ctx, "SELECT id FROM decisions WHERE status = 'open' AND expires_at != '' AND expires_at <= ?", ts(now))
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		err := immediate(ctx, db, func(c *sql.Conn) error {
			d, err := getDecision(ctx, c, id, false)
			if err != nil || d.Status != decOpen {
				return err
			}
			d.Status, d.UpdatedAt = decExpired, ts(now)
			if _, err := c.ExecContext(ctx, "UPDATE decisions SET status = 'expired', updated_at = ? WHERE id = ?", d.UpdatedAt, id); err != nil {
				return err
			}
			if err := addHistory(ctx, c, id, "aits-gw", now, map[string]any{"expired": d.ExpiresAt}); err != nil {
				return err
			}
			n++
			return putDecisionEvent(ctx, c, d, "expired", now)
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// listDecisions returns decisions by status ("" or "all" for every one),
// owner ("" for all) and, with due, only open ones past their due_at;
// oldest first.
func listDecisions(ctx context.Context, db *sql.DB, status, owner string, due bool, now time.Time) ([]*Decision, error) {
	q := "SELECT " + decisionColumns + " FROM decisions WHERE (? IN ('', 'all') OR status = ?) AND (? = '' OR owner = ?)"
	args := []any{status, status, owner, owner}
	if due {
		q += " AND status = 'open' AND due_at != '' AND due_at <= ?"
		args = append(args, ts(now))
	}
	rows, err := db.QueryContext(ctx, q+" ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []*Decision{}
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, d)
	}
	return list, rows.Err()
}
