package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// writeInbox writes files (path relative to dir → content) with an mtime
// old enough to have settled.
func writeInbox(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	old := time.Now().Add(-time.Minute)
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
}

// snapshot describes every entry under dir by its mode, mtime and bytes (or
// link target), so a test can assert serve changed nothing there.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		var body string
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			body, err = os.Readlink(path)
		case fi.Mode().IsRegular():
			var b []byte
			b, err = os.ReadFile(path)
			body = string(b)
		}
		snap[path] = fmt.Sprint(fi.Mode(), fi.ModTime().UnixNano(), body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// inboxEvents returns the recorded inbox.file events by source id.
func (h *home) inboxEvents() map[string]map[string]string {
	h.t.Helper()
	rows, err := h.db().Query("SELECT source_id, payload, seen FROM events WHERE kind = 'inbox.file'")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	events := map[string]map[string]string{}
	for rows.Next() {
		var id, payload string
		var seen int
		if err := rows.Scan(&id, &payload, &seen); err != nil {
			h.t.Fatal(err)
		}
		var p map[string]string
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			h.t.Fatal(err)
		}
		if seen != 1 {
			h.t.Errorf("inbox event %s seen %d times", id, seen)
		}
		events[id] = p
	}
	return events
}

// settled checks that every inbox event was copied at least 2s after its
// file's mtime (its put_at), so no file was read before it settled.
func (h *home) settled() {
	h.t.Helper()
	rows, err := h.db().Query("SELECT source_id, put_at, ingested_at FROM events WHERE kind = 'inbox.file'")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, put, ingested string
		if err := rows.Scan(&id, &put, &ingested); err != nil {
			h.t.Fatal(err)
		}
		p, err1 := time.Parse(time.RFC3339Nano, put)
		i, err2 := time.Parse(time.RFC3339Nano, ingested)
		if err1 != nil || err2 != nil {
			h.t.Fatalf("%s: put_at %q, ingested_at %q", id, put, ingested)
		}
		if i.Sub(p) < 2*time.Second {
			h.t.Errorf("%s was copied %v after its mtime, before it settled", id, i.Sub(p))
		}
	}
}

// TestInboxReadOnly checks the adapter of #167: settled files under the inbox
// and its subdirectories become one event each, with their content; temp
// files, hidden directories, symlinks and unsettled files are not copied; and
// nothing under the inbox changes.
func TestInboxReadOnly(t *testing.T) {
	h := newHome(t)
	dir := t.TempDir()
	big := strings.Repeat("x", 32*1024+1)
	writeInbox(t, dir, map[string]string{
		"a.json":          `{"kind":"job"}`,
		"done/b.json":     `{"kind":"done"}`,
		"big.json":        big,
		"bin.json":        "\xff\xfe",
		".tmp-1":          "half",
		".hidden/c.json":  "{}",
		"done/.tmp-2":     "half",
		"nested/x/d.json": "d",
	})
	if err := os.Symlink(filepath.Join(dir, "a.json"), filepath.Join(dir, "link.json")); err != nil {
		t.Fatal(err)
	}
	// Written now: copied only after it settles.
	if err := os.WriteFile(filepath.Join(dir, "fresh.json"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)

	s := h.serve("--inbox", dir)
	h.until("every file to be copied", func(st status) bool { return st.Events == 6 })
	out := s.stop(t)
	if out.code != 0 || !strings.Contains(out.stdout, `"ingested":6`) {
		t.Errorf("serve: code=%d stdout=%q stderr=%q", out.code, out.stdout, out.stderr)
	}
	if n := strings.Count(out.stderr, "inbox file link.json skipped: not a regular file"); n != 1 {
		t.Errorf("link.json reported %d times, want once: %q", n, out.stderr)
	}

	in := realDir(t, dir)
	want := map[string]map[string]string{
		"a.json":     {"name": "a.json", "inbox": in, "dir": ".", "size": "14", "content": `{"kind":"job"}`},
		"b.json":     {"name": "b.json", "inbox": in, "dir": "done", "size": "15", "content": `{"kind":"done"}`},
		"big.json":   {"name": "big.json", "inbox": in, "dir": ".", "size": "32769", "content_omitted": "too_large"},
		"bin.json":   {"name": "bin.json", "inbox": in, "dir": ".", "size": "2", "content_omitted": "not_utf8"},
		"d.json":     {"name": "d.json", "inbox": in, "dir": filepath.Join("nested", "x"), "size": "1", "content": "d"},
		"fresh.json": {"name": "fresh.json", "inbox": in, "dir": ".", "size": "3", "content": "new"},
	}
	byID := map[string]map[string]string{}
	for name, e := range want {
		byID[in+"/"+name] = e
	}
	if got := h.inboxEvents(); !reflect.DeepEqual(got, byID) {
		t.Errorf("inbox events:\n got  %v\n want %v", got, byID)
	}
	h.settled()
	if after := snapshot(t, dir); !maps.Equal(before, after) {
		t.Errorf("serve changed the inbox:\n before %v\n after  %v", before, after)
	}
}

// TestInboxMoved checks that a file the consumer moves into done/, before or
// after serve saw it, is one event, and that a restarted serve does not copy
// recorded names again.
func TestInboxMoved(t *testing.T) {
	h := newHome(t)
	dir := t.TempDir()
	writeInbox(t, dir, map[string]string{"a.json": "a", "done/early.json": "e"})
	s := h.serve("--inbox", dir)
	h.until("both files", func(st status) bool { return st.Events == 2 })
	if err := os.Rename(filepath.Join(dir, "a.json"), filepath.Join(dir, "done", "a.json")); err != nil {
		t.Fatal(err)
	}
	writeInbox(t, dir, map[string]string{"b.json": "b"})
	h.until("b.json", func(st status) bool { return st.Events == 3 })
	s.stop(t)

	s = h.serve("--inbox", dir)
	writeInbox(t, dir, map[string]string{"c.json": "c"})
	st := h.until("c.json after a restart", func(st status) bool { return st.Events == 4 })
	if st.Duplicates != 0 {
		t.Errorf("status = %+v, want no duplicates", st)
	}
	if out := s.stop(t); !strings.Contains(out.stdout, `"ingested":1`) {
		t.Errorf("restarted serve copied recorded files again: %q", out.stdout)
	}
	if got := h.inboxEvents()[id(t, dir, "a.json")]["dir"]; got != "." {
		t.Errorf("a.json dir = %q, want the directory it was first seen in", got)
	}
}

// realDir is dir as serve records it: absolute, without symlinks.
func realDir(t *testing.T, dir string) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// id is the source id serve gives the file named name in the inbox dir.
func id(t *testing.T, dir, name string) string { return realDir(t, dir) + "/" + name }

// TestInboxMany checks several --inbox dirs (#180, #182): each file is an
// event of its own inbox, so one name sent to two inboxes is two events and
// a file moved from one inbox into another is an event in each; check with
// both dirs matches them all, and with only the first reports the others
// extra.
func TestInboxMany(t *testing.T) {
	h := newHome(t)
	main, lead, other := t.TempDir(), t.TempDir(), t.TempDir()
	writeInbox(t, main, map[string]string{"a.json": "a"})
	writeInbox(t, lead, map[string]string{"done/l.json": "l", "done/b.json": "to lead"})
	writeInbox(t, other, map[string]string{"b.json": "to other"})
	s := h.serve("--inbox", main, "--inbox", lead, "--inbox", other)
	h.until("every inbox", func(st status) bool { return st.Events == 4 })
	writeInbox(t, main, map[string]string{"f.json": "f"})
	h.until("f.json", func(st status) bool { return st.Events == 5 })
	// Forwarded: moved from the main inbox into the lead's, same name.
	if err := os.Rename(filepath.Join(main, "f.json"), filepath.Join(lead, "f.json")); err != nil {
		t.Fatal(err)
	}
	st := h.until("f.json in the lead's inbox", func(st status) bool { return st.Events == 6 })
	s.stop(t)
	if st.Duplicates != 0 {
		t.Errorf("status = %+v, want no duplicates", st)
	}

	ev := h.inboxEvents()
	for _, want := range []struct{ dir, name, content string }{
		{main, "a.json", "a"}, {lead, "l.json", "l"}, {lead, "b.json", "to lead"},
		{other, "b.json", "to other"}, {main, "f.json", "f"}, {lead, "f.json", "f"},
	} {
		e, ok := ev[id(t, want.dir, want.name)]
		if !ok || e["inbox"] != realDir(t, want.dir) || e["content"] != want.content {
			t.Errorf("event %s = %v, want inbox %s and content %q", id(t, want.dir, want.name), e, realDir(t, want.dir), want.content)
		}
	}
	all := h.run("inbox", "check", "--inbox", main, "--inbox", lead, "--inbox", other, "--json")
	var r checkResult
	decode(t, all.stdout, &r)
	clean := checkResult{Status: "ok", Files: 5, Events: 6, Matched: 6, Missed: []string{}, Extra: []checkEntry{}, Duplicates: []checkEntry{}}
	if all.code != 0 || !reflect.DeepEqual(r, clean) {
		t.Errorf("check with every inbox: code=%d %+v, want %+v", all.code, r, clean)
	}
	r = h.check(main)
	if r.Status != "mismatch" || len(r.Extra) != 5 {
		t.Errorf("check with the main inbox only = %+v, want 5 extra: 4 elsewhere, f.json moved away", r)
	}
}

// TestInboxBareIDs checks the rewrite of source ids recorded before #182
// (the bare file name): check reads them as serve would rewrite them and
// changes nothing; serve rewrites them once, after a backup, to the inbox in
// their payload or else the first --inbox, records the files they hid, and a
// second serve changes nothing.
func TestInboxBareIDs(t *testing.T) {
	h := newHome(t)
	main, lead, other := t.TempDir(), t.TempDir(), t.TempDir()
	writeInbox(t, main, map[string]string{"a.json": "a"})
	writeInbox(t, lead, map[string]string{"done/x.json": "x to lead"})
	s := h.serve("--inbox", main, "--inbox", lead)
	h.until("both files", func(st status) bool { return st.Events == 2 })
	s.stop(t)
	// As recorded before #182: bare names; a.json from before several
	// --inbox, without an inbox in its payload.
	db := h.db()
	for _, q := range []string{
		"UPDATE events SET source_id = json_extract(payload, '$.name') WHERE kind = 'inbox.file'",
		"UPDATE events SET payload = json_remove(payload, '$.inbox') WHERE source_id = 'a.json'",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// The same name sent to another inbox, hidden by the bare id.
	writeInbox(t, other, map[string]string{"x.json": "x to other"})
	time.Sleep(2100 * time.Millisecond) // settled, so not pending

	dirs := []string{"--inbox", main, "--inbox", lead, "--inbox", other}
	before := h.inboxEvents()
	out := h.run(append([]string{"inbox", "check", "--json"}, dirs...)...)
	var r checkResult
	decode(t, out.stdout, &r)
	want := checkResult{Status: "mismatch", Files: 3, Events: 2, Matched: 2, Missed: []string{id(t, other, "x.json")}, Extra: []checkEntry{}, Duplicates: []checkEntry{}}
	if !reflect.DeepEqual(r, want) {
		t.Errorf("check before the rewrite = %+v\nwant %+v", r, want)
	}
	if after := h.inboxEvents(); !reflect.DeepEqual(before, after) {
		t.Errorf("check rewrote events:\n before %v\n after  %v", before, after)
	}
	backup := filepath.Join(h.aits, "gw", "gw.db.before-inbox-ids")
	if _, err := os.Lstat(backup); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("check made a backup: %v", err)
	}

	s = h.serve(dirs...)
	h.until("the hidden x.json", func(st status) bool { return st.Events == 3 })
	out = s.stop(t)
	if !strings.Contains(out.stderr, "rewrote 2 inbox.file source ids") {
		t.Errorf("serve stderr = %q, want the rewrite reported", out.stderr)
	}
	ev := h.inboxEvents()
	for _, want := range []struct{ dir, name string }{{main, "a.json"}, {lead, "x.json"}, {other, "x.json"}} {
		if e, ok := ev[id(t, want.dir, want.name)]; !ok || e["inbox"] != realDir(t, want.dir) {
			t.Errorf("event %s = %v, want inbox %s", id(t, want.dir, want.name), e, realDir(t, want.dir))
		}
	}
	info, err := os.Stat(backup)
	if err != nil {
		t.Fatalf("no backup before the rewrite: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %v, want 0600", info.Mode().Perm())
	}
	bdb, err := sql.Open("sqlite", "file:"+backup+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var bare int
	if err := bdb.QueryRow("SELECT COUNT(*) FROM events WHERE source_id IN ('a.json', 'x.json')").Scan(&bare); err != nil || bare != 2 {
		t.Errorf("backup holds %d bare ids (%v), want 2", bare, err)
	}
	bdb.Close()

	// Again: nothing to rewrite, the backup is kept as it was.
	out = h.serve(dirs...).stop(t)
	if strings.Contains(out.stderr, "rewrote") {
		t.Errorf("second serve rewrote again: %q", out.stderr)
	}
	if again := h.inboxEvents(); !reflect.DeepEqual(again, ev) {
		t.Errorf("second serve changed events:\n %v\n %v", ev, again)
	}
	if info2, err := os.Stat(backup); err != nil || !info2.ModTime().Equal(info.ModTime()) {
		t.Errorf("second serve touched the backup: %v", err)
	}
	out = h.run(append([]string{"inbox", "check", "--json"}, dirs...)...)
	decode(t, out.stdout, &r)
	clean := checkResult{Status: "ok", Files: 3, Events: 3, Matched: 3, Missed: []string{}, Extra: []checkEntry{}, Duplicates: []checkEntry{}}
	if !reflect.DeepEqual(r, clean) {
		t.Errorf("check after the rewrite = %+v, want %+v", r, clean)
	}
}

// TestInboxInvalid checks the --inbox failure cases of #167.
func TestInboxInvalid(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"missing":   {"--inbox=" + filepath.Join(dir, "nope")},
		"not a dir": {"--inbox=" + file},
		"empty":     {"--inbox="},
		"twice":     {"--inbox", dir, "--inbox", dir + "/."},
		"nested":    {"--inbox", sub, "--inbox", dir},
	} {
		h := newHome(t)
		wantError(t, name, h.run(append([]string{"serve", "--json"}, args...)...), 2, "invalid_input")
		if h.status().Serving {
			t.Errorf("%s: serve still running", name)
		}
	}
}

// TestInboxRemoved checks that serve exits 1 with inbox, for its supervisor
// to restart it, when the inbox cannot be walked any more.
func TestInboxRemoved(t *testing.T) {
	h := newHome(t)
	dir := filepath.Join(t.TempDir(), "inbox")
	writeInbox(t, dir, map[string]string{"a.json": "a"})
	s := h.serve("--inbox", dir)
	h.until("a.json", func(st status) bool { return st.Events == 1 })
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-s.done:
		wantError(t, "serve", finish(t, err, s.stdout, s.stderr), 1, "inbox")
	case <-time.After(10 * time.Second):
		t.Fatal("serve kept running after its inbox was removed")
	}
}
