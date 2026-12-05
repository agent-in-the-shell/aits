package gw

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"time"
)

// pendingAge is how young an unrecorded file may be and still count as
// pending, not missed: the settle time plus a few polls.
const pendingAge = 10 * time.Second

// checkEntry is one name in a list of inbox check, with why it is there.
type checkEntry struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// checkResult is what inbox check prints (#169).
type checkResult struct {
	Status     string       `json:"status"`
	Files      int          `json:"files"`
	Events     int          `json:"events"`
	Matched    int          `json:"matched"`
	Pending    int          `json:"pending"`
	Skipped    int          `json:"skipped"`
	Missed     []string     `json:"missed"`
	Extra      []checkEntry `json:"extra"`
	Duplicates []checkEntry `json:"duplicates"`
}

// inboxFile is a file found under one of the inbox dirs.
type inboxFile struct{ dir, name, path string }

// check compares the files under dirs (see inboxDirs), walked as the adapter
// walks them, with the inbox.file events in the database, by source id
// (inboxID). An event recorded before #182 is read with the id serve would
// give it (legacyID); check never rewrites the database. It only reads dirs.
func check(ctx context.Context, environ []string, dirs []string, now time.Time) (checkResult, error) {
	r := checkResult{Status: "ok", Missed: []string{}, Extra: []checkEntry{}, Duplicates: []checkEntry{}}
	files := map[string][]inboxFile{}  // source id → files
	byName := map[string][]inboxFile{} // name → files, in any dir
	young := map[string]bool{}
	for _, dir := range dirs {
		if err := walkInbox(dir, func(path string, d fs.DirEntry) error {
			if uncopyable(d) != "" {
				r.Skipped++
				return nil
			}
			fi, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) { // moved while we looked
				return nil
			}
			if err != nil {
				return errInbox{err}
			}
			r.Files++
			f := inboxFile{dir, d.Name(), path}
			id := inboxID(dir, d.Name())
			files[id] = append(files[id], f)
			byName[f.name] = append(byName[f.name], f)
			young[id] = young[id] || now.Sub(fi.ModTime()) < pendingAge
			return nil
		}); err != nil {
			return r, err
		}
	}

	p, err := resolve(environ)
	if err != nil {
		return r, err
	}
	db, err := openDB(ctx, p.dir)
	if err != nil {
		return r, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT source_id, payload, seen FROM events WHERE kind = ?", inboxKind)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		var sourceID, raw string
		var seen int
		if err := rows.Scan(&sourceID, &raw, &seen); err != nil {
			return r, err
		}
		var recorded map[string]string
		if err := json.Unmarshal([]byte(raw), &recorded); err != nil {
			return r, err
		}
		id := legacyID(sourceID, recorded, dirs[0])
		r.Events++
		problems := len(r.Extra) + len(r.Duplicates)
		found := files[id]
		delete(files, id)
		if len(found) > 1 {
			r.Duplicates = append(r.Duplicates, checkEntry{id, "files"})
		}
		if seen > 1 {
			r.Duplicates = append(r.Duplicates, checkEntry{id, "seen"})
		}
		switch {
		case len(found) == 1:
			same, err := sameFile(found[0], recorded, now)
			if err != nil {
				return r, err
			}
			if !same {
				r.Extra = append(r.Extra, checkEntry{id, "changed"})
			}
		case len(found) == 0:
			// Gone from its inbox: matched if another inbox holds a file of
			// the same name and content, which a program moved there.
			moved := false
			for _, f := range byName[recorded["name"]] {
				if f.dir == recorded["inbox"] && recorded["inbox"] != "" {
					continue
				}
				if moved, err = sameFile(f, recorded, now); err != nil {
					return r, err
				}
				if moved {
					break
				}
			}
			if !moved {
				r.Extra = append(r.Extra, checkEntry{id, "no_file"})
			}
		}
		if len(r.Extra)+len(r.Duplicates) == problems {
			r.Matched++
		}
	}
	if err := rows.Err(); err != nil {
		return r, err
	}
	for id := range files { // files with no event
		if young[id] {
			r.Pending++
		} else {
			r.Missed = append(r.Missed, id)
		}
	}
	slices.Sort(r.Missed)
	byID := func(a, b checkEntry) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Reason, b.Reason)) }
	slices.SortFunc(r.Extra, byID)
	slices.SortFunc(r.Duplicates, byID)
	if len(r.Missed)+len(r.Extra)+len(r.Duplicates) > 0 {
		r.Status = "mismatch"
	}
	return r, nil
}

// sameFile reports whether f, copied again now, equals the copy recorded:
// size, and content or why it was omitted. Where it was seen (inbox, dir)
// is not compared, since a program may have moved it.
func sameFile(f inboxFile, recorded map[string]string, now time.Time) (bool, error) {
	e, err := inboxEvent(f.dir, f.path, f.name, now)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errInbox{err}
	}
	got, want := maps.Clone(e.Payload), maps.Clone(recorded)
	for _, k := range []string{"inbox", "dir"} {
		delete(got, k)
		delete(want, k)
	}
	return maps.Equal(got, want), nil
}
