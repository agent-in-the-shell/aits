package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-in-the-shell/aits/internal/shell"
	"github.com/agent-in-the-shell/aits/internal/task"
)

func taskGroup() *Command {
	return &Command{
		Name:     "task",
		Summary:  "Queue agent runs, work them one at a time, and read their results.",
		Details:  taskSchedule,
		Children: []*Command{taskCreate(), taskList(), taskShow(), taskWait(), taskWork(), taskCancel()},
	}
}

// taskSchedule says how to run the queue from the OS scheduler, or from job
// sched under it (P10, #109, #143).
const taskSchedule = `Running on a schedule: let the OS scheduler start aits, or declare the
commands as jobs and run them from aits job sched (see "aits job --help").
A crontab that queues a review each weekday at 09:00 and works the queue
every 5 minutes:

  0 9 * * 1-5  aits task create --agent claude --cwd ~/src/proj "Review the commits since yesterday for bugs"
  */5 * * * *  aits task work --json >> ~/aits-work.log

work exits 0 with {"status":"empty"} when nothing is claimable, so a run
with nothing to do is harmless. Runs that overlap claim different tasks,
never the same one, so a slow task can leave several workers running at
once; cap them with work --max-running N, which counts running tasks
across every worker, or start work from a scheduler that does not overlap
a job (launchd does not).

On macOS use a launchd agent in ~/Library/LaunchAgents: ProgramArguments
for the command, StartInterval 300 for work or StartCalendarInterval for
create, and EnvironmentVariables for what the job needs.

A scheduled job does not get your shell's environment:
  PATH   must reach aits and the agent CLI (claude, codex, agy): cron's default
         PATH has neither if they live in ~/.local/bin or Homebrew. Without
         the agent, the task fails with run status not_started.
  HOME   must be yours: the agent's login lives there, and the queue too
         unless AITS_HOME is set; create and work must use the same queue.
  --env  names variables that work passes to the agent from the worker's
         own environment, so set them in the work job, not the create job.

Claude on macOS keeps its login in the login keychain, which a job started
by cron, launchd or SSH cannot read: claude fails with "Not logged in" there
even though it works in a terminal. Create a token once with
"claude setup-token" (valid a year), keep it in a mode-600 file, and have
the work job's script export it before aits task work:

  export CLAUDE_CODE_OAUTH_TOKEN="$(cat ~/.config/claude-token)"

aits passes CLAUDE_CODE_OAUTH_TOKEN, like ANTHROPIC_API_KEY, to claude when
it is set; never put the token itself in a crontab line or an argument. Do
not rely on ~/.claude/.credentials.json, which Claude Code writes when the
keychain refuses a write: two copies of one login can sign each other out.
A token run has no claude.ai connectors. To keep the keychain login and its
connectors, run the jobs from a LaunchAgent instead: declare them in a file
and install it with "aits job apply FILE --sched".

agy keeps its Google login in the same keychain on macOS, and fails with
"authentication required" from cron or SSH. Run its jobs from a
LaunchAgent ("aits job apply FILE --sched"), or use a Gemini API key: set
"modelProvider": "gemini" in ~/.gemini/antigravity-cli/settings.json and
have the work job's script export GEMINI_API_KEY from a mode-600 file, as
above. aits passes GEMINI_API_KEY and AGY_ADC_AUTH (Application Default
Credentials) to agy when they are set. An API key run bills the key, not
your Antigravity plan's quota.

A long unattended task may start background agents or workflows (claude):
it waits for them until its --timeout, and ends incomplete, not done, if
one was stopped before it reported back (see "shell submit --help").
`

// taskQueue says where the queue lives, for every task command (P5, #98).
const taskQueue = `The queue is $AITS_HOME/task (default ~/.local/share/aits/task). With
neither AITS_HOME nor HOME set, every task command fails (invalid_input).

`

// taskFields documents the task record printed by show and work (P5).
const taskFields = `Task fields (--json):
  id           Created by "task create".
  status       queued, running, done or failed.
  agent, cwd, prompt, timeout_ms, created_at
  env          Variable names passed from the worker's environment.
  after        For a follow-up: the task whose session it continues.
  session      Set by create --session: the session it continues.
  model        Set by create --model, or taken from the parent of a
               follow-up: the model the agent runs with.
  label        Set by create --label, or taken from the parent of a
               follow-up: groups tasks for list --label and work --label.
  write        Set by create --write: the agent runs in its vendor's
               sandbox and may write without asking.
  run_dir, worktree
               Set by create --run-dir and --worktree: each run works in
               a directory of its own, run.dir. A follow-up runs in its
               parent's run.dir and takes neither.
  report       Set by create --report, or taken from the parent of a
               follow-up: the run asks the agent for an AITS-REPORT line
               (run.report, run.report_error; see shell submit --help).
  allow_tools  Set by create --allow-tool: the tools the agent runs
               without asking.
  lease        While running: token, pgid and, once the agent has started,
               started_at and active_at: when the agent last printed
               output (a stream event), marked at most every 5s. A time
               that stops moving while the task runs is a stuck agent:
               aits judges nothing, see task cancel.
  run          Once worked: the result fields of "shell submit --help"
               plus started_at and finished_at. run.status is a shell
               status, not_started (the agent was never started: it could
               not be started after the claim, or the task is a follow-up
               whose parent does not exist, failed or has no session when
               done), worker_died (its worker exited first; set by the
               next work or list), or cancelled (set only by task cancel,
               on a task no worker had claimed). A not_started,
               worker_died or cancelled run has no exit_code and no
               duration_ms, which are unknown; only a worker_died run
               whose agent started has started_at.

Text output: "ID  STATUS  AGENT  CWD" and, for a done task, the answer on
stdout; the session id, the denied calls and why a task failed on stderr,
with control characters shown as Go escapes (\x1b, \r).
`

func taskCreate() *Command {
	return &Command{
		Name:    "create",
		Args:    "(PROMPT | -)",
		Summary: "Queue a prompt for an agent; prints the task id.",
		Details: taskQueue + promptDetails + `The prompt, --cwd, --model, --allow-tool and --env names must be valid
UTF-8: a task is stored as JSON text.

Output: the task id; with --json {"id":"…","status":"queued"}.

Follow-ups (--after ID): --agent and --cwd, if given, must be ID's (--cwd is
made absolute, symlinks not resolved). ID must not have failed or ended
without a session, and may have only one follow-up that has not failed (one
whose worker died counts until its agent is stopped; try again then). A
queued follow-up whose parent does not exist, failed or has no session when
done is failed by the next list or work (run status not_started); until then
show reports it queued. An unreadable task file fails create (internal).

A follow-up runs with its parent's model unless it gives --model, which
applies to the follow-up only. It also takes its parent's --label unless it
gives its own.

Labels (--label LABEL): letters, digits, '.', '_' and '-', starting with a
letter or digit, at most 100 bytes. A label groups tasks, such as the runs
of one scheduled runbook: list --label shows only them, and work --label
claims only them.

Continuing a session (--session ID): work runs the task as shell submit
--session ID does, in the same conversation, so a failed round or a session
found with session search can be continued through the queue. --agent is
required; --cwd defaults to the current directory, and should be the
session's (the vendor reports a session it cannot find). It has no parent:
it is claimable at once, and takes no --model, --write or --allow-tool from
anything. --after cannot be combined with it. While another task that is
queued or running continues ID (by --session, or as a follow-up of a task
done in ID), or one that failed is still having its agent stopped, create
refuses it: two agents continuing one conversation at once leave it
undefined. aits cannot see an agent it did not start: continue a
worker_died round only once no agent of it runs, since its agent may still
be running while its worker is gone.

With --write, work runs the task as shell submit --write does, without the
warning. A follow-up takes its own --write, never its parent's: without it,
the agent resumes without write access. --allow-tool is the same: work
grants the tools without warning again, and a follow-up only its own.
` + modelDetails + writeDetails + allowToolDetails + `
Exit codes:
  0  Queued.
  1  The queue could not be read or written.
  2  Usage error or invalid input; nothing was written.

Errors: unknown_flag, invalid_input (exit 2); stdin_failed, stopped, internal (exit 1).
`,
		Setup: func(fs *flag.FlagSet) Runner {
			agent := fs.String("agent", "", "`AGENT` CLI to run (required unless --after). One of: "+strings.Join(shell.Agents(), ", ")+".")
			cwd := NonEmpty(fs, "cwd", "Run the agent in `DIR` (default: the current directory, or with --after the parent's).", "a directory")
			after := NonEmpty(fs, "after", "Continue the conversation of task `ID` once it is done, with its agent and cwd.", "a task id")
			session := NonEmpty(fs, "session", "Continue the conversation `ID`: a session_id of an earlier result or of session search.", "a session id")
			timeout := fs.Duration("timeout", shell.DefaultTimeout, "Stop the agent after `DURATION`, e.g. 90s or 30m, in whole milliseconds.")
			model := NonEmpty(fs, "model", modelUsage, "a model name")
			pass := repeated(fs, "env", "Pass the variable `NAME` from the worker's environment to the agent.")
			write := fs.Bool("write", false, writeUsage)
			allow := repeated(fs, "allow-tool", allowToolUsage)
			label := NonEmpty(fs, "label", "Label the task `LABEL`, e.g. the runbook it runs, for list --label and work --label.", "a label")
			report := fs.Bool("report", false, reportUsage+" A follow-up has it when its parent has.")
			runDir := NonEmpty(fs, "run-dir", runDirUsage, "a directory")
			worktree := fs.Bool("worktree", false, worktreeUsage)
			return func(ctx context.Context, env *Env, args []string) (int, error) {
				prompt, dir, err := promptArgs(ctx, env, args, *cwd)
				if err != nil {
					return 0, err
				}
				if *after != "" && *cwd == "" {
					dir = "" // the parent's
				}
				base := ""
				if *after != "" && *runDir != "" {
					return 0, UsageError("invalid_input", "a follow-up runs in its parent's directory: it takes no --run-dir or --worktree")
				}
				if *after == "" {
					if dir, base, err = workspaceArgs(env, *cwd, dir, *runDir, *worktree); err != nil {
						return 0, err
					}
				}
				t, err := task.Create(env.Environ, task.Spec{Agent: *agent, Cwd: dir, Prompt: prompt, After: *after, Session: *session, Model: *model, Label: *label, Timeout: *timeout, Env: *pass, Write: *write, Report: *report, RunDir: base, Worktree: *worktree, AllowTools: *allow})
				if err != nil {
					return 0, taskError(err)
				}
				warnGrants(env, t.Write, t.AllowTools)
				if env.JSON {
					WriteJSON(env.Stdout, map[string]string{"id": t.ID, "status": string(t.Status)})
				} else {
					fmt.Fprintln(env.Stdout, t.ID)
				}
				return exitOK, nil
			}
		},
	}
}

func taskList() *Command {
	return &Command{
		Name:    "list",
		Summary: "List tasks, oldest first.",
		Details: taskQueue + `Output: one line per task, "ID  STATUS  RUN_STATUS  AGENT  CREATED_AT"
(RUN_STATUS empty for a task with no run); with --json
{"tasks":[{"id","status","agent","cwd","created_at","after","session","label","active_at","run"}],"skipped":["ID"]},
with after only for a follow-up, session only for a --session task, label
only for a labelled task, active_at only for a running task whose agent has
printed output (lease.active_at in show), and run
only once a task has one: its status, session_id, started_at, finished_at
and message as in show, without the answer (read it with show).

--status STATUS keeps only the tasks with that status (queued, running,
done or failed), and --label LABEL only those labelled LABEL; given both, a
task must match both. skipped is not filtered. A morning check of a scheduled
queue:

  aits task list --status failed --json |
    jq -r '.tasks[] | "\(.id) \(.run.status) \(.run.finished_at)"'
 Tasks of dead workers are reclaimed first,
and queued follow-ups whose parent does not exist, failed or has no session
when done are failed (run status not_started). A running task whose lock
file is missing cannot be judged: it stays running, with
"aits: cannot tell whether the worker of task ID is alive: its lock file is missing"
on stderr.

A task file that cannot be read (not a regular file named by a task id, not
JSON, not the record of that id, an unknown status, or running without a
lease) is skipped and left as it is: its id is in "skipped" (always present,
sorted) or, without --json, on stderr as
"aits: skipped task ID that could not be read". A running task whose file
cannot be read is not reclaimed, and its agent is not stopped; a follow-up
of a task whose file cannot be read stays queued.

Exit codes:
  0  Listed.
  1  The queue could not be read or updated.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); internal (exit 1).
`,
		Setup: func(fs *flag.FlagSet) Runner {
			var status task.Status
			fs.Func("status", "Show only tasks whose status is `STATUS`: queued, running, done or failed.", func(s string) error {
				status = task.Status(s)
				if !slices.Contains(task.Statuses(), status) {
					return fmt.Errorf("needs one of: %s", strings.Join(statusNames(), ", "))
				}
				return nil
			})
			label := labelFlag(fs, "Show only tasks labelled `LABEL` (create --label).")
			return func(_ context.Context, env *Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, UsageError("invalid_input", "list takes no arguments")
				}
				tasks, notes, err := task.List(env.Environ)
				if err != nil {
					return 0, taskError(err)
				}
				// The run as list shows it: show's fields without the answer
				// and the agent's output, so the list stays small (#125).
				type run struct {
					Status     shell.Status `json:"status"`
					SessionID  string       `json:"session_id,omitempty"`
					StartedAt  time.Time    `json:"started_at,omitzero"`
					FinishedAt time.Time    `json:"finished_at"`
					Message    string       `json:"message,omitempty"`
				}
				type item struct {
					ID        string      `json:"id"`
					Status    task.Status `json:"status"`
					Agent     string      `json:"agent"`
					Cwd       string      `json:"cwd"`
					CreatedAt time.Time   `json:"created_at"`
					After     string      `json:"after,omitempty"`
					Session   string      `json:"session,omitempty"`
					Label     string      `json:"label,omitempty"`
					ActiveAt  time.Time   `json:"active_at,omitzero"`
					Run       *run        `json:"run,omitempty"`
				}
				items := []item{}
				for _, t := range tasks {
					if status != "" && t.Status != status || *label != "" && t.Label != *label {
						continue
					}
					i := item{t.ID, t.Status, t.Agent, t.Cwd, t.CreatedAt, t.After, t.Session, t.Label, time.Time{}, nil}
					if t.Lease != nil {
						i.ActiveAt = t.Lease.ActiveAt
					}
					if r := t.Run; r != nil {
						i.Run = &run{r.Status, r.SessionID, r.StartedAt, r.FinishedAt, r.Message}
					}
					items = append(items, i)
				}
				if env.JSON {
					reportNotes(env, task.Notes{Unknown: notes.Unknown}) // skipped ids are in the JSON
					WriteJSON(env.Stdout, struct {
						Tasks   []item   `json:"tasks"`
						Skipped []string `json:"skipped"`
					}{items, append([]string{}, notes.Skipped...)})
					return exitOK, nil
				}
				reportNotes(env, notes)
				for _, i := range items {
					var rs shell.Status
					if i.Run != nil {
						rs = i.Run.Status
					}
					fmt.Fprintf(env.Stdout, "%s  %s  %s  %s  %s\n", i.ID, i.Status, printable(string(rs)), i.Agent, i.CreatedAt.Format(time.RFC3339))
				}
				return exitOK, nil
			}
		},
	}
}

func taskShow() *Command {
	return &Command{
		Name:    "show",
		Args:    "ID",
		Summary: "Show one task and its run.",
		Details: taskQueue + taskFields + `
Exit codes:
  0  The task exists, whatever its status.
  1  It could not be read.
  2  Unknown id, usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); internal (exit 1).
`,
		Setup: func(*flag.FlagSet) Runner {
			return func(_ context.Context, env *Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, UsageError("invalid_input", "expected one task id; got %d", len(args))
				}
				t, err := task.Show(env.Environ, args[0])
				if err != nil {
					return 0, taskError(err)
				}
				if err := writeTask(env, t); err != nil {
					return 0, err
				}
				return exitOK, nil
			}
		},
	}
}

func taskWait() *Command {
	return &Command{
		Name:    "wait",
		Args:    "ID [ID...]",
		Summary: "Wait until a task, or all or any of several, is done or failed.",
		Details: taskQueue + taskFields + `
wait looks at the queue every 250ms and reclaims as list does, so a task
whose worker died ends failed (worker_died), and a follow-up whose parent
does not exist, failed or has no session when done ends failed
(not_started), instead of being waited for. It starts no worker: a task
nobody works is waited for until --timeout. It never takes or creates a
task's lock file. A running task whose lock file is missing is reported once,
as list reports it, and waited for.

Pass a --timeout below the limit of whatever runs wait, such as an agent's
shell tool, and call wait again while the task is still running.

Several tasks (up to 256 ids, each once): wait returns once all of them are
done or failed, or with --any once one is, so a caller running several
workers reacts to the first that ends without polling. With --json it
prints {"ended":[TASK...], "pending":[ID...]}: ended holds every task that
had ended by then, in the order they ended, pending the ids still queued or
running. Without --json, each ended task as wait shows one, then
"ID  STATUS" for each pending task. On a timeout or a stop it prints the
same, with "error":{code, message} added, and exits 1. Wait on the pending
ids again for the rest. One id prints the task alone, as before, with or
without --any.

Event log: to follow the queue rather than wait on ids, read
$AITS_HOME/task/events.jsonl (tail -F). Each transition appends one line,
{at, id, event, status, run_status, label}, where event is created,
claimed, started (the agent began), ended (done or failed, including a
worker_died or not_started reclaim) or cancelled; run_status and label are
there when the task has them. create rotates it at 4 MiB, keeping
events.jsonl.1 to .3. It is a hint: the task files stay the record, a line
that could not be written is dropped without failing the command, and
removing the log breaks nothing.

Exit codes:
  0  The task, or all or any of the tasks, is done or failed: read each
     status.
  1  The timeout elapsed, wait was stopped, or the queue could not be read.
  2  Unknown or repeated id, usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); timeout, stopped, internal (exit 1).
`,
		Setup: func(fs *flag.FlagSet) Runner {
			timeout := fs.Duration("timeout", 0, "Give up after `DURATION`, e.g. 90s or 9m, leaving the task as it is (default: wait until it ends).")
			anyOne := fs.Bool("any", false, "With several ids, return once any of them is done or failed, not all.")
			return func(ctx context.Context, env *Env, args []string) (int, error) {
				if len(args) == 0 {
					return 0, UsageError("invalid_input", "expected one or more task ids")
				}
				if len(args) > 1 {
					return waitMany(ctx, env, args, *anyOne, *timeout)
				}
				id := args[0]
				t, err := task.Wait(ctx, env.Environ, id, *timeout, func() { reportNotes(env, task.Notes{Unknown: []string{id}}) })
				var late *task.TimeoutError
				switch {
				case errors.As(err, &late):
					return 0, Failure("timeout", "%v", late)
				case errors.Is(err, context.Canceled):
					return 0, Failure("stopped", "stopped while waiting for task %s", printable(id))
				case err != nil:
					return 0, taskError(err)
				}
				if err := writeTask(env, t); err != nil {
					return 0, err
				}
				return exitOK, nil
			}
		},
	}
}

// waitMany is task wait with several ids (#147).
func waitMany(ctx context.Context, env *Env, ids []string, anyOne bool, timeout time.Duration) (int, error) {
	w, err := task.WaitMany(ctx, env.Environ, ids, anyOne, timeout, func(id string) { reportNotes(env, task.Notes{Unknown: []string{id}}) })
	var e *Error
	switch {
	case errors.Is(err, task.ErrWaitTimeout):
		e = Failure("timeout", "%d of %d tasks still queued or running after %s", len(w.Pending), len(ids), timeout)
	case errors.Is(err, context.Canceled):
		e = Failure("stopped", "stopped while waiting for %d tasks", len(w.Pending))
	case err != nil:
		return 0, taskError(err)
	}
	for _, t := range w.Ended {
		if t.Run == nil || t.Run.Status == "" {
			return 0, Failure("internal", "task %s has a run without a status", t.ID)
		}
	}
	if env.JSON {
		out := struct {
			Ended   []task.Task       `json:"ended"`
			Pending []string          `json:"pending"`
			Error   map[string]string `json:"error,omitempty"`
		}{Ended: append([]task.Task{}, w.Ended...), Pending: []string{}}
		for _, t := range w.Pending {
			out.Pending = append(out.Pending, t.ID)
		}
		if e != nil {
			out.Error = map[string]string{"code": e.Code, "message": e.Message} // as report writes an error
		}
		WriteJSON(env.Stdout, out)
	} else {
		for _, t := range w.Ended {
			if err := writeTask(env, t); err != nil {
				return 0, err
			}
		}
		for _, t := range w.Pending {
			fmt.Fprintf(env.Stdout, "%s  %s\n", t.ID, t.Status)
		}
		if e != nil {
			fmt.Fprintf(env.Stderr, "aits: %s\n", e.Message)
		}
	}
	if e != nil {
		return exitFailure, nil
	}
	return exitOK, nil
}

func taskWork() *Command {
	return &Command{
		Name:    "work",
		Summary: "Claim the oldest claimable task, run it, record the result, exit.",
		Details: taskQueue + taskFields + `
With nothing claimable (no task queued, none for AGENT with --agent or
labelled LABEL with --label, or only
follow-ups whose parent is not done or cannot be read), work exits 0,
printing {"status":"empty"} with --json and nothing otherwise. A worker whose
task was reclaimed records nothing and fails with
"task ID was reclaimed before its run was recorded". A task file that cannot
be read is skipped and left as it is, with
"aits: skipped task ID that could not be read" on stderr. Running tasks whose lock file is missing are reported as list does.
The agent is stopped as shell submit stops it. If its process group cannot
be recorded in the task, the agent is killed at once, so that it never runs
unrecorded: the run is stopped, with the reason as its message, or work
fails (internal) if the run cannot be recorded either; the next list or work
then reclaims the task.

Parallel work (--jobs N): up to N tasks run at once in this process, each
claimed, run and recorded as above; as one ends the next is claimed, until
nothing is claimable, and work exits once its runs have ended. With --json
it prints one task per line as each ends ({"status":"empty"} if it claimed
none). A signal stops every running agent (status stopped) and claims
nothing more. Without --jobs, work runs one task and exits.

--max-running N caps agents across every worker of the queue: a claim is
made only while fewer than N tasks are running (of --label, if given),
counted under the queue's lock; at the cap, work claims nothing, as if the
queue were empty. Use it when overlapping cron runs start work:

  */5 * * * *  aits task work --jobs 2 --max-running 4 --json >> ~/aits-work.log

Exit codes:
  0  The task, or with --jobs every task, is done, or nothing was claimable.
  1  A task failed, or work could not finish.
  2  Usage error or invalid input.

Errors: unknown_flag, invalid_input (exit 2); stopped, internal (exit 1).
`,
		Setup: func(fs *flag.FlagSet) Runner {
			agent := NonEmpty(fs, "agent", "Only claim tasks for `AGENT`.", "an agent (one of: "+strings.Join(shell.Agents(), ", ")+")")
			label := labelFlag(fs, "Only claim tasks labelled `LABEL` (create --label).")
			jobs := fs.Int("jobs", 0, "Run up to `N` tasks at once, claiming more as they end, until nothing is claimable.")
			maxRunning := fs.Int("max-running", 0, "Claim only while fewer than `N` tasks (of --label, if given) are running in the queue.")
			return func(ctx context.Context, env *Env, args []string) (int, error) {
				if len(args) != 0 {
					return 0, UsageError("invalid_input", "work takes no arguments")
				}
				if *jobs < 0 || *maxRunning < 0 {
					return 0, UsageError("invalid_input", "--jobs and --max-running must not be negative")
				}
				if *jobs > 0 {
					return workJobs(ctx, env, *agent, *label, *jobs, *maxRunning)
				}
				t, notes, err := task.Work(ctx, env.Kill, env.Environ, *agent, *label, *maxRunning)
				reportNotes(env, notes)
				if err != nil {
					return 0, taskError(err)
				}
				if t == nil {
					if env.JSON {
						WriteJSON(env.Stdout, map[string]string{"status": "empty"})
					}
					return exitOK, nil
				}
				if err := writeTask(env, *t); err != nil {
					return 0, err
				}
				if t.Status != task.Done {
					return exitFailure, nil
				}
				return exitOK, nil
			}
		},
	}
}

// workJobs is work --jobs N (#155): N workers in one process, each claiming
// and running tasks one at a time until nothing is claimable. Each task is
// printed as it ends; the exit code is 1 if any did not end done.
func workJobs(ctx context.Context, env *Env, agent, label string, jobs, maxRunning int) (int, error) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	worked, failed := 0, false
	var firstErr error
	noted := map[string]bool{}
	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				t, notes, err := task.Work(ctx, env.Kill, env.Environ, agent, label, maxRunning)
				mu.Lock()
				var fresh task.Notes
				for _, id := range notes.Skipped {
					if !noted["s"+id] {
						noted["s"+id], fresh.Skipped = true, append(fresh.Skipped, id)
					}
				}
				for _, id := range notes.Unknown {
					if !noted["u"+id] {
						noted["u"+id], fresh.Unknown = true, append(fresh.Unknown, id)
					}
				}
				reportNotes(env, fresh)
				stop := t == nil || err != nil
				if err != nil {
					failed = true
					if firstErr == nil && !errors.Is(err, shell.ErrStopped) {
						firstErr = err
					}
				}
				if t != nil {
					worked++
					if werr := writeTask(env, *t); werr != nil && firstErr == nil {
						firstErr = werr
					}
					if t.Status != task.Done {
						failed = true
					}
				}
				mu.Unlock()
				if stop {
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return 0, taskError(firstErr)
	}
	if worked == 0 && !failed {
		if env.JSON {
			WriteJSON(env.Stdout, map[string]string{"status": "empty"})
		}
		return exitOK, nil
	}
	if failed {
		return exitFailure, nil
	}
	return exitOK, nil
}

// writeTask prints a task: the record with --json; otherwise a summary line,
// the session and the answer of a done run, or why it failed. A run without a
// status is refused (P6).
func writeTask(env *Env, t task.Task) error {
	if t.Run != nil && t.Run.Status == "" {
		return Failure("internal", "task %s has a run without a status", t.ID)
	}
	if env.JSON {
		WriteJSON(env.Stdout, t)
		return nil
	}
	fmt.Fprintf(env.Stdout, "%s  %s  %s  %s\n", t.ID, t.Status, t.Agent, t.Cwd)
	if t.Run == nil {
		return nil
	}
	writeRunNotes(env, t.Run.Result)
	if t.Status == task.Done {
		fmt.Fprintln(env.Stdout, t.Run.Answer)
	} else {
		fmt.Fprintf(env.Stderr, "aits: task %s failed: %s: %s\n", t.ID, t.Run.Status, printable(t.Run.Message))
	}
	return nil
}

// reportNotes names, on stderr, each task file that could not be read and
// each running task whose lock file is missing, so that whether its worker is
// alive cannot be told.
func reportNotes(env *Env, n task.Notes) {
	for _, id := range n.Skipped {
		fmt.Fprintf(env.Stderr, "aits: skipped task %s that could not be read\n", printable(id))
	}
	for _, id := range n.Unknown {
		fmt.Fprintf(env.Stderr, "aits: cannot tell whether the worker of task %s is alive: its lock file is missing\n", printable(id))
	}
}

func taskError(err error) error {
	var invalid *shell.InvalidRequestError
	switch {
	case errors.As(err, &invalid):
		return UsageError("invalid_input", "%s", invalid.Reason)
	case errors.Is(err, shell.ErrStopped):
		return Failure("stopped", "%v", err)
	}
	return Failure("internal", "%v", err)
}

// labelFlag declares --label for list and work: a label as create takes it.
func labelFlag(fs *flag.FlagSet, usage string) *string {
	v := new(string)
	fs.Func("label", usage, func(s string) error {
		if !task.ValidLabel(s) {
			return errors.New("needs a label: letters, digits, '.', '_' or '-', starting with a letter or digit")
		}
		*v = s
		return nil
	})
	return v
}

// statusNames is task.Statuses as strings, for messages.
func statusNames() []string {
	var names []string
	for _, s := range task.Statuses() {
		names = append(names, string(s))
	}
	return names
}

func taskCancel() *Command {
	return &Command{
		Name:    "cancel",
		Args:    "ID",
		Summary: "Withdraw a queued task, or stop a running one through its worker.",
		Details: taskQueue + `A queued task becomes failed with run status cancelled and finished_at,
under the lock a worker's claim takes, so a cancel and a claim never both
succeed. Its file is kept, as for any failed task. A queued follow-up of it
is failed at once (run status not_started), and the session it would have
continued is free for a new task. Tasks of dead workers are reclaimed
first, as list does.

A running task is stopped by its own worker, which started its agent:
cancel leaves a stop request (ID.stop in the queue), the worker notices it
within 250ms and stops the agent as a signal stops it (TERM to its group,
KILL 5s later), and records the task failed with run status stopped and
the message "stopped by task cancel"; run.session_id stays, so the session
can be continued with create --session. cancel waits for that, up to
--timeout, then prints the task. On a timeout (exit 1) the request stays
and the worker still acts on it. A running task whose worker is gone is
reclaimed instead and printed failed (worker_died). A running task whose
lock file is missing gets the request, and is reported as list reports it.

A done or failed task cannot be cancelled: invalid_input, naming its
status, and the task is unchanged.

Output: the task, as show prints it.

` + taskFields + `
Exit codes:
  0  Cancelled, or stopped: read its status.
  1  The timeout elapsed, cancel was stopped, or the queue could not be read
     or written.
  2  Unknown id, a done or failed task, usage error or invalid input;
     nothing was changed.

Errors: unknown_flag, invalid_input (exit 2); timeout, stopped, internal (exit 1).
`,
		Setup: func(fs *flag.FlagSet) Runner {
			timeout := fs.Duration("timeout", 30*time.Second, "Wait at most `DURATION` for a running task's worker to stop it.")
			return func(ctx context.Context, env *Env, args []string) (int, error) {
				if len(args) != 1 {
					return 0, UsageError("invalid_input", "expected one task id; got %d", len(args))
				}
				id := args[0]
				t, err := task.Cancel(ctx, env.Environ, id, *timeout, func() { reportNotes(env, task.Notes{Unknown: []string{id}}) })
				var late *task.TimeoutError
				switch {
				case errors.As(err, &late):
					return 0, Failure("timeout", "task %s is still running after %s; its worker has the stop request", printable(id), *timeout)
				case errors.Is(err, context.Canceled):
					return 0, Failure("stopped", "stopped while waiting for task %s to stop", printable(id))
				case err != nil:
					return 0, taskError(err)
				}
				if err := writeTask(env, t); err != nil {
					return 0, err
				}
				return exitOK, nil
			}
		},
	}
}
