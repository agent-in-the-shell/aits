package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/agent-in-the-shell/aits/internal/shell"
)

func shellGroup() *Command {
	return &Command{
		Name:     "shell",
		Summary:  "Run prompts through vendor agent CLIs.",
		Children: []*Command{submitCommand()},
	}
}

// submitDetails documents the output of "aits shell submit" (P5).
// promptDetails documents the prompt argument of shell submit and task create.
const promptDetails = `Prompt: PROMPT, or "-" to read it from stdin, at most 16 MiB; more is
invalid_input. It may use {{aits.date}} (the run's local date,
YYYY-MM-DD), {{aits.task_id}} (the task id; for submit, the run id) and
{{aits.run_dir}} (the directory the agent runs in), filled when the run
starts, so a queued task gets the day it runs. Another {{aits.NAME}} is
invalid_input; any other text, {{ included, is left alone.

A directory per run (--run-dir BASE): when the run starts, aits creates
BASE/ID, mode 700, and the agent works there instead of --cwd (the two
exclude each other); BASE is created if missing. ID is the task id, or for
submit a new id of the same form. The result's dir (a task's run.dir) says
where it ran. --worktree makes that directory a detached git worktree of
--cwd's repository at its HEAD, under --run-dir BASE or else
$AITS_HOME/worktree: one tree per agent, so parallel writers never share
one. git must be on PATH; if it fails, nothing runs (a task ends
not_started with git's message). aits never removes a worktree: review
it, merge it, then git worktree remove it.

`

const submitDetails = promptDetails + `Output:
  With --json, stdout is exactly one JSON object: a result once the agent has
  started, otherwise {"error":{"code":"…","message":"…"}}. Without --json,
  stdout is the answer for status ok and empty otherwise; everything else
  goes to stderr, with control characters in the message, session id and
  denied calls shown as Go escapes (\x1b, \r): one "denied: TOOL INPUT"
  line per call.

Result fields:
  status       Always. One of the statuses below.
  agent        Always.
  session_id   When the agent reported one, on every status; pass it to --session.
  answer       For ok, and for incomplete: what the agent wrote before
               its background work was stopped.
  exit_code    Always. The agent's exit code; -1 if a signal ended it.
  duration_ms  Always.
  stderr_tail  Only for agent_failed: the last 4 KiB of the agent's stderr.
  message      Every status but ok: one line explaining it.
  denied_tools Claude Code and agy, on every status: the tool of each
               call refused for want of your approval, in order. Neither
               stops to ask, and a refusal leaves the status as it is: the
               agent may have finished another way.
  denied_calls With denied_tools: one {tool, input} per call, in the same
               order. input is the call's command, file_path,
               notebook_path, path, url or pattern (the first it has), at
               most 500 bytes; none for a call without one, and none for
               agy, which names each kind of action refused (command,
               write_file) once, without its target. Claude Code
               refuses a loop or a command substitution (for, $(...))
               even when each command in it is allowed; a pipe of
               allowed commands runs. Put such a step in a script.
  stopped_tasks
               Only for incomplete, Claude Code only: the description of
               each background agent or workflow that was stopped.
  report       With --report, on ok or incomplete: the agent's last line
               "AITS-REPORT {...}" read as {state, summary, question}, where
               state is done, blocked (it needs a decision or information:
               question) or failed. summary and question are cut at 2000
               bytes. The status and the answer are as without it.
  report_error With --report, when there is no usable report line: why.
  dir          With --run-dir or --worktree: the directory the agent ran in.
  usage        What the run spent, when the agent reported it, on any
               status: input_tokens (every prompt token, cached ones
               included), cached_input_tokens, output_tokens and, Claude
               Code only, cost_usd as Claude Code prices it. Claude
               Code's figures cover the whole run, subagents included;
               Codex's add up its turns; agy's cover the run, a resumed
               conversation's earlier turns not included. aits enforces
               no budget.

Statuses:
  ok                The agent answered.
  agent_failed      The agent exited non-zero or reported an error.
  bad_agent_output  The agent's JSON events were not usable.
  output_too_large  One output event exceeded 16 MiB; the agent was stopped.
  timeout           --timeout elapsed before the agent exited; it was stopped.
  stopped           aits got SIGTERM, SIGINT or SIGHUP before the agent
                    exited, even after a timeout; it was stopped.
  incomplete        The agent answered, but background work it was waiting
                    for was stopped before it reported back.

Report (--report): aits appends this to the prompt, after a blank line,
and reads the answer's last non-empty line:

  When you finish, end your reply with one last line of exactly this form,
  with nothing after it:
  AITS-REPORT {"state":"done","summary":"one sentence on what you did"}
  Use "state":"blocked" with a "question" field when you need a decision or
  information to go on, and "state":"failed" when you could not do the task.

Background work: Claude Code runs agents and workflows in the background
and gives the agent another turn when each one reports back; the answer is
the last turn's. aits sets CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS=0 for
claude, so Claude Code waits for that work until --timeout; pass the
variable with --env to set your own limit. Background work Claude Code
stopped, at that limit or for any other reason, before it reported back
makes the run incomplete. A command the agent ran in the background
(run_in_background) is not waited for: it is stopped when the agent exits,
and the status stays as it is. Codex waits for no background work; agy
waits for its own, bounded only by --timeout.

Stopping: on a timeout or a signal, aits sends TERM to the agent's process
group and KILL 5s later, or at once on a second signal. It still waits for
the group to exit and prints the result.
` + modelDetails + writeDetails + allowToolDetails + agyDetails + `
Errors (nothing was started):
  unknown_flag        exit 2  No such flag for this command.
  invalid_input       exit 2  A flag value, the prompt or an argument is invalid.
  agent_not_found     exit 1  The agent CLI is not on PATH.
  agent_start_failed  exit 1  The agent CLI could not be started.
  stdin_failed        exit 1  The prompt could not be read from stdin.
  stopped             exit 1  aits got a signal before the agent started.
  internal            exit 1  An unexpected failure inside aits.

Exit codes:
  0  The status is ok.
  1  Any other status, or an error marked exit 1 above.
  2  Usage error or invalid input; nothing was started.
`

func submitCommand() *Command {
	return &Command{
		Name:    "submit",
		Args:    "(PROMPT | -)",
		Summary: "Run one prompt through an agent CLI and return the answer and session id.",
		Details: submitDetails,
		Setup: func(fs *flag.FlagSet) Runner {
			agent := fs.String("agent", "", "`AGENT` CLI to run (required). One of: "+strings.Join(shell.Agents(), ", ")+".")
			cwd := NonEmpty(fs, "cwd", "Run the agent in `DIR` (default: the current directory).", "a directory")
			timeout := fs.Duration("timeout", shell.DefaultTimeout, "Stop the agent after `DURATION`, e.g. 90s or 30m.")
			session := NonEmpty(fs, "session", "Continue the conversation `ID`: the session_id of an earlier result.", "a session id")
			model := NonEmpty(fs, "model", modelUsage, "a model name")
			pass := repeated(fs, "env", "Pass the variable `NAME` from this environment to the agent.")
			write := fs.Bool("write", false, writeUsage)
			allow := repeated(fs, "allow-tool", allowToolUsage)
			report := fs.Bool("report", false, reportUsage)
			runDir := NonEmpty(fs, "run-dir", runDirUsage, "a directory")
			worktree := fs.Bool("worktree", false, worktreeUsage)
			return func(ctx context.Context, env *Env, args []string) (int, error) {
				prompt, dir, err := promptArgs(ctx, env, args, *cwd)
				if err != nil {
					return 0, err
				}
				dir, base, err := workspaceArgs(env, *cwd, dir, *runDir, *worktree)
				if err != nil {
					return 0, err
				}
				req := shell.Request{Report: *report, RunDir: base, Worktree: *worktree,
					Agent: *agent, Prompt: prompt, Dir: dir, Timeout: *timeout,
					Environ: env.Environ, Pass: *pass, Session: *session, Model: *model, Write: *write,
					AllowTools: *allow, Kill: env.Kill,
				}
				if *write || len(*allow) > 0 {
					// Once the agent has started: invalid input prints only its error.
					req.Started = func(int) error { warnGrants(env, *write, *allow); return nil }
				}
				res, err := shell.Submit(ctx, req)
				if err != nil {
					return 0, submitError(err)
				}
				return writeResult(env, res)
			}
		},
	}
}

// promptArgs takes the one prompt argument, read from stdin when it is "-",
// and makes cwd absolute (shell submit, task create).
func promptArgs(ctx context.Context, env *Env, args []string, cwd string) (prompt, dir string, err error) {
	if len(args) != 1 {
		return "", "", UsageError("invalid_input", "expected one prompt argument, or - to read it from stdin; got %d", len(args))
	}
	if prompt = args[0]; prompt == "-" {
		if prompt, err = readPrompt(ctx, env.Stdin); err != nil {
			return "", "", err
		}
	}
	if dir, err = filepath.Abs(cwd); err != nil {
		return "", "", Failure("internal", "resolve working directory: %v", err)
	}
	return prompt, dir, nil
}

// maxPrompt bounds a prompt read from stdin (P8): far above any agent's
// context window, so a larger one is a mistake, such as the wrong file piped
// in. It matches the bound on one output event.
const maxPrompt = 16 << 20

// readPrompt reads all of r, at most maxPrompt bytes, giving up as soon as ctx
// is done (P10). More is invalid input: reading stops one byte past the bound.
func readPrompt(ctx context.Context, r io.Reader) (string, error) {
	type read struct {
		b   []byte
		err error
	}
	ch := make(chan read, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(r, maxPrompt+1))
		ch <- read{b, err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			return "", Failure("stdin_failed", "read prompt from stdin: %v", res.err)
		}
		if len(res.b) > maxPrompt {
			return "", UsageError("invalid_input", "the prompt from stdin is over 16 MiB")
		}
		return string(res.b), nil
	case <-ctx.Done():
		return "", submitError(shell.ErrStopped)
	}
}

func submitError(err error) error {
	var invalid *shell.InvalidRequestError
	switch {
	case errors.As(err, &invalid):
		return UsageError("invalid_input", "%s", invalid.Reason)
	case errors.Is(err, shell.ErrStopped):
		return Failure("stopped", "%v", err)
	case errors.Is(err, shell.ErrAgentNotFound):
		return Failure("agent_not_found", "%v", err)
	default:
		return Failure("agent_start_failed", "%v", err)
	}
}

// modelUsage is the help of --model, for shell submit and task create.
const modelUsage = "Run the agent with `MODEL`, as its vendor names it (default: the vendor's default)."

// modelDetails documents --model, for shell submit and task create (#119).
const modelDetails = `
Model (--model): passed to claude and agy as --model MODEL and to codex
as -m MODEL, for a new conversation and a resumed one (agy models lists
agy's). aits keeps no list of
models: a name the vendor rejects is agent_failed. A name that starts with
"-" or has spaces or control characters is invalid_input.
`

// writeDetails documents --write, for shell submit and task create (#104).
const writeDetails = `
Write (--write): the agent edits files and runs commands without asking,
inside its vendor's sandbox; aits opens no network, and your own vendor
settings still apply. shell submit (once the agent starts) and task create
(once the task is stored) print on stderr, with --json too:
  ` + writeWarning + `

  claude  --permission-mode acceptEdits and a sandbox in --settings: file
          tools write in the working directory; commands write there and
          in Claude Code's temp directory.
  codex   -s workspace-write: commands write in the working directory, /tmp
          and $TMPDIR; .git stays read-only. Without --write codex gets
          -s read-only, a resumed session too.
  agy     --settings with agentMode accept-edits, toolPermission
          proceed-in-sandbox and the terminal sandbox on: workspace edits
          are approved, and commands run without asking inside the
          sandbox, which keeps their writes to the working directory and
          has no network; a command that needs to leave it is refused.
          Without --write agy gets --settings with the default agent mode
          and toolPermission request-review: edits and commands are
          refused and listed in denied_tools. These settings are for the
          run only and override yours, but your permissions.allow rules
          still apply.
A write anywhere else fails, such as a build cache under $HOME. A command the
sandbox stops is not in denied_tools: it looks like any failed command.
Claude Code leaves .claude/.cc-writes in the working directory.
`

// agyDetails documents how aits runs Antigravity CLI, for shell submit and
// task create (#176).
const agyDetails = `
Antigravity CLI (--agent agy): needs agy 1.5.20 or later (earlier ones
start a new conversation when --session names an unknown one). aits runs
  agy --input-format stream-json --output-format stream-json --settings JSON
with the prompt on stdin as one {"event":"user",...} line, never in argv,
and sets AGY_CLI_DISABLE_AUTO_UPDATE=true so a run does not update agy.
aits never passes --agent: since agy 1.5.17 a conversation run by a custom
agent (--agent, plugin agents and their subagents) draws quota at 4 times
the standard rate (google-antigravity/antigravity-cli#1890); put
instructions in AGENTS.md or GEMINI.md instead. A result status other than
SUCCESS, or a finished_reason, is agent_failed. When every action agy
tried was refused it may end with an empty answer: bad_agent_output, with
denied_tools saying why. Its transcripts cannot be
searched (aits session search --help). Parallel agy runs have been seen to
fail with an empty conversation id (bad_agent_output). agy runs a
workspace's .agents/hooks.json without asking (antigravity-cli#1400), so
run it only in repositories you trust.
`

// writeUsage is the help of --write, for shell submit and task create.
const writeUsage = "Let the agent edit files and run commands in its working directory without asking, inside its vendor's sandbox."

// runDirUsage and worktreeUsage are the --run-dir and --worktree flags of
// submit and task create (#137).
const (
	runDirUsage   = "Run the agent in a new directory BASE/ID of its own (ID: the task id), instead of --cwd; see --help."
	worktreeUsage = "Run the agent in a new detached git worktree of --cwd's repository, under --run-dir or $AITS_HOME/worktree."
)

// workspaceArgs checks --cwd, --run-dir and --worktree together and returns
// the request's Dir and RunDir (#137).
func workspaceArgs(env *Env, cwd, dir, runDir string, worktree bool) (string, string, error) {
	if runDir != "" && cwd != "" && !worktree {
		return "", "", UsageError("invalid_input", "--run-dir replaces --cwd; give one of them, or add --worktree to put a worktree of --cwd under --run-dir")
	}
	base, err := shell.RunBase(env.Environ, runDir, worktree)
	if err != nil {
		return "", "", taskError(err)
	}
	if base != "" && !worktree {
		dir = base
	}
	return dir, base, nil
}

// reportUsage is the --report flag of submit and task create (#157).
const reportUsage = "Ask the agent to end with a typed AITS-REPORT line, returned as report: state done, blocked or failed, summary, question."

// writeWarning is printed on stderr, in both output modes, by an invocation
// that gives --write (P9).
const writeWarning = "aits: warning: --write lets the agent edit files and run commands in its working directory without asking"

// allowToolDetails documents --allow-tool, for shell submit and task create
// (#121).
const allowToolDetails = `
Allowed tools (--allow-tool TOOL): the agent runs TOOL without asking, for
this invocation only; every other call that needs approval is still refused
and listed in denied_tools. TOOL is Claude Code's own syntax, such as Read,
"Bash(git diff:*)" or mcp__server__tool, passed as --allowedTools TOOL;
aits does not check that it exists. Without --write an allowed command runs
outside any sandbox, with the network; with --write it runs in the sandbox.
codex and agy take no list of allowed tools: --allow-tool with them is
invalid_input (agy reads its allow rules only from its settings file).
A TOOL that is empty, starts with "-", or has a comma or control characters
is invalid_input. Like --write it warns on stderr, once per tool:
  ` + allowToolWarning + `
`

// allowToolUsage is the help of --allow-tool, for shell submit and task create.
const allowToolUsage = "Let the agent run `TOOL` without asking (claude only), e.g. \"Bash(git diff:*)\"."

// allowToolWarning is printed on stderr, in both output modes, once per tool,
// by an invocation that gives --allow-tool (P9).
const allowToolWarning = "aits: warning: --allow-tool lets the agent run TOOL without asking"

// warnGrants prints the warning of each grant an invocation gives (P9).
func warnGrants(env *Env, write bool, tools []string) {
	if write {
		fmt.Fprintln(env.Stderr, writeWarning)
	}
	for _, tool := range tools {
		fmt.Fprintln(env.Stderr, strings.Replace(allowToolWarning, "TOOL", tool, 1))
	}
}

// writeRunNotes prints, in text mode, the run's session id, the calls the
// agent was refused and the background work that was stopped, if any, on
// stderr.
func writeRunNotes(env *Env, res shell.Result) {
	if res.SessionID != "" {
		fmt.Fprintf(env.Stderr, "session: %s\n", printable(res.SessionID))
	}
	for _, c := range res.DeniedCalls {
		fmt.Fprintf(env.Stderr, "denied: %s\n", printable(strings.TrimSpace(c.Tool+" "+c.Input)))
	}
	for _, task := range res.StoppedTasks {
		fmt.Fprintf(env.Stderr, "stopped: %s\n", printable(task))
	}
}

// writeResult prints a run that started and returns its exit code (P5). A
// result without a status, which would read as nothing happened, is refused
// (P6).
func writeResult(env *Env, res shell.Result) (int, error) {
	if res.Status == "" {
		return 0, Failure("internal", "the run ended without a status")
	}
	switch {
	case env.JSON:
		WriteJSON(env.Stdout, res)
	case res.Status == shell.StatusOK:
		fmt.Fprintln(env.Stdout, res.Answer)
	default:
		fmt.Fprintf(env.Stderr, "aits: %s: %s\n", res.Status, printable(res.Message))
	}
	if !env.JSON {
		writeRunNotes(env, res)
	}
	if res.Status == shell.StatusOK {
		return exitOK, nil
	}
	return exitFailure, nil
}
