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
	"slices"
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

// Decision statuses (#200, #196 T4): untold until the super-agent told the
// user, told, answered, executing, then closed as executed, declined,
// withdrawn or expired.
const (
	decUntold    = "untold"
	decTold      = "told"
	decAnswered  = "answered"
	decExecuting = "executing"
	decExecuted  = "executed"
	decDeclined  = "declined"
	decWithdrawn = "withdrawn"
	decExpired   = "expired"
)

// decOpenStatuses are the statuses of a decision that is not closed.
var decOpenStatuses = []string{decUntold, decTold, decAnswered, decExecuting}

func decOpenStatus(s string) bool { return slices.Contains(decOpenStatuses, s) }

// minAnswerTime is the least time the user gets to answer once told: telling
// a decision that expires sooner moves its expiry (#196 T4).
const minAnswerTime = time.Hour

// decisionKind is the prefix of the internal events decisions put:
// to_tell, answered, result, late_answer.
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
	Version        int            `json:"version"`
	AnswerSeq      int            `json:"answer_seq"`
	ToldAt         string         `json:"told_at,omitempty"`
	Item           string         `json:"item,omitempty"`
	Extensions     int            `json:"extensions"`
	Urgent         bool           `json:"urgent,omitempty"`
	History        []historyEntry `json:"history,omitempty"`
}

type historyEntry struct {
	At     string          `json:"at"`
	By     string          `json:"by"`
	Change json.RawMessage `json:"change"`
}

// errDecision is a decision step that cannot be taken; code is the error
// code (decision_not_found, not_open, not_answered, not_executing,
// not_allowed, stale_answer, extension_limit, invalid_input).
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
	Item                                                 string
	Urgent                                               bool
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

// openDecision opens r, untold, and sends the super-agent a decision.to_tell
// delivery (urgent if r is). When (owner, key) already has an open
// decision, it updates that one to r and reports updated; a different
// raiser is noted in its history. A supersedes that names no decision, or
// an open one, is refused, as is an item that does not exist.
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
			if decOpenStatus(old.Status) {
				return errDecision{"invalid_input", fmt.Sprintf("--supersedes %s is still %s: withdraw it first, or open with its --key to update it", old.ID, old.Status)}
			}
		}
		if r.Item != "" {
			if _, err := getItem(ctx, c, r.Item, false); err != nil {
				return errDecision{"invalid_input", fmt.Sprintf("--item: %v", err)}
			}
		}
		var id string
		err := c.QueryRowContext(ctx, `SELECT id FROM decisions WHERE owner = ? AND key = ?
			AND status IN ('untold', 'told', 'answered', 'executing')`, r.Owner, r.Key).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			id = newDecisionID(now)
			_, err = c.ExecContext(ctx, `INSERT INTO decisions (id, key, owner, raised_by, question, options, recommendation,
				links, executor, supersedes, status, created_at, updated_at, due_at, expires_at, item, urgent)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'untold', ?, ?, ?, ?, ?, ?)`,
				id, r.Key, r.Owner, r.RaisedBy, r.Question, jsonString(r.Options), jsonString(r.Recommendation),
				jsonString(r.Links), r.Executor, r.Supersedes, ts(now), ts(now), at(r.Due), at(r.Expires), r.Item, r.Urgent)
			if err == nil {
				err = addHistory(ctx, c, id, r.RaisedBy, now, map[string]any{"opened": true})
			}
			if err == nil {
				d, err = getDecision(ctx, c, id, false)
			}
			if err == nil {
				err = putDecisionEvent(ctx, c, d, "to_tell", superAgent, roleOwner, d.Urgent, now)
			}
			return err
		case err == nil:
			updated = true
			_, err = c.ExecContext(ctx, `UPDATE decisions SET question = ?, options = ?, recommendation = ?,
				links = ?, executor = ?, updated_at = ?, due_at = ?, expires_at = ?, version = version + 1 WHERE id = ?`,
				r.Question, jsonString(r.Options), jsonString(r.Recommendation), jsonString(r.Links),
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
	status, created_at, updated_at, due_at, expires_at, answer, closed_reason, executed_at, result,
	version, answer_seq, told_at, item, extensions, urgent`

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanDecision(row scanner) (*Decision, error) {
	var d Decision
	var opts, rec, links, ans string
	if err := row.Scan(&d.ID, &d.Key, &d.Owner, &d.RaisedBy, &d.Question, &opts, &rec, &links, &d.Executor, &d.Supersedes,
		&d.Status, &d.CreatedAt, &d.UpdatedAt, &d.DueAt, &d.ExpiresAt, &ans, &d.ClosedReason, &d.ExecutedAt, &d.Result,
		&d.Version, &d.AnswerSeq, &d.ToldAt, &d.Item, &d.Extensions, &d.Urgent); err != nil {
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

// putDecisionEvent puts internal event decision.<what> about d for route
// as role, inside c's transaction (#196 T6).
func putDecisionEvent(ctx context.Context, c *sql.Conn, d *Decision, what, route, role string, urgent bool, now time.Time) error {
	payload := map[string]string{"decision": d.ID, "key": d.Key, "owner": d.Owner, "question": d.Question,
		"recommendation": jsonString(d.Recommendation), "status": d.Status, "version": fmt.Sprint(d.Version),
		"answer_seq": fmt.Sprint(d.AnswerSeq)}
	if d.Answer != nil {
		payload["answer"] = jsonString(d.Answer)
	}
	if d.Item != "" {
		payload["item"] = d.Item
	}
	return putInternalUrgent(ctx, c, decisionKind+what, d.ID, d.Version, route, role, payload, urgent, now)
}

// saveDecision writes d's status, answer and closing fields back with its
// version bumped, and notes change in its history.
func saveDecision(ctx context.Context, c *sql.Conn, d *Decision, by string, change map[string]any, now time.Time) error {
	d.Version++
	d.UpdatedAt = ts(now)
	ans := "{}"
	if d.Answer != nil {
		ans = jsonString(d.Answer)
	}
	_, err := c.ExecContext(ctx, `UPDATE decisions SET key = ?, owner = ?, executor = ?, status = ?, answer = ?, answer_seq = ?,
		closed_reason = ?, executed_at = ?, result = ?, told_at = ?, expires_at = ?, extensions = ?, item = ?,
		version = ?, updated_at = ? WHERE id = ?`,
		d.Key, d.Owner, d.Executor, d.Status, ans, d.AnswerSeq, d.ClosedReason, d.ExecutedAt, d.Result, d.ToldAt, d.ExpiresAt,
		d.Extensions, d.Item, d.Version, d.UpdatedAt, d.ID)
	if err != nil {
		return err
	}
	return addHistory(ctx, c, d.ID, by, now, change)
}

// closeDecisionConn closes d as status, saving it, and sends decision.result
// to its owner and executor except by, and an fyi copy to the super-agent
// when the user was told of it.
func closeDecisionConn(ctx context.Context, c *sql.Conn, d *Decision, status, by string, change map[string]any, now time.Time) error {
	d.Status = status
	if err := saveDecision(ctx, c, d, by, change, now); err != nil {
		return err
	}
	if err := endDispatches(ctx, c, d.ID, now); err != nil {
		return err
	}
	var to []string
	for _, r := range []string{d.Owner, d.Executor} {
		if r != by && !slices.Contains(to, r) {
			to = append(to, r)
		}
	}
	for _, r := range to {
		if err := putDecisionEvent(ctx, c, d, "result", r, roleOwner, false, now); err != nil {
			return err
		}
	}
	if d.ToldAt != "" && by != superAgent && !slices.Contains(to, superAgent) {
		return putDecisionEvent(ctx, c, d, "result", superAgent, roleFYI, false, now)
	}
	return nil
}

func decisionByName(by string) error {
	if why := validName(by); why != "" {
		return errDecision{"invalid_input", fmt.Sprintf("--by %q %s", by, why)}
	}
	return nil
}

// toldDecision records that the super-agent told the user of untold
// decision id. A decision that would expire within minAnswerTime gets
// that long from now.
func toldDecision(ctx context.Context, db *sql.DB, id, by string, now time.Time) (*Decision, error) {
	if by != superAgent {
		return nil, errDecision{"not_allowed", fmt.Sprintf("only %s tells the user, not %s", superAgent, by)}
	}
	var d *Decision
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDecision(ctx, c, id, false); err != nil {
			return err
		}
		if d.Status != decUntold {
			return errDecision{"not_open", fmt.Sprintf("decision %s is %s, not untold", id, d.Status)}
		}
		d.Status, d.ToldAt = decTold, ts(now)
		change := map[string]any{"told": d.ToldAt}
		if d.ExpiresAt != "" && d.ExpiresAt < ts(now.Add(minAnswerTime)) {
			d.ExpiresAt = ts(now.Add(minAnswerTime))
			change["expires_at"] = d.ExpiresAt
		}
		return saveDecision(ctx, c, d, by, change, now)
	})
	return d, err
}

// answerDecision records the user's answer to decision id: an option of
// its, free text, or both. An untold, told or answered decision becomes
// answered; an executing one stays executing, its owner told of the new
// answer. Each answer bumps answer_seq and is queued to the executor as a
// decision.answered event. An answer to a closed decision is refused, but
// recorded, and the super-agent gets a decision.late_answer delivery (the
// owner an fyi copy) to decide whether to ask again.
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
	var late error
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDecision(ctx, c, id, false); err != nil {
			return err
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
		if !decOpenStatus(d.Status) {
			late = errDecision{"not_open", fmt.Sprintf("decision %s is %s: the answer is recorded as late, and the super-agent is told", id, d.Status)}
			if err := addHistory(ctx, c, id, a.By, now, map[string]any{"late_answer": a}); err != nil {
				return err
			}
			late := *d
			late.Answer = &a
			if err := putDecisionEvent(ctx, c, &late, "late_answer", superAgent, roleOwner, false, now); err != nil {
				return err
			}
			if d.Owner != superAgent {
				return putDecisionEvent(ctx, c, &late, "late_answer", d.Owner, roleFYI, false, now)
			}
			return nil
		}
		reanswer := d.Status == decExecuting
		if !reanswer {
			d.Status = decAnswered
		}
		d.Answer, d.AnswerSeq = &a, d.AnswerSeq+1
		if err := saveDecision(ctx, c, d, a.By, map[string]any{"answered": a, "answer_seq": d.AnswerSeq, "while_executing": reanswer}, now); err != nil {
			return err
		}
		return putDecisionEvent(ctx, c, d, "answered", d.Executor, roleOwner, d.Urgent, now)
	})
	if err == nil && late != nil {
		return d, late
	}
	return d, err
}

// executingConn marks answered decision id executing by its owner or
// executor, who read answer seq; inside c's transaction.
func executingConn(ctx context.Context, c *sql.Conn, id, by string, seq int, now time.Time) (*Decision, error) {
	d, err := getDecision(ctx, c, id, false)
	if err != nil {
		return nil, err
	}
	if by != d.Owner && by != d.Executor {
		return nil, errDecision{"not_allowed", fmt.Sprintf("only %s's owner or executor marks it executing, not %s", id, by)}
	}
	if d.Status != decAnswered {
		return nil, errDecision{"not_answered", fmt.Sprintf("decision %s is %s, not answered", id, d.Status)}
	}
	if seq != d.AnswerSeq {
		return nil, errDecision{"stale_answer", fmt.Sprintf("decision %s has answer %d, not %d: read the latest answer and decide again", id, d.AnswerSeq, seq)}
	}
	d.Status = decExecuting
	return d, saveDecision(ctx, c, d, by, map[string]any{"executing": seq}, now)
}

func executingDecision(ctx context.Context, db *sql.DB, id, by string, seq int, now time.Time) (*Decision, error) {
	var d *Decision
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		d, err = executingConn(ctx, c, id, by, seq, now)
		return err
	})
	return d, err
}

// executedDecision closes executing decision id as executed, with result.
func executedDecision(ctx context.Context, db *sql.DB, id, by, result string, now time.Time) (*Decision, error) {
	if err := decisionByName(by); err != nil {
		return nil, err
	}
	var d *Decision
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDecision(ctx, c, id, false); err != nil {
			return err
		}
		if d.Status != decExecuting {
			return errDecision{"not_executing", fmt.Sprintf("decision %s is %s: mark it executing (with the answer you read) before executed", id, d.Status)}
		}
		d.ExecutedAt, d.Result = ts(now), result
		return closeDecisionConn(ctx, c, d, decExecuted, by, map[string]any{"executed": result}, now)
	})
	return d, err
}

// declineDecision closes answered or executing decision id as declined:
// its owner will not carry the answer out, for reason.
func declineDecision(ctx context.Context, db *sql.DB, id, by, reason string, now time.Time) (*Decision, error) {
	if err := decisionByName(by); err != nil {
		return nil, err
	}
	if strings.TrimSpace(reason) == "" {
		return nil, errDecision{"invalid_input", "decline needs --reason"}
	}
	var d *Decision
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDecision(ctx, c, id, false); err != nil {
			return err
		}
		if d.Status != decAnswered && d.Status != decExecuting {
			return errDecision{"not_answered", fmt.Sprintf("decision %s is %s, not answered or executing", id, d.Status)}
		}
		if by != d.Owner && by != d.Executor {
			return errDecision{"not_allowed", fmt.Sprintf("only %s's owner or executor declines it, not %s", id, by)}
		}
		d.ClosedReason = reason
		return closeDecisionConn(ctx, c, d, decDeclined, by, map[string]any{"declined": reason}, now)
	})
	return d, err
}

// withdrawDecision closes decision id, not yet executing, noting why.
func withdrawDecision(ctx context.Context, db *sql.DB, id, by, reason string, now time.Time) (*Decision, error) {
	if err := decisionByName(by); err != nil {
		return nil, err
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
		return withdrawConn(ctx, c, d, by, reason, now)
	})
	return d, err
}

func withdrawConn(ctx context.Context, c *sql.Conn, d *Decision, by, reason string, now time.Time) error {
	if d.Status != decUntold && d.Status != decTold && d.Status != decAnswered {
		return errDecision{"not_open", fmt.Sprintf("decision %s is %s: only an untold, told or answered one can be withdrawn", d.ID, d.Status)}
	}
	d.ClosedReason = reason
	return closeDecisionConn(ctx, c, d, decWithdrawn, by, map[string]any{"withdrawn": reason}, now)
}

// extendDecision moves open decision id's expiry, at most maxExtensions
// times; only its owner may.
func extendDecision(ctx context.Context, db *sql.DB, id, by, reason string, expires time.Time, now time.Time) (*Decision, error) {
	if strings.TrimSpace(reason) == "" || !expires.After(now) {
		return nil, errDecision{"invalid_input", "extend needs --reason and an --expires in the future"}
	}
	var d *Decision
	err := immediate(ctx, db, func(c *sql.Conn) error {
		var err error
		if d, err = getDecision(ctx, c, id, false); err != nil {
			return err
		}
		if !decOpenStatus(d.Status) {
			return errDecision{"not_open", fmt.Sprintf("decision %s is %s", id, d.Status)}
		}
		if by != d.Owner {
			return errDecision{"not_allowed", fmt.Sprintf("only %s's owner extends it, not %s", id, by)}
		}
		if d.Extensions >= maxExtensions {
			return errDecision{"extension_limit", fmt.Sprintf("decision %s was extended %d times already; it escalates instead", id, d.Extensions)}
		}
		d.ExpiresAt, d.Extensions = ts(expires), d.Extensions+1
		return saveDecision(ctx, c, d, by, map[string]any{"extended": d.ExpiresAt, "reason": reason}, now)
	})
	return d, err
}

// expireDecisions closes each told decision whose expires_at passed as
// expired, with its result sent as for any close; serve runs it every
// poll. An untold decision never expires: the user was never asked (#196
// T4). It returns how many it expired.
func expireDecisions(ctx context.Context, db *sql.DB, now time.Time) (int, error) {
	rows, err := db.QueryContext(ctx, "SELECT id FROM decisions WHERE status = 'told' AND expires_at != '' AND expires_at <= ?", ts(now))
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
			if err != nil || d.Status != decTold {
				return err
			}
			n++
			return closeDecisionConn(ctx, c, d, decExpired, "aits-gw", map[string]any{"expired": d.ExpiresAt}, now)
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// itemDecisions applies a change of item it to its decisions that are not
// closed, inside c's transaction (#196 T2): when it closes they are
// withdrawn unless executing; when it moves to another owner (transfer, or
// merge into another item) they move with it.
func itemDecisions(ctx context.Context, c *sql.Conn, it *Item, from, into string, now time.Time) error {
	rows, err := c.QueryContext(ctx, `SELECT `+decisionColumns+` FROM decisions WHERE item = ?
		AND status IN ('untold', 'told', 'answered', 'executing')`, it.ID)
	if err != nil {
		return err
	}
	var list []*Decision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range list {
		if into == "" && it.Status != itemOpen {
			if d.Status == decExecuting {
				continue
			}
			if err := withdrawConn(ctx, c, d, gwOpener, "item "+it.ID+" "+it.Status, now); err != nil {
				return err
			}
			continue
		}
		change := map[string]any{"item_moved": it.ID}
		if into != "" {
			d.Item = into
			change["item"] = into
		}
		if d.Owner == from {
			d.Owner = it.Owner
			// The new owner may have an open decision with the same key
			// (#196 R9): both stay open, this one keyed apart, and the new
			// owner gets an item to sort them out.
			var other string
			err := c.QueryRowContext(ctx, `SELECT id FROM decisions WHERE owner = ? AND key = ? AND id != ?
				AND status IN ('untold', 'told', 'answered', 'executing')`, d.Owner, d.Key, d.ID).Scan(&other)
			if err == nil {
				change["key"] = d.Key + "@" + d.ID
				change["same_key_as"] = other
				if _, _, err := openItemConn(ctx, c, openItemRequest{Owner: d.Owner, Key: "task:resolve:same-key:" + d.Key,
					Title: fmt.Sprintf("Decisions %s and %s ask the same (%s): keep one, withdraw the other", other, d.ID, d.Key),
					By:    gwOpener, Due: now.Add(24 * time.Hour)}, now); err != nil {
					return err
				}
				d.Key = d.Key + "@" + d.ID
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if d.Executor == from {
			d.Executor = it.Owner
		}
		if err := saveDecision(ctx, c, d, gwOpener, change, now); err != nil {
			return err
		}
	}
	return nil
}

// listDecisions returns decisions by status: one status, "open" for every
// one not closed, or "" or "all" for every one; by owner ("" for all) and,
// with due, only open ones past their due_at; oldest first.
func listDecisions(ctx context.Context, db *sql.DB, status, owner string, due bool, now time.Time) ([]*Decision, error) {
	q := `SELECT ` + decisionColumns + ` FROM decisions WHERE (? IN ('', 'all') OR status = ?
		OR ? = 'open' AND status IN ('untold', 'told', 'answered', 'executing')) AND (? = '' OR owner = ?)`
	args := []any{status, status, status, owner, owner}
	if due {
		q += " AND status IN ('untold', 'told', 'answered', 'executing') AND due_at != '' AND due_at <= ?"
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

// ackExecuting marks decision dec executing, by the route of delivery id
// which read answer seq, and acks that delivery with dec as its follow-up,
// in one transaction (#196 R3: record before acting).
func ackExecuting(ctx context.Context, db *sql.DB, id string, evidence map[string]string, dec string, seq int, k stepCheck, now time.Time) (*delivery, error) {
	var d *delivery
	err := immediate(ctx, db, func(c *sql.Conn) error {
		held, err := getDelivery(ctx, c, id)
		if err != nil {
			return err
		}
		if _, err := executingConn(ctx, c, dec, held.Route, seq, now); err != nil {
			return err
		}
		d, err = ackConn(ctx, c, id, evidence, followUp{item: dec}, k, now)
		return err
	})
	return d, err
}
