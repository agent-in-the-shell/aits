---
name: aits
description: Run Claude Code, Codex or Antigravity CLI (agy) as a sub-agent from the shell, queue agent work and collect it later, find and continue an earlier agent conversation, or run scheduled commands with a timeout, a run record and deduplicated alerts, with the aits CLI. Use when asked to hand a prompt to another coding agent, get a second agent's review or fix, run agent jobs in the background, resume a past Claude Code, Codex or agy session, or set up or check a cron or launchd job.
---

# aits

`aits` is one binary that drives vendor coding-agent CLIs (`claude`, `codex`, `agy`)
for you and reports back in JSON. It never talks to a model itself: the
agents use the user's own logins.

The installed binary's help is the authority for its version. When this
skill and `aits COMMAND --help` disagree, follow the help, and check what is
installed with `aits version`.

## Which command

| Job | Command |
| --- | --- |
| Ask an agent one thing and wait for the answer | `aits shell submit` |
| Continue that conversation | `aits shell submit --session ID` |
| Find an earlier conversation to continue | `aits session search` |
| Queue work and collect it later | `aits task create`, then `aits task work` |
| Wait for a queued task to finish | `aits task wait ID --timeout 9m` |
| Wait for the first of several tasks | `aits task wait A B C --any --timeout 9m --json` |
| Queue a follow-up in the same conversation | `aits task create --after ID` |
| Queue a continuation of any session, e.g. a failed round's | `aits task create --session ID` |
| See queued and finished work | `aits task list`, `aits task show ID` |
| Keep one runbook's scheduled runs together | `aits task create --label NAME`, `aits task list --label NAME` |
| Withdraw a queued task before a worker takes it | `aits task cancel ID` |
| Run a cron or launchd job with a timeout, a lock and alerts | `aits job run NAME -- COMMAND` |
| See how scheduled jobs last ran, and which are failing | `aits job list` |
| Install the jobs a file declares into this machine's crontab | `aits job apply FILE` |
| Record an event, or check what the event gateway recorded | `aits-gw event put`, `aits-gw status`, `aits-gw inbox check` (a separate binary; see below) |
| Which aits is installed | `aits version` |
| Full help for any command | `aits help COMMAND...` or `aits COMMAND --help` |

## Always use --json

Pass `--json` on every call. stdout is then exactly one JSON object: the
result, or `{"error":{"code":"…","message":"…"}}`. Diagnostics and warnings
go to stderr; never parse stderr.

Exit codes: `0` success, `1` the operation failed, `2` usage error or invalid
input (nothing was started or written). An agent's own exit code is inside
the result as `exit_code`, never aits's exit code. Always read `status`,
not just the exit code.

Flags go before or after the prompt; `--` ends flags, so a prompt that
starts with `-` is `-- "-prompt"`. A long prompt, or one you build in a
file, goes on stdin with `-` as the prompt: `aits shell submit --agent
claude --json - < prompt.md` (at most 16 MiB). An unknown flag or command is
exit 2 (`unknown_flag`, `unknown_command`); it is never sent as a prompt.

## Run one prompt: aits shell submit

```sh
aits shell submit --agent codex --cwd ~/src/proj --json "Review internal/task for bugs; list them, change nothing"
```

```json
{"status":"ok","agent":"codex","session_id":"…","answer":"…","exit_code":0,"duration_ms":81234}
```

- `--agent` is required: `claude`, `codex` or `agy` (Google's Antigravity
  CLI, 1.5.20 or later). Codex runs only inside a git repository.
- `--cwd DIR` is where the agent works (default: the current directory).
- `--timeout DURATION` (default `30m`) stops the agent; raise it for big jobs.
- `--env NAME` passes one variable from your environment to the agent;
  repeat it per variable. Nothing else is passed except what the vendor
  needs, so name API keys or tool settings the agent must see.
- `--session ID` continues the conversation `ID`: the `session_id` of an
  earlier result, or one from `aits session search`.
- `--model MODEL` runs the agent with that model, named as its vendor names
  it (`sonnet`, `opus` for Claude Code; a model id for Codex; a slug from
  `agy models` for agy). Without it the
  vendor's default runs. aits does not check the name: one the vendor
  rejects is `agent_failed`, with the vendor's message in `stderr_tail`.
- `--write` lets the agent edit files and run commands; see below.
- `--allow-tool TOOL` (Claude Code only, repeatable) lets the agent run that
  one tool without asking, in Claude Code's syntax: `Read`,
  `"Bash(git diff:*)"`, `mcp__server__tool`. Every other call that needs
  approval is still refused and listed in `denied_tools`. Without `--write`
  an allowed command runs outside any sandbox, with the network. It prints a
  warning on stderr per tool; with codex or agy it is `invalid_input`.

Without `--write` the agent can read but not change anything: Claude Code
refuses tools that need approval (listed in `denied_tools`), Codex runs
read-only, and agy refuses edits and commands (in `denied_tools` as
`write_file` and `command`, without their targets). Your agy
`permissions.allow` rules still apply. A refused tool does not change the status; the agent may have
answered another way, so read `answer` and `denied_tools` together.
`denied_calls` says what each refused call wanted, as `{tool, input}`:
the command of a `Bash` call, the path of a file tool, the URL or the
pattern (500 bytes at most), which tells you the `--allow-tool` to add.
Claude Code refuses a loop or a command substitution (`for`, `$(...)`)
even when every command in it is allowed, while a pipe of allowed commands
runs; ask the agent to put such a step in a script file.

`--run-dir BASE` (submit and `task create`) gives each run a new directory
`BASE/ID` (mode 700) instead of `--cwd`; `--worktree` makes it a detached
git worktree of `--cwd`'s repository at `HEAD`, under `--run-dir` or
`$AITS_HOME/worktree`, so parallel writers never share a tree. The result's
`dir` (a task's `run.dir`) says where it ran; a follow-up runs there too.
aits never removes a worktree: review, merge, then `git worktree remove`.
The prompt may use `{{aits.date}}`, `{{aits.task_id}}` and
`{{aits.run_dir}}`, filled when the run starts.

`--report` (submit and `task create`; a follow-up inherits it) appends a
fixed instruction to the prompt (printed in `shell submit --help`) and
reads the answer's last line `AITS-REPORT {...}` into `report`:
`{state, summary, question}`, with `state` `done`, `blocked` (it needs a
decision or information: answer `question` with `--session`) or `failed`.
Without a usable line, `report_error` says why. Branch on `report.state`
instead of parsing prose, but still check the work yourself.

`usage` says what a run spent, on any status the agent reported it:
`input_tokens` (cached included), `cached_input_tokens`, `output_tokens`
and, Claude Code only, `cost_usd`. Claude Code's figures cover the whole
run with its subagents; a task's is `run.usage`. Keep your own budget:
aits enforces none.

### Statuses

| status | Meaning | What to do |
| --- | --- | --- |
| `ok` | The agent answered | Use `answer`; keep `session_id` to continue |
| `agent_failed` | The agent exited non-zero or reported an error | Read `message` and `stderr_tail` (login, quota, bad cwd) |
| `bad_agent_output` | The agent's output was not usable | Usually a vendor CLI version aits does not understand; report it |
| `output_too_large` | One output event exceeded 16 MiB | Ask for a shorter answer, or have the agent write a file |
| `timeout` | `--timeout` elapsed; the agent was stopped | Continue with `--session` and a narrower prompt, or raise `--timeout` |
| `stopped` | aits got a signal; the agent was stopped | Rerun or continue with `--session` |
| `incomplete` | The agent answered, but background work it waited for was stopped (`stopped_tasks`) | `answer` lacks that work: continue with `--session`, or raise `--timeout` |

Background work (claude): an agent may start background agents or
workflows and answer once they report back. aits sets
`CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS=0`, so Claude Code waits for them
until `--timeout`; pass the variable with `--env` to set your own limit.
Work stopped before it reported back makes the run `incomplete`. A command
the agent ran with `run_in_background` is not waited for, and Codex waits
for no background work: ask for long steps in the foreground.

Every status but `ok` has a one-line `message`. `session_id` is present
whenever the agent reported one, on any status, so a timed-out conversation
can still be continued.

Errors before the agent starts (no result, exit 1): `agent_not_found` (the
vendor CLI is not on PATH), `agent_start_failed`, `stdin_failed`, `stopped`,
`internal`. Exit 2: `invalid_input`, `unknown_flag`.

### Antigravity CLI (agy)

- aits never passes `--agent` to agy: since agy 1.5.17 a custom agent
  draws quota at 4 times the standard rate (antigravity-cli#1890). Put
  instructions in the prompt, `AGENTS.md` or `GEMINI.md`.
- `aits session search` cannot read agy's conversations (SQLite with an
  unpublished schema): keep the `session_id` aits returns, or find one with
  `agy conversations list`.
- From cron, launchd or SSH on macOS agy cannot read its keychain login
  ("authentication required"): see `aits task --help`.
- Parallel agy runs have failed with an empty conversation id
  (`bad_agent_output`): rerun it.

### Writing files: --write

`--write` lets the agent edit files and run commands in its working
directory without asking, inside its vendor's sandbox. Use it only when the
user asked for changes to be made, on that one call; it is never a default
and no variable turns it on. aits prints a warning on stderr every time,
even with `--json`; that is expected.

Inside the sandbox, writes outside the working directory (and temp
directories) fail, for example a build cache under `$HOME`. A command the
sandbox stopped is not in `denied_tools`: it looks like any failed command,
so if the agent reports permission errors, that is why. Codex keeps `.git`
read-only: commit yourself afterwards. agy with `--write` approves edits
and runs commands in its terminal sandbox (no network, writes only in the
working directory). Claude Code leaves
`.claude/.cc-writes` in the working directory.

A typical review-then-fix:

```sh
r=$(aits shell submit --agent codex --cwd ~/src/proj --json "Review internal/task for bugs")
sid=$(printf '%s' "$r" | jq -r .session_id)
aits shell submit --agent codex --cwd ~/src/proj --session "$sid" --write --json "Fix the first bug you listed and run its tests"
```

## Find a conversation: aits session search

```sh
aits session search --agent claude --cwd ~/src/proj --since 72h --json process group timeout
```

```json
{"results":[{"agent":"claude","session_id":"…","cwd":"/Users/…/proj","updated_at":"…","snippet":"…"}],"skipped":{"files":0,"lines":0}}
```

Every term must appear somewhere in the session's user and assistant text,
ignoring case; tool output and thinking are not searched. Results are newest
first, at most `--limit N` (default 20). `--source interactive` keeps
sessions a person ran; `--source scripted` keeps ones run by `claude -p` or
`codex exec`, which includes aits's own runs. No match is `"results":[]`
with exit 0, not an error. Pass a result's `session_id` and `agent` to
`aits shell submit --session` with `--cwd` set to its `cwd`.

## Queue work: aits task

A task is a stored prompt that a worker runs later. The queue lives under
`$AITS_HOME/task` (default `~/.local/share/aits/task`).

```sh
id=$(aits task create --agent claude --cwd ~/src/proj --json "Review internal/session for bugs" | jq -r .id)
next=$(aits task create --after "$id" --json "Fix the first bug you found" | jq -r .id)
aits task work --json        # runs the oldest claimable task, then exits
aits task show "$id" --json
aits task wait "$id" --timeout 9m --json   # blocks until it is done or failed
```

- `aits task create` takes the same `--agent`, `--cwd`, `--env`, `--timeout`,
  `--model`, `--write` and `--allow-tool` as `shell submit`, and prints
  `{"id":"…","status":"queued"}`.
- `--after ID` queues a follow-up that continues task `ID`'s conversation,
  with its agent and cwd, once `ID` is done. A follow-up gets write access
  only from its own `--write` and allowed tools only from its own
  `--allow-tool`, never from its parent; it keeps its parent's
  model and `--label` unless it gives its own. A task may have only
  one follow-up that has not failed.
- `--label LABEL` (letters, digits, `.`, `_`, `-`) groups tasks, such as
  the runs of one scheduled runbook: `task list --label LABEL` shows only
  them and `task work --label LABEL` claims only them, so one runbook's job
  never runs another's queued task. A scheduled runbook job:
  `aits task create --label oss-radar --agent claude --cwd ~/notes --json - < prompt.md`
  then `aits task work --label oss-radar --json`; every run keeps its answer
  and `session_id`, so any run can be continued later with `--after ID`,
  or interactively with `claude --resume SESSION_ID` in its `cwd`.
- `--session ID` queues a task that continues session `ID`, as
  `shell submit --session` does: a failed round's `run.session_id`, or one
  found with `session search`. `--agent` is required; pass the session's
  `--cwd`. It is claimable at once and takes `--model`, `--write` and
  `--allow-tool` only from its own flags. Not with `--after`. While another
  queued or running task continues `ID`, create refuses it
  (`invalid_input`, naming that task): one session, one writer.
- `aits task work` claims one task, runs it, records the result and exits.
  `--jobs N` runs up to N at once instead, claiming more as they end until
  nothing is claimable, printing one task per line as each ends (exit 1 if
  any did not end `done`). `--max-running N` claims only while fewer than N
  tasks (of `--label`, if given) run across every worker. Without `--jobs`,
  run it in a loop, or in several terminals for parallel workers;
  `--agent AGENT` claims only that agent's tasks, `--label LABEL` only
  that label's. With nothing claimable it
  prints `{"status":"empty"}` and exits 0: stop looping then. Its exit code
  is 1 when the task failed.
- `aits task list --json` lists every task oldest first, each with its `run`
  (`status`, `session_id`, `started_at`, `finished_at`, `message`; no
  `answer`) once it has one; ids it could not read are in `"skipped"`.
  `--status STATUS` (`queued`, `running`, `done`, `failed`) keeps only those,
  and `--label LABEL` only that label's.
  A running task has `active_at`: when its agent last printed output
  (marked at most every 5s; `lease.active_at` in `show`). One that stops
  moving while the task runs is stuck: aits judges nothing, so pick your
  own threshold and `task cancel` it.
  `aits task show ID --json` prints the whole task, with the answer.
- `aits task wait ID --json` blocks until the task is `done` or `failed`,
  then prints it as `show` does, with exit 0 either way: read `status`. Use
  it instead of polling `show`, which never notices a dead worker. It starts
  no worker, so something must run `task work`. Always pass `--timeout`
  below your shell tool's own limit (Claude Code's Bash tool stops a command
  after 2 minutes by default, 10 at most); on `timeout` (exit 1) the task is
  untouched: call `wait` again. A signal ends it with `stopped`.
- Running several tasks at once: `aits task wait A B C --any --json` returns
  as soon as one of them ends (without `--any`, once all have), printing
  `{"ended":[TASK...], "pending":[ID...]}`. Handle what ended, then wait
  again on `pending`. On a timeout or a stop it still prints both, with
  `error` added, and exits 1. Up to 256 ids, each once.
- To follow the whole queue instead, read `$AITS_HOME/task/events.jsonl`
  (`tail -F`): one JSON line per transition, `{at, id, event, status,
  run_status, label}`, with `event` one of `created`, `claimed`, `started`,
  `ended` or `cancelled`. It is a hint: confirm with `task show`.
- `aits task cancel ID --json` withdraws a `queued` task that has the wrong
  prompt, `--cwd` or `--write`: it becomes `failed` with run status
  `cancelled`, its queued follow-up fails, and its session is free for the
  corrected task. On a `running` task it asks the task's worker to stop the
  agent (TERM, then KILL 5s later), waits up to `--timeout` (default 30s),
  and prints the task `failed` with run status `stopped` and message
  `stopped by task cancel`; `run.session_id` stays, so redirect it with
  `task create --session`. A task whose worker is gone prints `worker_died`.
  On `timeout` (exit 1) the request stays and the worker still acts on it.
  A `done` or `failed` task is refused (`invalid_input`).

Task `status` is `queued`, `running`, `done` or `failed`. A worked task has
a `run`: the `shell submit` result fields plus `started_at` and
`finished_at`. `run.status` is one of the shell statuses above, or:

- `not_started`: the agent never started, or the task is a follow-up whose
  parent does not exist, failed or ended without a session.
- `worker_died`: the worker exited before recording a result. `list`,
  `work` and `wait` find this by themselves; nothing needs repairing. Create the task
  again to retry.
- `cancelled`: withdrawn with `aits task cancel` before any worker claimed
  it; the agent never ran. (A running task that cancel stopped is
  `stopped`, message `stopped by task cancel`.)

Only a `done` task's `run.answer` is the agent's answer; read
`run.message` for any other.

### Running on a schedule

To run agent work at set times or keep draining the queue with no terminal
open, have the OS scheduler start aits, or declare the commands as jobs and
run them from `aits job sched` (below). See `aits task --help`.

```sh
# crontab -e
0 9 * * 1-5  aits task create --agent claude --cwd ~/src/proj "Review the commits since yesterday for bugs"
*/5 * * * *  aits task work --json >> ~/aits-work.log
```

On macOS prefer a launchd agent, which never starts a job again while it
is running:

```xml
<!-- ~/Library/LaunchAgents/local.aits-work.plist; launchctl load it -->
<plist version="1.0"><dict>
  <key>Label</key><string>local.aits-work</string>
  <key>ProgramArguments</key>
  <array><string>/opt/homebrew/bin/aits</string><string>task</string><string>work</string><string>--json</string></array>
  <key>StartInterval</key><integer>300</integer>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>/opt/homebrew/bin:/usr/bin:/bin</string></dict>
  <key>StandardOutPath</key><string>/Users/YOU/aits-work.log</string>
</dict></plist>
```

- A scheduled job gets a bare environment. `PATH` must reach `aits` and the
  agent CLI, or the task fails with run status `not_started`. `HOME` must be
  the user's (the agent's login, and the queue unless `AITS_HOME` is set);
  `create` and `work` must use the same queue.
- `--env NAME` is read from the worker's environment: set the variable in the
  `work` job, not the `create` job.
- Claude on macOS fails with `Not logged in` under cron, launchd or SSH: its
  login is in the login keychain, which those jobs cannot read. Create a
  token once with `claude setup-token`, keep it in a mode-600 file, and
  have the `work` job's script `export CLAUDE_CODE_OAUTH_TOKEN="$(cat FILE)"`;
  aits passes that variable to claude without `--env`. Never put the token
  in a crontab line or argv, and do not rely on `~/.claude/.credentials.json`
  (two copies of one login can sign each other out). A token run has no
  claude.ai connectors: to keep the keychain login and its connectors, run
  the commands as jobs from `aits job apply FILE --sched` (below).
- An idle run prints `{"status":"empty"}` and exits 0. Overlapping cron runs
  claim different tasks, so slow tasks can pile up workers: cap them with
  `--max-running N`, or use launchd, which never overlaps a job.
- Check what failed, and why, in one call:
  `aits task list --status failed --json | jq -r '.tasks[] | "\(.id) \(.run.status) \(.run.finished_at)"'`.
  `not_started` lines point at the job's `PATH`; continue `timeout` ones with
  `task create --session`.

## Scheduled commands: aits job

`aits job run NAME --timeout DUR --on-alert PROGRAM -- COMMAND [ARG...]` is
what a crontab line or a launchd agent runs: any command, an agent or not.
aits runs it once and exits; the schedule stays with cron, launchd or
`aits job sched`. It gives each run what a bare cron line lacks:

- COMMAND runs in its own process group with stdin `/dev/null` and the
  same bare environment an agent gets, plus `--env NAME`; on `--timeout`
  (default 30m) or a signal the whole group is stopped, and anything it
  leaves running in the background is killed once it exits.
- Its stdout and stderr go to `$AITS_HOME/job/NAME.log`, rotated at 5 MiB.
- A run that finds the previous one still going is `skipped` and exits 0.
- Alerts are decided by aits and delivered by `--on-alert PROGRAM` (an
  absolute path), which gets one JSON object on stdin with `kind`
  (`failure`, `repeat`, `recovery`), `status`, `message`, `failures`,
  `output_tail` and `log`. The same failure repeats 15m, 30m, 1h, 2h, 4h
  apart, then every 6h; a different one alerts at once; the first `ok`
  after a failure sends one `recovery`. A stop from outside never alerts.
  aits sends nothing itself: the program posts to chat, mails, or pages.

```sh
# crontab -e
MAILTO=""
30 23 * * *  /Users/YOU/.local/bin/aits job run notes-backup --timeout 10m --on-alert /Users/YOU/bin/notify -- /Users/YOU/bin/notes-backup.sh
```

`--json` prints one record: `name`, `status`, `exit_code` (once COMMAND
ran), `started_at`, `finished_at`, `duration_ms`, `message`, `alert`
(`none`, `failure`, `repeat`, `suppressed`, `recovery`) and `alert_error`
when the program failed, which never changes the status. Statuses:

- `ok`: COMMAND exited 0. `failed`: it exited non-zero or a signal killed it.
- `timeout`: `--timeout` elapsed. `stopped`: aits got a signal.
- `start_failed`: COMMAND could not start, or an `--env` variable is unset.
- `skipped`: the previous run still holds the lock; nothing ran.

aits exits 0 for `ok` and `skipped`, 1 for the others. Check every job in
one call: `aits job list --json | jq -r '.jobs[] | select(.failing) |
"\(.name) \(.failing.since)"'`; each job has `last` (its last record),
`last_ok_at` and, while it fails, `failing`.

To keep the jobs in a repo and install them on each machine, declare them in
a JSON file and run `aits job apply FILE` there (`--dry-run` first to see
what changes). Each job has `name`, `schedule` (5 cron fields) and
`command` (an absolute or `~/` path, then its arguments), and optionally
`timeout`, `env`, `on_alert` and `hosts` (short host names; without it,
every host); a top-level `path` is the PATH every job starts with:

```json
{"path": "~/.local/bin:/opt/homebrew/bin:/usr/bin:/bin",
 "jobs": [{"name": "notes-backup", "schedule": "30 23 * * *", "timeout": "10m",
           "on_alert": "~/bin/notify", "hosts": ["mbp"],
           "command": ["~/bin/notes-backup.sh"]}]}
```

apply owns one block of the crontab, between `# BEGIN aits job apply FILE`
and `# END aits job apply FILE`; every other line stays. It reports each job
as `added`, `changed`, `removed` or `unchanged` (`--json`: those lists and
`host`). Edit the file and apply again, never the block: apply refuses a
block line it did not write, an unknown key, a bad schedule or a missing
program, with exit 2 and the crontab untouched.

### One scheduler process: aits job sched

`aits job sched FILE` runs the same file's jobs itself, in the foreground
until a signal: each minute it rereads FILE and runs every job due since its
last check, exactly as `job run` would (lock, log, record, alerts). A job
due several times while the Mac slept or sched was down runs once; cron's
day-of-month/day-of-week rule holds. Use it on macOS, where cron cannot
read the login keychain: `aits job apply FILE --sched` installs
`~/Library/LaunchAgents/aits.sched.ID.plist` (KeepAlive, output in
`$AITS_HOME/job/sched-ID.log`), bootstraps it in `gui/UID` and removes
FILE's crontab block, so each job runs one way. Its jobs then have the
keychain login and claude.ai connectors a terminal has. Apply again without
`--sched` to go back to cron. `--json` adds `sched`: `label`, `plist` and
`change`. Edits to FILE need no apply; after upgrading aits run
`launchctl kickstart -k gui/$(id -u)/LABEL`. A LaunchAgent runs only while
the user is logged in. `job list --json` adds `sched`: per file
`checked_at` (stale means no sched runs), `next` (`[{name, at}]`) and
`error` (FILE could not be reread; the last good jobs still run). sched
prints each run's record as it ends, exits 0 on a signal after stopping
running jobs (`stopped`), 1 when another sched holds FILE, 2 for an
invalid FILE. `--sched` off macOS is exit 2.

## Run a loop: implement, check, fix, review, stop

aits runs one iteration well; the loop is yours. Before starting, know your
check (a command whose result you read, such as the tests) and your stop
condition (a clean review, or a round limit). A worker must be running
(`aits task work` in a loop elsewhere, or the scheduler); the agents work in
a separate tree so the user's checkout is untouched.

```sh
git -C ~/src/proj worktree add ../proj-x -b feat/x; wt=~/src/proj-x

# wait_task ID: the task once it ends, waiting again while wait times out
wait_task() {
  while t=$(aits task wait "$1" --timeout 9m --json); [ "$(printf '%s' "$t" | jq -r '.error.code // ""')" = timeout ]; do :; done
  printf '%s' "$t"
}

id=$(aits task create --agent claude --cwd "$wt" --write --json "Add X. Run go test ./... before you finish." | jq -r .id)
for round in 1 2 3 4 5; do
  [ "$(wait_task "$id" | jq -r .status)" = done ] || break        # failed: see below
  if ! out=$(cd "$wt" && go test ./... 2>&1); then                 # your check, not the agent's word
    fix=$(printf 'The tests fail:\n%s\nFix them.' "$(printf '%s' "$out" | tail -n 200)")
  else
    rid=$(aits task create --agent codex --cwd "$wt" --json "Review the uncommitted changes for bugs. Reply exactly LGTM if there are none." | jq -r .id)
    review=$(wait_task "$rid" | jq -r '.run.answer // ""')
    [ "$review" = LGTM ] && break                                  # stop: clean review
    fix=$(printf 'A reviewer found:\n%s\nFix what is right, then run the tests.' "$review")
  fi
  [ "$round" = 5 ] && break                                        # stop: round limit
  id=$(printf '%s\n' "$fix" | aits task create --after "$id" --write --json - | jq -r .id)
done
```

- **Check yourself.** Run the tests or lint in the tree and read the result;
  an agent's "tests pass" is not a check.
- **Review apart.** A new task, so a fresh session, without `--write`,
  ideally by the other agent. Pass its findings to the implementer as a
  follow-up.
- **Stop.** Always cap the rounds, and report how the loop ended: clean,
  round limit, or a failure.
- **Redirect a running round.** When another task's result shows a running
  one is going the wrong way, `aits task cancel ID --json` stops it
  (`stopped`), then `task create --session` its `run.session_id` with the
  correction.
- **After a failure.** `--after` follows only a `done` task with a session. If
  a round fails with `timeout` or `agent_failed`, read `run.message`, then
  continue its `run.session_id`, when it has one, with
  `aits task create --session` and `task wait` (or, in a script,
  `aits shell submit --session`); without a session id, queue a new task
  that says what happened. A `worker_died` round's agent may still be
  running: continue its session only once you have checked that no agent of
  it runs, or queue a new task instead.
- **One tree per loop.** Parallel loops each get their own `git worktree`:
  `task create --worktree --cwd REPO --write …` makes one per task (its
  `run.dir`), and its follow-ups stay in it. Never two writing agents in
  one tree.
- **Blocking is fine in a script.** A script with no time limit can use
  `aits shell submit --session` for each round and skip the queue. An agent
  whose shell tool times out uses `task create` and `task wait` as above.
- **Commit yourself** once the loop ends, after reading the diff: Codex keeps
  `.git` read-only, and the loop's result is the user's to accept.

## Direct several agents: goals, sessions, tasks

When you split one goal among several agents, cut it in three levels:

- **Goal: a `--label`.** Every task for it carries the label, so
  `task list --label`, `task work --label` and `events.jsonl` show only it.
- **Sub-goal: a session.** One agent's piece, done and checked on its own,
  touching files no other running piece touches. Its first task takes
  `--worktree --cwd REPO`; its follow-ups run in the same `run.dir`, so one
  session is one worktree is one branch.
- **Round: a task.** One run that ends with a result; with `--report`, its
  `run.report.state` (`done`, `blocked`, `failed`) says what to do next.

Continue the session (`--after ID`) when the next round needs what the
agent already knows: an answer to its `blocked` question, review findings to
fix, a failing test. Start a new session instead:

- to review: a new task with `--cwd` the reviewed `run.dir`, without the
  author's context, ideally by the other agent;
- to switch agents: a Claude session cannot be continued by Codex;
- after a change of direction or repeated failures: give the new session the
  conclusions and the current diff, not the failed attempts;
- when each round's `usage` keeps growing: the agent re-reads a long
  conversation every round.

A session moves one step at a time (one follow-up that has not failed);
run pieces in parallel as separate sessions, not as branches of one. Pieces
that edit the same files conflict when merged, however separate their trees.

A director that runs for days or on a schedule does not keep one growing
session either: each tick starts fresh and rebuilds its view from
`task list --label LABEL --json` and `events.jsonl`. The queue is its memory.

## Events: aits-gw

`aits-gw` is a second binary from this repository, installed separately.
It **records** events and, for now, triggers or delivers nothing (shadow
mode). It shares the grammar, `--json` and exit codes of `aits`. Its reference
is `aits-gw help` or `aits-gw COMMAND --help`.

- `aits-gw event put KIND --source-id ID [KEY=VALUE...] --json` spools one
  event and prints `{"status":"spooled","id":…}`. It never needs a running
  server. KIND and keys are lowercase letters, digits, `.`, `_`, `-`; the same
  `(KIND, --source-id)` put twice is recorded once and counted as a duplicate,
  so a retry is safe.
- `aits-gw serve` records the spool into SQLite. With `--inbox DIR` it also
  copies, read-only, each file under `DIR` (and its subdirectories) into an
  `inbox.file` event whose source id is `DIR/NAME`. `--inbox` repeats for
  several programs' inboxes; each inbox's files are its own events, so one
  name sent to two inboxes is two events. It runs in the foreground under
  launchd (docs/gw-launchd.md) and stops on SIGTERM with
  `{"status":"stopped","ingested":N}`. Do not start it from an agent: the
  user's supervisor owns it, and a second one fails with `already_serving`.
- `aits-gw status --json` reports `serving`, `spooled`, `rejected`,
  `events`, `duplicates`, `last_ingested_at` and `schema_version`, with
  `"status":"ok"`, whether or not serve runs.
- `aits-gw inbox check --inbox DIR --json` compares the files under `DIR`
  with their `inbox.file` events; give it the same `--inbox` list as serve,
  in the same order. A file moved from one inbox into another still matches.
  Entries are named by source id: `status` is `ok`, or `mismatch` with the
  names under `missed` (a file with no event), `extra` (an event with no file,
  or a changed one) and `duplicates`. Files younger than 10s are `pending`,
  not missed. Both statuses exit 0; read `status`.
- `aits-gw serve --routes FILE` also records which route each `inbox.file`
  event goes to, from the rules of a routes file another program writes
  (`aits-gw route check --help` documents it). Nothing is queued or
  delivered yet: the route is only recorded. A version 2 routes file also
  declares the other kinds it routes (`"kinds"`, rules with `"event"`), such
  as events producers put with `event put`; an event of an undeclared kind
  is recorded but never routed or queued (fail closed): `status` counts it
  as `undeclared` and `route check` lists it.
- `aits-gw event list [--kind K] [--kind-prefix P] [--where KEY=VALUE]
  [--since D] [--limit N] [--no-payload] --json` lists recorded events,
  oldest first, with `seen` and `route`; `truncated` says more matched. A
  producer reconciles what it put through it, never by reading gw.db.
- `aits-gw route check --routes FILE --inbox DIR... [--since 168h] --json`
  routes the recorded events with FILE and compares each route with where
  its file went: `matched`, `mismatched` (`routed` and `actual`),
  `unrouted`, and `unknown` (file gone; not a mismatch). Run it before
  anything depends on the routes.
- Each routed event has one owner delivery (`d-…`, `"role":"owner"`),
  queued for its route, and an fyi copy (`f-…`, `"role":"fyi"`) for each
  other route a routes rule with `"role":"fyi"` names. A consumer takes the
  next with `aits-gw wait --route R [--timeout D] [--lease 30m] [--overdue
  1h] --json`: status `delivered` with `delivery`, `role`, `version`, the
  `event`, and for an owner delivery a `token` (or `timeout`, `stopped`).
  Deliveries that waited longer than `--overdue` come first, then urgent
  ones (rule `"urgent":true`). An fyi copy is read as it is handed out;
  never ack it (`not_owner`). An owner delivery is claimed for the lease;
  when handled, run `aits-gw ack DELIVERY --token T [--follow-up ITEM |
  --no-follow-up REASON] [--evidence KEY=VALUE]` (status `acked`; a route
  rule may require evidence, else `missing_evidence`), or `aits-gw release
  DELIVERY --token T --reason TEXT` (status `released`) to put it back.
  Pass the `token` from wait, and `--version N` if you read the delivery
  elsewhere: `stale_token` means its lease ran out or it was claimed again,
  and `stale_version` means it changed; read it again rather than retry.
  Say what comes next with `--follow-up` or `--no-follow-up`; without
  either, the ack is recorded as `{"none":"not given"}`. A lease that runs
  out puts the delivery back too. On a shared route, `--where KEY=VALUE`
  (repeatable) on `wait` and `queue` keeps only deliveries whose event
  payload matches, e.g. `--where pane=w1`; a kind with `expire_after` in the
  routes file is acked `expired` when nobody claims it in time.
  `aits-gw queue [--route R] --json` shows
  what waits and for how long. serve acks a delivery itself when the inbox's
  consumer files, moves or removes its file, so do not ack those.
- A delivery you cannot handle now: `aits-gw release DELIVERY --token T
  --reason TEXT [--cooldown 30s]` puts it back after the cooldown. Each
  release, and each lease that lapses, counts in `failures`; past 5 it goes
  to `anomaly` (no longer handed out; `queue` counts it) and gw opens a
  super-agent item for it (`anomaly_item`), which cannot close until the
  super-agent runs `aits-gw resolve DELIVERY --by super-agent --requeue |
  --to ROUTE --reason TEXT | --follow-up ITEM | --no-follow-up REASON`
  (status `resolved`; `not_anomaly` if it is not in anomaly).
- A delivery that belongs to another route: `aits-gw forward DELIVERY --to
  ROUTE --reason TEXT --token T` (status `forwarded`): your copy closes and
  the target's becomes the owner delivery (its fyi copy is upgraded). A
  route never owns an event twice (`already_held`; the super-agent may);
  after 3 routes a forward goes to the super-agent, which may forward once
  more (`hop_limit` after that). When an item moves (`item transfer`,
  `item merge`), its queued deliveries move with it, and a claimed one
  carries a `handover`: once you ack it, the new owner gets an fyi copy if
  you named a follow-up item, or the delivery itself if you did not.
- Work that has to outlive a conversation is a task item in gw. Open one
  with `aits-gw item open --owner ROUTE --key KIND:ACTION:OBJECT --title
  TEXT --by NAME --due 48h [--remind 24h] [--event EVENT_ID] --json`
  (`--by user` when the user asked directly, `gw` for gw's own). The key
  names the work without any one occurrence's id (`task:fix:job-x`, not a
  run id), so meeting the same work again returns the open item (status
  `retrieved`) and adds you as a follower. To act on a delivery, open the
  item and ack the delivery in one step: `item open ... --ack DELIVERY
  --token T` (the item becomes the ack's follow-up; on any error neither
  happens). A new item for another owner reaches it as an `item.assigned`
  delivery; a retrieve by someone else as an fyi `item.retrieved`.
- Close an item with `aits-gw item done ITEM --by OWNER --result TEXT
  --version N` (status `done`), `aits-gw item reject` or
  `aits-gw item fail` with `--reason TEXT` instead (status `rejected`,
  `failed`), or
  `aits-gw item withdraw ITEM --by OPENER --reason TEXT --version N`
  (status `withdrawn`; the super-agent withdraws for the user).
  `--version` is the one you read: `stale_version` means something
  changed, such as a new related event; read the item and decide again.
  The result reaches the owner, the opener and the followers, except the
  closer, as `item.result` deliveries; the user's goes to the super-agent,
  which tells the user and then runs `aits-gw item relayed ITEM --by
  super-agent` (status `relayed`).
- `aits-gw item extend ITEM --by OWNER --due D --reason TEXT --version N`
  (status `extended`; at most 3 times, then `extension_limit`).
  `aits-gw item transfer ITEM --by OWNER --to ROUTE --reason TEXT
  --version N` (status `transferred`, or `merged` when the target already
  has an open item of the same key). `aits-gw item merge ITEM --by OWNER
  --into ITEM --reason TEXT --version N` (status `merged`).
  `aits-gw item show ITEM [--history]` and `aits-gw item list [--status
  open|closed|all] [--owner R] [--opener N] [--to-relay]` read them. With
  `--ack`, `--delivery-version N` checks the delivery as `ack --version`
  does.
- Before telling a worker to do a step, record it: `aits-gw dispatch record
  --item ITEM --worker NAME [--step TEXT] --by OWNER [--ack DELIVERY --token
  T] --json` (status `recorded`) prints a dispatch id (`dsp-…`); give it to
  the worker with the step. The worker's events carry it as payload
  `dispatch=ID` (and `dispatch_state=done` or `gone` when the step ends or
  the worker disappears): gw routes them to the item's owner before the
  routes file, never expires them, and moves the record from `preparing` to
  `sent`, `finished` or `interrupted`. A new step on the item supersedes the
  active one. A worker may leave the id on what it creates, such as a PR
  trailer `AITS-Dispatch: dsp-…`; a producer that reads it sends
  `dispatch_hint=ID`, used only while the item is open.
  `aits-gw dispatch sent DSP --by OWNER` (status `sent`) confirms the
  worker took it.
- To have a source item's events reach you without a dispatch hint (or
  over a wrong one), link it to your open item:
  `aits-gw link add --item ITEM --source github:org/repo#200 --by OWNER`
  (status `linked`, the link `active` until it is `ended`;
  `already_linked` if another item has it). Events whose
  payload has `source_item` equal to the source go to the item's owner,
  the routes file's route an fyi copy. The link ends when the item closes;
  `aits-gw link remove --source ID --by OWNER` (status `removed`) ends it
  earlier; `aits-gw link list [--item ITEM] [--source ID] [--active]`.
  Events recorded before the link keep their routing.
- After a restart, a step still `preparing` is checked with
  `aits-gw dispatch verify DSP --by OWNER --seen-until TIME
  --worker-alive|--worker-gone`
  (`--seen-until`: how far the producer has confirmed the worker's events):
  `verdict` `wait` (check again later), `resend` (resend with the same id),
  `interrupted` (it may have run: check its output before a new step) or
  `known`. `aits-gw dispatch show DSP` and `aits-gw dispatch list [--item
  ITEM] [--active]` read them.
- serve turns time into deliveries: an item's `--remind` time sends its
  owner `item.reminder`; an item past its due time, a decision untold too
  long, an answered or executing decision past its expiry, or an owner
  delivery queued too long escalates as `escalation.raised` deliveries:
  owner, then super-agent, then the health tier (the user), one tier per
  hour by default (`serve --timer escalate=1h --timer queue=4h --timer
  untold=26h --timer repeat=24h`). Only changing the object itself stops
  it (closing, extending or transferring the item, claiming the delivery);
  acking the escalation delivery does not. `aits-gw digest --json` lists
  untold decisions, results `to_relay`, overdue items, `open_items` per
  owner, anomalies, `escalations` and `at_user` (those at the health tier)
  for the super-agent's daily summary.
- A producer of a state-type source without a version puts each
  observation with payload `state_of=ITEM observation=ID observed_at=TIME`
  plus the state; gw delivers only a change from the newest observation
  (an older one is noted `stale`, the same state `same_state`, a re-sent
  observation id is a duplicate). A source it cannot replay is reported
  with `aits-gw event put producer.gap --source-id ID [route=ROUTE]
  missed=TEXT`, delivered to ROUTE (default the super-agent). Spool files
  that are not events go to spool/rejected, and the super-agent gets an
  item `task:check:rejected-spool`.
- `aits-gw health [--producer NAME=DURATION] [--super-agent 6h] [--spool 5m] [--clock 5m] --json`
  checks once and fails with `unhealthy` (exit 1, one `KEY: message` per
  incident: `serve_down`, `spool_stalled`, `clock_stalled`,
  `producer_silent:NAME`, `producer_behind:NAME`, `super_agent_idle`,
  `escalated:OBJECT:WHY`), else `{"status":"ok"}`. It notifies nobody: run
  it from the OS scheduler as `aits job run gw-health --on-alert NOTIFIER --
  aits-gw health`. A producer reports each scan with `aits-gw event put
  producer.heartbeat --source-id NAME-TIME producer=NAME
  oldest_unconfirmed_s=N` (recorded, never routed).
- Decisions that wait for the user live in gw, not only in a conversation
  or a status file. Raise one with `aits-gw decision open --owner ROUTE
  --raised-by NAME --question TEXT [--key KEY] [--option ID=LABEL...
  --recommend ID] --why TEXT [--link LABEL=URL] [--due 24h] [--expires 7d]
  [--executor ROUTE] [--supersedes ID] [--item ITEM] [--urgent] --json`:
  status `opened` (decision status `untold`), or `updated` when (owner,
  key) is already open (dedup). `--why` is required. gw sends the
  super-agent a `decision.to_tell` delivery (urgent with `--urgent`); only
  the super-agent tells the user, then runs `aits-gw decision told DEC --by
  super-agent` (status `told`). An untold decision never expires;
  `decision told` gives it at least an hour. `--item` ties it to a task
  item: it moves with the item and is withdrawn when the item closes.
- Record the user's answer only when the user gave it, in the agent the
  user answered:
  `aits-gw decision answer DEC --option ID [--text TEXT] [--by user]
  [--via chat] --json`
  (status `answered`). Each answer bumps `answer_seq` and is queued to the
  executor as a `decision.answered` event that `aits-gw wait --route
  EXECUTOR` delivers. Never answer from a recommendation. An answer to a
  closed decision fails `not_open` but is recorded, and the super-agent gets
  a `decision.late_answer` delivery.
- The executor acts only on the latest answer: `aits-gw decision executing
  DEC --by ROUTE --seq N` (status `executing`; `stale_answer` if the user
  answered again since), or in one step with the answer's delivery,
  `aits-gw ack DELIVERY --token T --executing DEC --seq N`. Then
  `aits-gw decision executed DEC --by NAME [--result URL]` (status
  `executed`), or `aits-gw decision decline DEC --by ROUTE --reason TEXT`
  (status `declined`) to not carry it out. A decision no longer needed is
  `aits-gw decision withdraw DEC --by NAME --reason TEXT` (status
  `withdrawn`); `aits-gw decision extend DEC --by OWNER --expires D
  --reason TEXT` (status `extended`, at most 3 times) moves its expiry.
  serve expires told ones past `--expires`. When a decision closes, its
  owner and executor get a `decision.result` delivery, and the super-agent
  an fyi copy if it told the user.
- `aits-gw decision list [--status open|answered|withdrawn|expired|all]
  [--owner ROUTE] [--due] --json` lists them (`--due`: open and past due, to
  remind the user); `aits-gw decision show DEC --json` adds the history.

Each command's `--help` lists its error codes and exit codes.

## Version: aits version

`aits version --json` prints `{"version":"…"}`, a release tag or a
pseudo-version ending in the commit. If a flag or field in this skill is
missing from the installed help, the binary is older than the skill:
upgrade with `go install github.com/agent-in-the-shell/aits/cmd/aits@latest`.
`unknown_version` (exit 1) means the binary was built without version data.

## Don'ts

- Do not parse text output or stderr; use `--json`.
- Do not treat exit 0 alone as an answer: `task work` exits 0 with
  `{"status":"empty"}`, and `session search` exits 0 with no results.
- Do not add `--write` to a run the user did not ask to make changes.
- Do not `--allow-tool` a tool the user did not ask for, and never a bare
  `Bash` or `Bash(*)`: name the one command, such as `"Bash(curl:*)"`.
- Do not pass secrets in the prompt; pass the variable's name with `--env`.
