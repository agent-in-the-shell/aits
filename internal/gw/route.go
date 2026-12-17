package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/agent-in-the-shell/aits/internal/store"
)

// Routes is a routes file (#184): which route each event goes to. aits-gw
// only reads it; the program that owns the routes writes it, so aits-gw
// knows nothing of how they are kept (P15(4)). Version 1 routes inbox.file
// events only. Version 2 (#190) also declares the other kinds it routes,
// such as the events of producers that put them with "event put"; an event
// of a kind it does not declare is recorded but never routed or queued
// (fail closed), and status and route check report it.
type Routes struct {
	Version int `json:"version"`
	// Kinds declares the event kinds besides inbox.file that may be routed
	// (version 2).
	Kinds map[string]KindSpec `json:"kinds,omitempty"`
	// Rules are tried in order; the first that matches gives the route.
	Rules []Rule `json:"rules"`
	// Ambiguous is the route of an event that rules of one group send to
	// more than one route.
	Ambiguous string `json:"ambiguous"`
	// DoneDir names the subdirectory of an inbox where its consumer files
	// what it handled (such as "done"); serve acks a delivery whose file is
	// there (#186). "" acks none that way.
	DoneDir string `json:"done_dir,omitempty"`
}

// KindSpec is what a routes file says of a declared kind.
type KindSpec struct {
	// ExpireAfter acks a delivery of this kind that waited this long with
	// nobody claiming it (acked_how expired): events of a kind that only
	// matter while someone waits for them, such as a pane stopping (#194).
	ExpireAfter string `json:"expire_after,omitempty"`

	expireAfter time.Duration
}

// Rule matches an event. Every condition given must hold; a rule with none
// matches every event. Fields are the strings of an inbox.file event's file
// (a JSON object), and the payload of any other event.
type Rule struct {
	Route string `json:"route"`
	// Event matches the event's kind (version 2).
	Event []string `json:"event,omitempty"`
	// Inbox matches an inbox.file event whose file was first seen in this
	// --inbox DIR; never another kind.
	Inbox string `json:"inbox,omitempty"`
	// Kind matches the "kind" field.
	Kind []string `json:"kind,omitempty"`
	// Field and Glob match the first of the file's Field strings that is not
	// empty against the globs: '*' is any run of characters, '?' any one.
	// No such field, or only empty ones, never matches.
	Field []string `json:"field,omitempty"`
	Glob  []string `json:"glob,omitempty"`
	// Group: when the first matching rule has a group, every rule of that
	// group is tried, and more than one route among them is ambiguous.
	Group string `json:"group,omitempty"`
	// Requires lists the evidence an ack of an event this rule routes must
	// give: KEY → a string the value must contain, such as a link's host.
	Requires map[string]string `json:"requires,omitempty"`
	// Role is "owner" (the default) or "fyi" (#197). The first owner rule
	// that matches gives the event's one owner delivery; every fyi rule that
	// matches gives its route a copy to read, unless that route is the
	// owner.
	Role string `json:"role,omitempty"`
	// Urgent hands the owner delivery out before others that have not
	// waited too long (#197).
	Urgent bool `json:"urgent,omitempty"`

	globs []*regexp.Regexp
}

// maxRoutes bounds the routes file.
const maxRoutes = 1 << 20

// errRoutes is a routes file that cannot be used.
type errRoutes struct{ msg string }

func (e errRoutes) Error() string { return e.msg }

// loadRoutes reads and checks the routes file at path.
func loadRoutes(path string) (*Routes, error) {
	f, _, err := store.OpenRegular(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, errRoutes{fmt.Sprintf("routes file %s: %v", path, err)}
	}
	b, err := io.ReadAll(io.LimitReader(f, maxRoutes+1))
	f.Close()
	if err != nil {
		return nil, errRoutes{fmt.Sprintf("routes file %s: %v", path, err)}
	}
	if len(b) > maxRoutes {
		return nil, errRoutes{fmt.Sprintf("routes file %s is larger than %d bytes", path, maxRoutes)}
	}
	return parseRoutes(path, b)
}

func parseRoutes(path string, b []byte) (*Routes, error) {
	bad := func(format string, a ...any) error {
		return errRoutes{fmt.Sprintf("routes file %s: ", path) + fmt.Sprintf(format, a...)}
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	var r Routes
	if err := dec.Decode(&r); err != nil {
		return nil, bad("%v", err)
	}
	if r.Version != 1 && r.Version != 2 {
		return nil, bad("version is %d; this aits-gw reads versions 1 and 2", r.Version)
	}
	if r.Version == 1 && r.Kinds != nil {
		return nil, bad("kinds needs version 2")
	}
	for k := range r.Kinds {
		if why := validName(k); why != "" {
			return nil, bad("kind %q %s", k, why)
		}
		if k == inboxKind || internalKind(k) {
			return nil, bad("kind %q is aits-gw's own: inbox.file is always routed; decision.*, item.*, escalation.* and producer.* never", k)
		}
		if spec := r.Kinds[k]; spec.ExpireAfter != "" {
			d, err := time.ParseDuration(spec.ExpireAfter)
			if err != nil || d <= 0 {
				return nil, bad("kind %s: expire_after %q is not a positive duration such as 24h", k, spec.ExpireAfter)
			}
			spec.expireAfter = d
			r.Kinds[k] = spec
		}
	}
	if len(r.Rules) == 0 {
		return nil, bad("has no rules")
	}
	if d := r.DoneDir; d != "" && (d == "." || d == ".." || strings.ContainsAny(d, `/\`) || strings.HasPrefix(d, ".")) {
		return nil, bad("done_dir %q is not one directory name", d)
	}
	if why := validName(r.Ambiguous); r.Ambiguous != "" && why != "" {
		return nil, bad("ambiguous route %q %s", r.Ambiguous, why)
	}
	for i := range r.Rules {
		rule := &r.Rules[i]
		if why := validName(rule.Route); why != "" {
			return nil, bad("rule %d: route %q %s", i+1, rule.Route, why)
		}
		if len(rule.Event) > 0 && r.Version == 1 {
			return nil, bad("rule %d: event needs version 2", i+1)
		}
		for _, k := range rule.Event {
			if !r.declared(k) {
				return nil, bad("rule %d: event %q is not inbox.file or a declared kind", i+1, k)
			}
		}
		if rule.Inbox != "" && !filepath.IsAbs(rule.Inbox) {
			return nil, bad("rule %d: inbox %q is not absolute", i+1, rule.Inbox)
		}
		if (len(rule.Field) == 0) != (len(rule.Glob) == 0) {
			return nil, bad("rule %d: field and glob go together", i+1)
		}
		for _, g := range rule.Glob {
			if g == "" || strings.ContainsAny(g, `[]\`) {
				return nil, bad("rule %d: glob %q: only '*' and '?' are special, and [, ] and \\ are not allowed", i+1, g)
			}
			re := "^" + strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(g)) + "$"
			rule.globs = append(rule.globs, regexp.MustCompile("(?s)"+re))
		}
		for k := range rule.Requires {
			if why := validName(k); why != "" {
				return nil, bad("rule %d: requires key %q %s", i+1, k, why)
			}
		}
		switch rule.Role {
		case "", roleOwner:
		case roleFYI:
			if rule.Group != "" || len(rule.Requires) > 0 || rule.Urgent {
				return nil, bad("rule %d: an fyi rule takes no group, requires or urgent", i+1)
			}
		default:
			return nil, bad("rule %d: role %q is not owner or fyi", i+1, rule.Role)
		}
		if rule.Group != "" && r.Ambiguous == "" {
			return nil, bad("rule %d has a group, so the file needs an ambiguous route", i+1)
		}
	}
	return &r, nil
}

// routed is where an event goes: the route, the 1-based rule that gave it
// (0: none matched), and the routes of an ambiguous group.
type routed struct {
	Route     string   `json:"route"`
	Rule      int      `json:"rule"`
	Ambiguous []string `json:"ambiguous,omitempty"`
	// FYI are the routes that get a copy to read, the owner route excluded.
	FYI    []string `json:"fyi,omitempty"`
	Urgent bool     `json:"urgent,omitempty"`
}

// Delivery roles (#197).
const (
	roleOwner = "owner"
	roleFYI   = "fyi"
)

func (rule *Rule) fyi() bool { return rule.Role == roleFYI }

// requires is the evidence an ack of an event routed so must give: the
// matching rule's, unless the route is the ambiguous one.
func (r *Routes) requires(to routed) map[string]string {
	if to.Rule == 0 || len(to.Ambiguous) > 0 {
		return nil
	}
	return r.Rules[to.Rule-1].Requires
}

// fileFields are the strings of the inbox file's JSON object; a file that is
// not one has none.
func fileFields(payload map[string]string) map[string]string {
	var obj map[string]any
	_ = json.Unmarshal([]byte(payload["content"]), &obj)
	fields := map[string]string{}
	for k, v := range obj {
		if s, ok := v.(string); ok {
			fields[k] = s
		}
	}
	return fields
}

// declared reports whether r routes events of kind: inbox.file always, and
// in version 2 the kinds it declares.
func (r *Routes) declared(kind string) bool {
	_, ok := r.Kinds[kind]
	return kind == inboxKind || ok
}

// routable reports whether aits-gw ever routes events of kind by a routes
// file: internal events (decision.*, item.*) go straight to their recipient.
func routable(kind string) bool { return !internalKind(kind) }

func (rule *Rule) match(kind, inbox string, fields map[string]string) bool {
	if len(rule.Event) > 0 && !slices.Contains(rule.Event, kind) {
		return false
	}
	if rule.Inbox != "" && (kind != inboxKind || rule.Inbox != inbox) {
		return false
	}
	if len(rule.Kind) > 0 && !slices.Contains(rule.Kind, fields["kind"]) {
		return false
	}
	if len(rule.Field) > 0 {
		value := ""
		for _, f := range rule.Field {
			if value = fields[f]; value != "" {
				break
			}
		}
		if value == "" || !slices.ContainsFunc(rule.globs, func(re *regexp.Regexp) bool { return re.MatchString(value) }) {
			return false
		}
	}
	return true
}

// route returns where an event of kind with this payload goes: its owner
// route, by the first owner rule that matches, and the routes of the fyi
// rules that match. The caller checks that kind is declared.
func (r *Routes) route(kind string, payload map[string]string) routed {
	fields, inbox := payload, ""
	if kind == inboxKind {
		fields, inbox = fileFields(payload), payload["inbox"]
	}
	to := r.owner(kind, inbox, fields)
	for i := range r.Rules {
		rule := &r.Rules[i]
		if rule.fyi() && rule.Route != to.Route && !slices.Contains(to.FYI, rule.Route) && rule.match(kind, inbox, fields) {
			to.FYI = append(to.FYI, rule.Route)
		}
	}
	slices.Sort(to.FYI)
	return to
}

// owner is the owner part of route.
func (r *Routes) owner(kind, inbox string, fields map[string]string) routed {
	for i := range r.Rules {
		rule := &r.Rules[i]
		if rule.fyi() || !rule.match(kind, inbox, fields) {
			continue
		}
		if rule.Group == "" {
			return routed{Route: rule.Route, Rule: i + 1, Urgent: rule.Urgent}
		}
		var to []string
		for j := range r.Rules {
			if o := &r.Rules[j]; o.Group == rule.Group && !o.fyi() && !slices.Contains(to, o.Route) && o.match(kind, inbox, fields) {
				to = append(to, o.Route)
			}
		}
		if len(to) == 1 {
			return routed{Route: rule.Route, Rule: i + 1, Urgent: rule.Urgent}
		}
		slices.Sort(to)
		return routed{Route: r.Ambiguous, Rule: i + 1, Ambiguous: to}
	}
	return routed{}
}

// routesFile is the routes file serve follows: loaded again when its mtime
// or size changes; a file that cannot be used keeps the routes last loaded
// and is reported once per change.
type routesFile struct {
	path     string
	routes   *Routes
	mtime    time.Time
	size     int64
	reported bool
}

func (f *routesFile) refresh(stderr io.Writer) {
	fi, err := os.Stat(f.path)
	if err == nil && f.routes != nil && fi.ModTime().Equal(f.mtime) && fi.Size() == f.size {
		return
	}
	var r *Routes
	if err == nil {
		r, err = loadRoutes(f.path)
	}
	if err != nil {
		if !f.reported {
			fmt.Fprintf(stderr, "aits-gw: %v; keeping the routes loaded before\n", err)
			f.reported = true
		}
		return
	}
	f.routes, f.mtime, f.size, f.reported = r, fi.ModTime(), fi.Size(), false
}

// undeclared is the note of an event recorded with no route because its
// kind was not declared; it is routed once a routes file declares it.
const undeclared = "undeclared"

// recordRoutes records the route of every event that has none, and of every
// event noted undeclared whose kind is now declared, and returns how many
// it recorded. With a version 1 file, only inbox.file events are routed;
// with version 2, an event of a kind it does not declare is recorded as
// undeclared, with no route and no delivery. Routes recorded stay as they
// were when the rules change: each is where the event went then.
func recordRoutes(ctx context.Context, db *sql.DB, r *Routes, now time.Time) (int, error) {
	rows, err := db.QueryContext(ctx, `SELECT e.id, e.kind, e.payload, COALESCE(r.note, '') FROM events e
		LEFT JOIN event_routes r ON r.event_id = e.id
		WHERE (r.event_id IS NULL OR r.note = ?) AND (? = 2 OR e.kind = ?)`, undeclared, r.Version, inboxKind)
	if err != nil {
		return 0, err
	}
	type todo struct {
		id   string
		to   routed
		note string
	}
	var list []todo
	for rows.Next() {
		var id, kind, raw, note string
		if err := rows.Scan(&id, &kind, &raw, &note); err != nil {
			rows.Close()
			return 0, err
		}
		if !routable(kind) {
			continue
		}
		if !r.declared(kind) {
			if note != undeclared {
				list = append(list, todo{id, routed{}, undeclared})
			}
			continue
		}
		var payload map[string]string
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			rows.Close()
			return 0, fmt.Errorf("event %s: %w", id, err)
		}
		list = append(list, todo{id, r.route(kind, payload), ""})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	at := now.UTC().Format(time.RFC3339Nano)
	for _, t := range list {
		if t.note == "" {
			if err := dispatchRouting(ctx, db, t.id, &t.to, now); err != nil {
				return 0, err
			}
		}
		// The delivery first: a crash before the route is recorded routes
		// the event again, and the delivery is not put twice.
		if t.to.Route != "" {
			if err := queueDelivery(ctx, db, t.id, t.to.Route, roleOwner, t.to.Urgent, r.requires(t.to), at); err != nil {
				return 0, err
			}
		}
		for _, fyi := range t.to.FYI {
			if err := queueDelivery(ctx, db, t.id, fyi, roleFYI, false, nil, at); err != nil {
				return 0, err
			}
		}
		_, err := db.ExecContext(ctx, `INSERT INTO event_routes (event_id, route, rule, ambiguous, routed_at, note)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (event_id) DO UPDATE SET route = excluded.route, rule = excluded.rule,
			ambiguous = excluded.ambiguous, routed_at = excluded.routed_at, note = excluded.note
			WHERE event_routes.note = ?`,
			t.id, t.to.Route, t.to.Rule, strings.Join(t.to.Ambiguous, " "), at, t.note, undeclared)
		if err != nil {
			return 0, err
		}
	}
	return len(list), nil
}

// kindEntry is an event named by its kind and source id.
type kindEntry struct {
	Kind     string `json:"kind"`
	SourceID string `json:"source_id"`
}

// routeEntry is one event in a list of route check.
type routeEntry struct {
	SourceID  string   `json:"source_id"`
	Routed    string   `json:"routed"`
	Rule      int      `json:"rule"`
	Ambiguous []string `json:"ambiguous,omitempty"`
	Actual    string   `json:"actual"`
}

// routeResult is what route check prints.
type routeResult struct {
	Status     string       `json:"status"`
	Events     int          `json:"events"`
	Matched    int          `json:"matched"`
	Mismatched []routeEntry `json:"mismatched"`
	Unrouted   []string     `json:"unrouted"`
	Unknown    []string     `json:"unknown"`
	Undeclared []kindEntry  `json:"undeclared"`
}

// routeCheck routes every inbox.file event put at or after since with r,
// and compares that with where its file is now (actual): the route whose
// inbox rule names the DIR holding it, which is the DIR it was first seen in
// while the file is still there, else another DIR holding a file of the
// event's name, size and content, since a program moved it there. A file found in no DIR, or in a DIR no inbox rule
// names, is unknown: listed, but not a mismatch, since nothing shows where
// it went. It reads dirs and the database and writes nothing.
func routeCheck(ctx context.Context, environ []string, r *Routes, dirs []string, since time.Time, now time.Time) (routeResult, error) {
	res := routeResult{Status: "ok", Mismatched: []routeEntry{}, Unrouted: []string{}, Unknown: []string{}, Undeclared: []kindEntry{}}
	inboxRoute := map[string]string{}
	for _, rule := range r.Rules {
		if rule.Inbox != "" && len(rule.Kind) == 0 && len(rule.Field) == 0 {
			if _, ok := inboxRoute[rule.Inbox]; !ok {
				inboxRoute[rule.Inbox] = rule.Route
			}
		}
	}
	byName := map[string][]inboxFile{}
	for _, dir := range dirs {
		if err := walkInbox(dir, func(path string, d fs.DirEntry) error {
			if uncopyable(d) == "" {
				byName[d.Name()] = append(byName[d.Name()], inboxFile{dir, d.Name(), path})
			}
			return nil
		}); err != nil {
			return res, err
		}
	}
	p, err := resolve(environ)
	if err != nil {
		return res, err
	}
	db, err := openDB(ctx, p.dir)
	if err != nil {
		return res, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT source_id, payload, put_at FROM events WHERE kind = ? ORDER BY source_id", inboxKind)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	for rows.Next() {
		var sourceID, raw, putAt string
		if err := rows.Scan(&sourceID, &raw, &putAt); err != nil {
			return res, err
		}
		if t, err := time.Parse(time.RFC3339Nano, putAt); err == nil && t.Before(since) {
			continue
		}
		var payload map[string]string
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			return res, err
		}
		id := legacyID(sourceID, payload, dirs[0])
		if payload["inbox"] == "" {
			payload["inbox"] = dirs[0]
		}
		res.Events++
		to := r.route(inboxKind, payload)
		if to.Route == "" {
			res.Unrouted = append(res.Unrouted, id)
			continue
		}
		// Where its file is: its own DIR if the file is still there, else
		// another DIR holding the same file, which a program moved there.
		where := ""
		for _, f := range byName[payload["name"]] {
			if where == payload["inbox"] {
				break
			}
			same, err := sameFile(f, payload, now)
			if err != nil {
				return res, err
			}
			if same && (where == "" || f.dir == payload["inbox"]) {
				where = f.dir
			}
		}
		actual := ""
		if where != "" {
			actual = inboxRoute[where]
		}
		switch {
		case actual == "":
			res.Unknown = append(res.Unknown, id)
		case actual == to.Route:
			res.Matched++
		default:
			res.Mismatched = append(res.Mismatched, routeEntry{id, to.Route, to.Rule, to.Ambiguous, actual})
		}
	}
	if err := rows.Err(); err != nil {
		return res, err
	}
	// Events of kinds r does not declare: never routed (fail closed).
	if r.Version == 2 {
		rows, err := db.QueryContext(ctx, "SELECT kind, source_id, put_at FROM events WHERE kind != ? ORDER BY kind, source_id", inboxKind)
		if err != nil {
			return res, err
		}
		defer rows.Close()
		for rows.Next() {
			var kind, sourceID, putAt string
			if err := rows.Scan(&kind, &sourceID, &putAt); err != nil {
				return res, err
			}
			if t, err := time.Parse(time.RFC3339Nano, putAt); err == nil && t.Before(since) {
				continue
			}
			if routable(kind) && !r.declared(kind) {
				res.Undeclared = append(res.Undeclared, kindEntry{kind, sourceID})
			}
		}
		if err := rows.Err(); err != nil {
			return res, err
		}
	}
	if len(res.Mismatched)+len(res.Unrouted)+len(res.Undeclared) > 0 {
		res.Status = "mismatch"
	}
	return res, nil
}

// dispatchRouting applies an event's dispatch id or linked source item
// (#201, #206, #196 R2 rule 3): the owner of the open item they lead to
// owns it, before the routes file's rules, whose route gets an fyi copy; a
// worker event of a closed item reaches its last owner as fyi. It also
// moves the dispatch record on.
func dispatchRouting(ctx context.Context, db *sql.DB, eventID string, to *routed, now time.Time) error {
	var raw string
	if err := db.QueryRowContext(ctx, `SELECT payload FROM events WHERE id = ?`, eventID).Scan(&raw); err != nil {
		return err
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return fmt.Errorf("event %s: %w", eventID, err)
	}
	if payload["dispatch"] == "" && payload["dispatch_hint"] == "" && payload["source_item"] == "" {
		return nil
	}
	if err := dispatchOfEvent(ctx, db, payload, now); err != nil {
		return err
	}
	// A worker's own dispatch id first, then a link of the source item, then
	// a dispatch id hint read off it (#196 R2 rule 3).
	var owner, fyi string
	var err error
	if payload["dispatch"] != "" {
		owner, fyi, err = dispatchRoute(ctx, db, payload)
	} else if owner, err = linkRoute(ctx, db, payload["source_item"]); err == nil && owner == "" && payload["dispatch_hint"] != "" {
		owner, fyi, err = dispatchRoute(ctx, db, payload)
	}
	if err != nil {
		return err
	}
	if owner != "" && owner != to.Route {
		if to.Route != "" && !slices.Contains(to.FYI, to.Route) {
			to.FYI = append(to.FYI, to.Route)
		}
		to.Route, to.Rule, to.Ambiguous = owner, 0, nil
		to.FYI = slices.DeleteFunc(to.FYI, func(r string) bool { return r == owner })
	}
	if fyi != "" && fyi != to.Route && !slices.Contains(to.FYI, fyi) {
		to.FYI = append(to.FYI, fyi)
	}
	slices.Sort(to.FYI)
	return nil
}
