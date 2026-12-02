package session

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// DefaultLimit is the number of results the command asks for by default.
const DefaultLimit = 20

// Query is one search.
type Query struct {
	Terms   []string      // all must occur in the session's text, ignoring case
	Agent   string        // one of Agents(), or "" for all
	Cwd     string        // absolute; only sessions in or below it, as given or with symlinks resolved; "" for any
	Since   time.Duration // only files modified within it; 0 for any
	Limit   int           // at most this many results; at least 1
	Source  string        // "interactive" or "scripted": only sessions started so; "" for all
	Environ []string      // KEY=VALUE, for HOME, CLAUDE_CONFIG_DIR and CODEX_HOME
}

// Sources are the kinds a session can be started as, for Query.Source.
var Sources = []string{"interactive", "scripted"}

// Result is one matching session.
type Result struct {
	Agent     string    `json:"agent"`
	SessionID string    `json:"session_id"`
	Cwd       string    `json:"cwd"`
	UpdatedAt time.Time `json:"updated_at"`
	Snippet   string    `json:"snippet"`
}

// Skipped counts what could not be read, so a partial answer is never silent
// (P6).
type Skipped struct {
	Files int `json:"files"`
	Lines int `json:"lines"`
}

// Output is the answer to a Query.
type Output struct {
	Results []Result `json:"results"`
	Skipped Skipped  `json:"skipped"`
}

// InvalidQueryError means the query was rejected before anything was read.
type InvalidQueryError struct{ Reason string }

func (e *InvalidQueryError) Error() string { return "invalid query: " + e.Reason }

func invalid(format string, a ...any) error {
	return &InvalidQueryError{Reason: fmt.Sprintf(format, a...)}
}

// unsearchable maps an agent aits runs but whose transcripts it cannot read
// to the reason, so the vocabulary stays one (P4) and asking for it is an
// error rather than an empty answer (P6).
var unsearchable = map[string]string{
	"agy": "agy keeps conversations in SQLite with an unpublished schema, so aits cannot search them; " +
		"continue one by the session_id aits reported, or find it with `agy conversations list` (#176)",
}

// Agents returns every agent name, sorted: those whose transcripts are
// searched and those in unsearchable.
func Agents() []string {
	names := append(slices.Collect(maps.Keys(vendors)), slices.Collect(maps.Keys(unsearchable))...)
	slices.Sort(names)
	return names
}

func (q Query) validate() error {
	if len(q.Terms) == 0 {
		return invalid("no search terms")
	}
	if slices.Contains(q.Terms, "") {
		return invalid("empty search term")
	}
	if reason, ok := unsearchable[q.Agent]; ok {
		return invalid("%s", reason)
	}
	if _, ok := vendors[q.Agent]; q.Agent != "" && !ok {
		return invalid("unknown agent %q (one of: %s)", q.Agent, strings.Join(Agents(), ", "))
	}
	if q.Cwd != "" && !filepath.IsAbs(q.Cwd) {
		return invalid("directory %q is not absolute", q.Cwd)
	}
	if q.Since < 0 {
		return invalid("since must be positive, got %s", q.Since)
	}
	if q.Limit < 1 {
		return invalid("limit must be at least 1, got %d", q.Limit)
	}
	if q.Source != "" && !slices.Contains(Sources, q.Source) {
		return invalid("unknown source %q (one of: %s)", q.Source, strings.Join(Sources, ", "))
	}
	for _, name := range q.agents() {
		if _, err := vendors[name].root(q.Environ); err != nil {
			return err
		}
	}
	return nil
}

// agents is the agents whose transcripts the query searches.
func (q Query) agents() []string {
	if q.Agent != "" {
		return []string{q.Agent}
	}
	return slices.Sorted(maps.Keys(vendors))
}
