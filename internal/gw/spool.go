package gw

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agent-in-the-shell/aits/internal/store"
)

// pollEvery is how often serve reads the spool.
const pollEvery = 500 * time.Millisecond

// lockWait is how long serve keeps trying a serve lock it finds taken. A
// status probe takes the same lock for an instant (see serving), so a serve
// that starts during a probe must not read it as another serve (#178).
const lockWait = 2 * time.Second

// paths are the gateway's files under $AITS_HOME/gw (P7).
type paths struct {
	dir      string // $AITS_HOME/gw: gw.db and serve.lock
	spool    string // events put and not yet recorded
	rejected string // spool files serve could not read as an event
}

// resolve returns the gateway's directories, creating them 0700.
func resolve(environ []string) (paths, error) {
	var p paths
	var err error
	if p.dir, err = store.Dir(environ, "gw"); err != nil {
		return p, err
	}
	if p.spool, err = store.Dir(environ, filepath.Join("gw", "spool")); err != nil {
		return p, err
	}
	p.rejected, err = store.Dir(environ, filepath.Join("gw", "spool", "rejected"))
	return p, err
}

func (p paths) lock() string { return filepath.Join(p.dir, "serve.lock") }

// put writes e to the spool through a temporary file and a rename (P7), so
// serve sees the whole event or none of it.
func put(p paths, e *Event) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(b) > maxPayload {
		return errTooLarge
	}
	return store.WriteFile(filepath.Join(p.spool, e.ID+".json"), b)
}

var errTooLarge = fmt.Errorf("event is larger than %d bytes", maxPayload)

// spooled returns the event files in dir, oldest first. Temporary files start
// with "." and are skipped.
func spooled(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); e.Type().IsRegular() && !strings.HasPrefix(n, ".") && strings.HasSuffix(n, ".json") {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names, nil
}

// ingest records every spooled event and removes its file, and returns how
// many it recorded. A file that is not an event is moved to rejected and
// reported on stderr.
func ingest(ctx context.Context, db *sql.DB, p paths, stderr io.Writer) (int, error) {
	names, err := spooled(p.spool)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		path := filepath.Join(p.spool, name)
		f, _, err := store.OpenRegular(path, os.O_RDONLY, 0)
		if err != nil {
			return n, err
		}
		b, err := io.ReadAll(io.LimitReader(f, maxPayload+1))
		f.Close()
		if err != nil {
			return n, err
		}
		e, perr := parseEvent(b)
		if perr != nil {
			fmt.Fprintf(stderr, "aits-gw: rejected spool file %s: %v\n", name, perr)
			if err := store.WriteFile(filepath.Join(p.rejected, name), b); err != nil {
				return n, err
			}
		} else if err := record(ctx, db, e, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return n, err
		} else if _, err := observe(ctx, db, e, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return n, err
		} else {
			n++
		}
		if err := store.Remove(path); err != nil {
			return n, err
		}
	}
	return n, nil
}

// errServing means another serve holds the lock.
var errServing = errors.New("another aits-gw serve is running")

// serve holds the serve lock and ingests the spool, and the inbox dirs if
// any (see inboxDirs), every pollEvery until ctx ends; it returns how
// many events it recorded. The lock is a flock the kernel releases when serve
// exits, so a crash leaves nothing to repair (P10).
func serve(ctx context.Context, p paths, inboxDirs []string, routesPath string, t timers, stderr io.Writer) (int, error) {
	unlock, err := lock(ctx, p)
	if err != nil || unlock == nil {
		return 0, err
	}
	defer unlock()
	db, err := openDB(ctx, p.dir)
	if err != nil {
		return 0, stopped(ctx, err)
	}
	defer db.Close()
	var in *inbox
	if len(inboxDirs) > 0 {
		if in, err = openInbox(ctx, db, p.dir, inboxDirs, stderr); err != nil {
			return 0, stopped(ctx, err)
		}
	}
	var routes *routesFile
	if routesPath != "" {
		routes = &routesFile{path: routesPath}
	}
	total := 0
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		n, err := ingest(ctx, db, p, stderr)
		total += n
		if err != nil && ctx.Err() == nil {
			return total, err
		}
		if in != nil {
			n, err := in.scan(ctx, db, stderr, time.Now())
			total += n
			if err != nil && ctx.Err() == nil {
				return total, err
			}
		}
		if _, err := expireDecisions(ctx, db, time.Now()); err != nil && ctx.Err() == nil {
			return total, err
		}
		if err := timeTick(ctx, db, t, time.Now()); err != nil && ctx.Err() == nil {
			return total, err
		}
		if err := producerTick(ctx, db, p, time.Now()); err != nil && ctx.Err() == nil {
			return total, err
		}
		if routes != nil {
			routes.refresh(stderr)
			if routes.routes != nil {
				if _, err := recordRoutes(ctx, db, routes.routes, time.Now()); err != nil && ctx.Err() == nil {
					return total, err
				}
				if _, err := expireDeliveries(ctx, db, routes.routes, time.Now()); err != nil && ctx.Err() == nil {
					return total, err
				}
				if in != nil {
					if _, err := settleDeliveries(ctx, db, in.dirs, routes.routes.DoneDir, time.Now()); err != nil && ctx.Err() == nil {
						return total, err
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return total, nil
		case <-tick.C:
		}
	}
}

// lock takes the serve lock, trying again for lockWait while it is taken. It
// returns a nil unlock and no error if ctx ends first.
func lock(ctx context.Context, p paths) (func(), error) {
	deadline := time.Now().Add(lockWait)
	for {
		unlock, err := store.TryLock(p.lock(), true)
		if !errors.Is(err, store.ErrLocked) {
			return unlock, err
		}
		if time.Now().After(deadline) {
			return nil, errServing
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// stopped is err from a step that ctx ended, which is a stop, not a failure:
// SIGTERM may come while serve starts.
func stopped(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// serving reports whether a serve holds the lock now. It takes the lock for
// an instant to find out, which is why serve retries a taken lock (lock).
func serving(p paths) (bool, error) {
	unlock, err := store.TryLock(p.lock(), false)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case errors.Is(err, store.ErrLocked):
		return true, nil
	case err != nil:
		return false, err
	}
	unlock()
	return false, nil
}
