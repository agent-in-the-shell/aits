# aits

**Website: [agent-in-the-shell.github.io/aits](https://agent-in-the-shell.github.io/aits/)**
· [CLI reference](https://agent-in-the-shell.github.io/aits/cli.html)
· [Principles](https://agent-in-the-shell.github.io/aits/principles.html)

Run coding agents from the command line: dispatch work to vendor agent CLIs,
queue and follow up on it, search past agent sessions, and run the commands
a scheduler starts — one Go binary, built for AI agents to call.

> **Status:** pre-release. `aits shell submit` (Claude Code, Codex and Antigravity CLI, with
> `--session` to continue), `aits session search`, `aits task` and `aits job`
> work.

## Install

    go install github.com/agent-in-the-shell/aits/cmd/aits@latest

Check which build is installed:

    aits version

prints the version Go recorded at build time, such as
`v0.0.0-20261015142825-3556be1bc9f6`, which ends in the commit.

## Usage

    aits shell submit --agent claude --cwd ~/src/proj --json "Summarize what this repo does"

prints

    {"status":"ok","agent":"claude","session_id":"…","answer":"…","exit_code":0,"duration_ms":12345}

`--agent codex` runs Codex CLI the same way; Codex only runs inside a git
repository. `--agent agy` runs Google's Antigravity CLI (1.5.20 or later);
aits never selects an agy custom agent, which draws quota at 4 times the
standard rate, and cannot search agy's conversations (see
`aits shell submit --help`). To continue a conversation, pass its `session_id` back:

    aits shell submit --agent claude --cwd ~/src/proj --session <session_id> --json "Now fix the first issue"

Find an earlier conversation and its id:

    aits session search --json "process group timeout"

Queue work for agents and collect it later:

    id=$(aits task create --agent claude --cwd ~/src/proj "Review internal/session for bugs")
    next=$(aits task create --after "$id" "Fix the first bug you found")  # same session, once $id is done
    aits task work            # in one or more terminals; one task per call
    aits task wait "$id" --json    # blocks until $id is done or failed

To run tasks on a schedule, let cron or launchd start `aits task create` and
`aits task work`; `aits task --help` shows how.

The full reference is [docs/cli.md](docs/cli.md).

`aits-gw`, a second binary from this repository, records events for agents
and scripts; it is installed separately and needs none of `aits`. Its
reference is [docs/gw-cli.md](docs/gw-cli.md), and
[docs/gw-launchd.md](docs/gw-launchd.md) runs it under launchd.

## Agent skill

[skills/aits/SKILL.md](skills/aits/SKILL.md) teaches a coding agent when and
how to call aits. Install it where your agent loads skills, for Claude Code:

    git clone https://github.com/agent-in-the-shell/aits
    mkdir -p ~/.claude/skills && cp -R aits/skills/aits ~/.claude/skills/

Update it with the binary: each change to the CLI updates the skill in the
same commit.

## Planned command groups

| Group | Job |
| --- | --- |
| `aits shell` | Run a prompt through a vendor agent CLI (Claude Code, Codex, Antigravity CLI) and return the result and session id |
| `aits task` | A local work queue: create tasks, run them through `shell`, and follow up on the same session (available) |
| `aits job` | Run a scheduled command for cron or launchd: timeout, lock, bounded log, run record, deduplicated alerts through a hook (available) |
| `aits session` | Full-text search over vendor transcripts; get back a resumable session id (available) |
| `aits model` | OpenAI-compatible LLM gateway with routing and fallback |

## What aits is, and is not

aits is a toolbox an agent calls from a shell: one command per action, a
`--json` result, run locally in the foreground. It is not a platform: it
does not host services other commands depend on, or bundle adapters for
third-party chat platforms; where such a service exists, aits is its client. See
[P15](docs/principles.md#p15--a-toolbox-for-agents-not-a-platform).

## Design

- [Principles](docs/principles.md) — the rules every change follows, each with
  the failure it prevents and the check that enforces it.
- [Contributing](CONTRIBUTING.md) — issue first, one pull request per issue.

## License

MIT — see [LICENSE](LICENSE).
