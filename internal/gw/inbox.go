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
// A file's source id is its inbox and name (inboxID, #182): the same name in
// two inboxes, such as one message sent to two programs, is two events, and
// a file moved into a subdirectory of its inbox (done/) stays one.
type inbox struct {
	dirs []string // absolute, none inside another
	// seen holds the source ids already recorded, reported or copied: each is
	// read at most once per serve.
	seen map[string]bool
}

// inboxID is the source id of the file named name in the inbox dir.
func inboxID(dir, name string) string { return dir + "/" + name }

// legacyID is the source id an inbox.file event recorded before #182 has
// now. Those used the bare name; the inbox is the payload's, which only
// events recorded with several --inbox carry, else first, the first --inbox:
// before several were allowed, there was only one.
func legacyID(sourceID string, payload map[string]string, first string) string {
	if strings.Contains(sourceID, "/") { // already an inboxID: names hold no "/"
		return sourceID
	}
	dir := payload["inbox"]
	if dir == "" {
		dir = first
	}
	return inboxID(dir, sourceID)
}

// backupBeforeIDs is the copy of gw.db taken before its inbox.file source ids
// are rewritten (adoptIDs).
const backupBeforeIDs = "gw.db.before-inbox-ids"

// adoptIDs rewrites the inbox.file events recorded before #182 to their
// inboxID (legacyID), adding the inbox to the payload of those that lack it.
// It first copies the database to dir/backupBeforeIDs, unless that copy
// exists. Events already rewritten are left alone, so running it again
// changes nothing; it returns how many it rewrote.
func adoptIDs(ctx context.Context, db *sql.DB, dir, first string) (int, error) {
	var old int
	q := "SELECT COUNT(*) FROM events WHERE kind = ? AND instr(source_id, '/') = 0"
	if err := db.QueryRowContext(ctx, q, inboxKind).Scan(&old); err != nil || old == 0 {
		return 0, err
	}
	// The copy is made into an empty 0600 file (P7), which VACUUM INTO
	// accepts; an empty one left by a failed copy is filled this time.
	backup := filepath.Join(dir, backupBeforeIDs)
	fi, err := os.Lstat(backup)
	if errors.Is(err, fs.ErrNotExist) || err == nil && fi.Mode().IsRegular() && fi.Size() == 0 {
		if err := store.Touch(backup); err != nil {
			return 0, err
		}
		if _, err := db.ExecContext(ctx, "VACUUM INTO ?", backup); err != nil {
			return 0, fmt.Errorf("back up gw.db before rewriting inbox source ids: %w", err)
		}
	} else if err != nil {
		return 0, err
	}
	// BEGIN IMMEDIATE takes the write lock first, waiting for it as
	// busy_timeout says: a read that later wants to write fails at once
	// with SQLITE_BUSY if another process (a status) holds it then.
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	rows, err := conn.QueryContext(ctx, "SELECT id, source_id, payload FROM events WHERE kind = ? AND instr(source_id, '/') = 0", inboxKind)
	if err != nil {
		return 0, err
	}
	type change struct{ id, sourceID, payload string }
	var changes []change
	for rows.Next() {
		var id, sourceID, raw string
		if err := rows.Scan(&id, &sourceID, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		var payload map[string]string
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			rows.Close()
			return 0, fmt.Errorf("event %s: %w", id, err)
		}
		if payload["inbox"] == "" {
			payload["inbox"] = first
		}
		b, _ := json.Marshal(payload) // cannot fail: strings only
		changes = append(changes, change{id, legacyID(sourceID, payload, first), string(b)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, c := range changes {
		if _, err := conn.ExecContext(ctx, "UPDATE events SET source_id = ?, payload = ? WHERE id = ?", c.sourceID, c.payload, c.id); err != nil {
			return 0, fmt.Errorf("rewrite event %s to %s: %w", c.id, c.sourceID, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, err
	}
	committed = true
	return len(changes), nil
}

// errInbox wraps a failure to walk the inbox; serve exits so its supervisor
// restarts it.
type errInbox struct{ err error }

func (e errInbox) Error() string { return "inbox: " + e.err.Error() }

// openInbox returns the inbox at dirs (see inboxDirs), knowing every source
// id already recorded, after rewriting the ids recorded before #182 (adoptIDs;
// dbDir holds gw.db).
func openInbox(ctx context.Context, db *sql.DB, dbDir string, dirs []string, stderr io.Writer) (*inbox, error) {
	n, err := adoptIDs(ctx, db, dbDir, dirs[0])
	if err != nil {
		return nil, err
	}
	if n > 0 {
		fmt.Fprintf(stderr, "aits-gw: rewrote %d inbox.file source ids to inbox/name under %s; gw.db before that is %s\n",
			n, dirs[0], filepath.Join(dbDir, backupBeforeIDs))
	}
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
// seen, and returns how many it recorded.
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
		id := inboxID(dir, name)
		if in.seen[id] {
			return nil
		}
		skip := func(why string) error {
			in.seen[id] = true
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
		in.seen[id] = true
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
		SourceID: inboxID(dir, name),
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
