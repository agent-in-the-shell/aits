package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-in-the-shell/aits/internal/store"
)

const (
	inboxKind  = "inbox.file"
	maxContent = 32 * 1024       // bytes of a file copied into its event
	settle     = 2 * time.Second // how old a file's mtime must be before it is copied
)

// inbox copies the files under directories that other programs own into
// events (#167). It only reads: nothing under its dirs is created, moved,
// rewritten, removed or chmod'ed, so the programs that consume them see
// exactly what they would without aits-gw.
//
// A name is one event across all dirs (#180): a file that one program moves
// from its inbox into another's, under the same name, is not a second event.
type inbox struct {
	dirs []string // absolute, none inside another
	// seen holds the names already recorded, reported or copied: each is read
	// at most once per serve.
	seen map[string]bool
}

// errInbox wraps a failure to walk the inbox; serve exits so its supervisor
// restarts it.
type errInbox struct{ err error }

func (e errInbox) Error() string { return "inbox: " + e.err.Error() }

// openInbox returns the inbox at dirs (see inboxDirs), knowing every name
// already recorded.
func openInbox(ctx context.Context, db *sql.DB, dirs []string) (*inbox, error) {
	in := &inbox{dirs: dirs, seen: map[string]bool{}}
	rows, err := db.QueryContext(ctx, "SELECT source_id FROM events WHERE kind = ?", inboxKind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		in.seen[name] = true
	}
	return in, rows.Err()
}

// walkInbox calls fn for each entry under dir that is not a directory, skipping
// names that start with "." (a writer's temp files, hidden directories). The
// adapter and inbox check walk the same files through it. A failure to walk
// is an errInbox.
func walkInbox(dir string, fn func(path string, d fs.DirEntry) error) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return errInbox{err}
		case path == dir:
			return nil
		case strings.HasPrefix(d.Name(), "."):
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		case d.IsDir():
			return nil
		}
		return fn(path, d)
	})
}

// uncopyable returns why the adapter never copies the entry d, or "".
func uncopyable(d fs.DirEntry) string {
	if !d.Type().IsRegular() {
		return "not a regular file"
	}
	if why := validSource(d.Name()); why != "" {
		return "name " + why
	}
	return ""
}

// scan records each file under the inbox that has settled and has not been
// seen, and returns how many it recorded. A file's source id is its name, so
// a file the consumer moved into a subdirectory is not a second event.
func (in *inbox) scan(ctx context.Context, db *sql.DB, stderr io.Writer, now time.Time) (int, error) {
	n := 0
	for _, dir := range in.dirs {
		if err := in.scanDir(ctx, db, stderr, now, dir, &n); err != nil {
			return n, err
		}
	}
	return n, nil
}

// scanDir is scan for one of the inbox's dirs, counting into n.
func (in *inbox) scanDir(ctx context.Context, db *sql.DB, stderr io.Writer, now time.Time, dir string, n *int) error {
	return walkInbox(dir, func(path string, d fs.DirEntry) error {
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		name := d.Name()
		if in.seen[name] {
			return nil
		}
		skip := func(why string) error {
			in.seen[name] = true
			fmt.Fprintf(stderr, "aits-gw: inbox file %s skipped: %s\n", name, why)
			return nil
		}
		if why := uncopyable(d); why != "" {
			return skip(why)
		}
		fi, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) || err == nil && now.Sub(fi.ModTime()) < settle {
			return nil // moved while we looked, or not settled: seen again later
		}
		var e *Event
		if err == nil {
			e, err = inboxEvent(dir, path, name, now)
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return skip(err.Error())
		}
		if err := record(ctx, db, e, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		in.seen[name] = true
		*n++
		return nil
	})
}

// inboxEvent reads the regular file at path, named name, under the inbox
// dir, into an event.
func inboxEvent(dir, path, name string, now time.Time) (*Event, error) {
	f, fi, err := store.OpenRegular(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxContent+1))
	f.Close()
	if err != nil {
		return nil, err
	}
	sub, _ := filepath.Rel(dir, filepath.Dir(path))
	e := &Event{
		ID:       newID(now),
		Kind:     inboxKind,
		SourceID: name,
		Payload:  map[string]string{"name": name, "inbox": dir, "dir": sub, "size": strconv.FormatInt(fi.Size(), 10)},
		PutAt:    fi.ModTime().UTC().Format(time.RFC3339Nano),
	}
	switch {
	case len(b) > maxContent:
		e.Payload["content_omitted"] = "too_large"
	case !utf8.Valid(b):
		e.Payload["content_omitted"] = "not_utf8"
	default:
		e.Payload["content"] = string(b)
		// Escaping can grow content past the event limit (control characters
		// become \u00XX); then it is omitted, not truncated.
		if enc, _ := json.Marshal(e); len(enc) > maxPayload {
			delete(e.Payload, "content")
			e.Payload["content_omitted"] = "too_large"
		}
	}
	return e, nil
}

// errInboxDirs is an --inbox list serve and check refuse.
type errInboxDirs struct{ msg string }

func (e errInboxDirs) Error() string { return e.msg }

// inboxDirs resolves each --inbox to an absolute path without symlinks and
// refuses one that is not a directory, given twice, or inside another: its
// files would be walked twice.
func inboxDirs(given []string) ([]string, error) {
	var dirs []string
	for _, g := range given {
		d, err := filepath.Abs(g)
		if err == nil {
			d, err = filepath.EvalSymlinks(d)
		}
		var fi os.FileInfo
		if err == nil {
			fi, err = os.Stat(d)
		}
		if err != nil || !fi.IsDir() {
			return nil, errInboxDirs{fmt.Sprintf("--inbox %s is not a directory", g)}
		}
		for _, o := range dirs {
			if within(d, o) || within(o, d) {
				return nil, errInboxDirs{fmt.Sprintf("--inbox %s is the same as or inside another --inbox, or holds one", g)}
			}
		}
		dirs = append(dirs, d)
	}
	return dirs, nil
}

// within reports whether path is dir or under it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
