# agentreel

**Rewind an AI agent to the step where it went wrong, change something, and replay the rest.**

An agent runs 35 tool calls, edits a dozen files, and breaks on step 29. Trace viewers show you the
dead log afterwards. agentreel sits between your agent and its LLM provider and records every call
together with the state of your working directory at every step. You can then look at what each step
changed, restore the disk to any step, and **fork from step N**: steps before N are answered from the
recording (no API calls, no cost), step N and everything after run live, with a different model,
system prompt, edited prompt or an injected tool error. Then compare the two timelines.

It needs no code changes in your agent. It works by pointing `OPENAI_BASE_URL` /
`ANTHROPIC_BASE_URL` at a local proxy for the duration of one command.

> **Status: early.** Tested end to end against a scripted model, and once against the live
> Anthropic API (Claude, streaming with parallel tool calls: record, replay and fork). It has **not**
> yet been run against the live OpenAI API. See [what is and isn't verified](#status-and-limits)
> before you rely on it.

**[Watch the demo](https://gnanesh-2007.github.io/agentreel/demo.html)**: a recorded run where the
agent fails at step 4, then a fork with a stronger model, with both timelines compared. Re-create it with
`powershell -File examples/demo/demo.ps1 -Record`; see [examples/demo](examples/demo/README.md).

## Install

**Download a ready-made binary** (no Go needed): open the
[latest release](https://github.com/Gnanesh-2007/agentreel/releases/latest) and download the file
for your system:

| System | File |
|---|---|
| Windows (most PCs) | `agentreel_<version>_windows_amd64.zip` |
| Mac with Apple silicon (M1 and later) | `agentreel_<version>_darwin_arm64.tar.gz` |
| Mac with an Intel chip | `agentreel_<version>_darwin_amd64.tar.gz` |
| Linux | `agentreel_<version>_linux_amd64.tar.gz` (or `_arm64`) |

Unzip it and put `agentreel` (`agentreel.exe` on Windows) in a folder that is on your PATH, or run it
by its full path. Check it works:

```sh
agentreel version
```

Checksums are in `SHA256SUMS.txt` on the release page. The Windows build is not code-signed, so
Windows SmartScreen may warn that the publisher is unknown: choose "More info" and "Run anyway" if
you trust the download. If you'd rather not, build it yourself below.

**Or build from source** (Go 1.24 or newer):

```sh
git clone https://github.com/Gnanesh-2007/agentreel && cd agentreel
go build -o bin/ ./cmd/...        # bin/agentreel and bin/fakellm
```

Both are a single static binary with no runtime dependencies. You can also run
`go install github.com/Gnanesh-2007/agentreel/cmd/agentreel@latest`.

## Quick start: the five commands

**The one habit:** put `agentreel run --` in front of whatever you normally type to start your agent.
The other commands look at the recording afterward. Say your agent starts with `python my_agent.py`
and it fails partway through:

```sh
# 1. Run it through agentreel. This records every step.
agentreel run -- python my_agent.py

# 2. See what happened, one row per AI call, with cost and files changed.
agentreel steps

# 3. See what one step did to your files (step 5 here).
agentreel diff 5

# 4. Rewind to step 5 and try again with another model.
#    Steps 1-4 replay from the recording: instant and free. Step 5 onward runs live.
agentreel fork -from 5 -model some-other-model -yes

# 5. Compare the two attempts (fork prints this exact line for you to copy).
agentreel compare <first-run-id> <second-run-id>
```

Handy extras:

| You want to... | Command |
|---|---|
| Stop the agent if it spends more than $1 | add `-max-cost 1` to command 1 |
| Undo the agent's file changes, back to before step 5 | `agentreel restore 5 -yes` |
| Share a failure as one file | `agentreel export -o bug.agenttrace` |
| Replay someone's shared file | `agentreel fork bug.agenttrace -from 5 -workspace C:\some\empty\folder -yes` |
| List your recorded runs | `agentreel runs` |
| See every command and option | `agentreel help` |

Never used it? Try the tiny two-question agent in [`examples/hello`](examples/hello/hello.py): run it
plain (`python hello.py`), then through agentreel (`agentreel run -- python hello.py`), then
`agentreel steps` and `agentreel fork -from 2 -yes`. It needs `pip install anthropic` and an
`ANTHROPIC_API_KEY` in your environment; the fork replays question 1 for free.

> Heads-up: before replaying, `fork` puts the folder back to how it was when the run started, so files
> you added since then (for example a notes file) are removed. It saves your current state first and
> prints the command to undo it.

## More examples

```sh
# 1. record: run your agent through agentreel
agentreel run -max-cost 2 -- python my_agent.py

# 2. look at what happened
agentreel steps                 # one row per LLM call: model, tokens, cost, files changed
agentreel diff 14               # exactly what step 14 changed on disk
agentreel restore 14 -yes       # put the workspace back to the state before step 14

# 3. fork: replay steps 1-13 for free, go live at step 14
agentreel fork -from 14 -model some-other-model -yes
agentreel compare <original-run> <fork-run>

# 4. share the failing run as one file
agentreel export -o bug.agenttrace
agentreel fork bug.agenttrace -from 14 -workspace ./empty-dir -yes     # on another machine
```

Everything is stored in `./.agentreel`. Commands that take a run id also take `latest` (the default)
or a `.agenttrace` file.

### Commands

| Command | What it does |
|---|---|
| `run [flags] -- cmd...` | Run a command with its LLM calls recorded and the workspace snapshotted at every step |
| `steps [run]` | One row per call: model, tokens, estimated cost, files changed, notes |
| `diff [run] N` | Unified diff of what step N changed (`-stat` for file names only) |
| `restore [run] N` | Restore the workspace to before step N (`-after` for after). Dry run unless `-yes`. Saves your current state first |
| `fork [run] -from N` | Replay before N from the recording, go live at N. Dry run unless `-yes` |
| `compare A B` | Both timelines side by side, token and cost totals, final file differences |
| `export` / `import` / `inspect` | One-file `.agenttrace` bundles |
| `runs` | List runs |

`agentreel help` lists every flag.

### Fork overrides

| Flag | Applies to |
|---|---|
| `-model M` | step N and after |
| `-system FILE` | step N and after (replaces the system prompt) |
| `-edit-prompt FILE` | step N only (replaces the text of the last message) |
| `-inject-error MSG` | step N only (replaces the last tool result with an error) |

Step-N-only overrides change what the model is shown, not the agent's own history, so later requests
carry the original text again.

### Guardrails

* **Spend cap** `-max-cost USD`: when estimated spend reaches the cap, the agent's whole process
  tree is killed and every further LLM request is refused (exit code 4). Cost is computed from
  token usage and a price table. **The built-in prices are approximate and written from memory;
  check them or pass `-prices FILE`.** Unknown models are charged a conservative fallback price, and
  streams that report no usage are estimated, so the cap cannot be dodged by an unknown model name.
  A call can overshoot by the calls in flight when the cap trips.
* **Secret firewall** `-secrets block|warn|off` (default `block`): before a request goes upstream,
  its text and URL are scanned for secret-looking values from your `.env` files (also URL-encoded and
  base64) and for known key formats (AWS, GitHub, Anthropic, OpenAI, Slack, Stripe, Google, JWTs,
  private keys). A hit returns HTTP 403 and never reaches the provider. Request headers are not
  scanned. Recordings never contain detected secrets, whatever the mode.
* **Snapshots never store secrets**: `.env`, `*.pem`, `id_rsa` and friends are skipped, so snapshots
  and bundles cannot carry them. `.gitignore` and `.agentreelignore` are respected.

## How it works

* A local reverse proxy records each LLM request and response, including server-sent streams
  chunk by chunk, so a replay is byte-identical.
* A content-addressed store (SHA-256, deduplicated) snapshots your workspace before each step.
* A **fork** restores the starting disk state and re-runs your command. Requests for steps before N
  are matched against the recording (after masking timestamps, UUIDs, test durations and the
  workspace path) and answered from it; step N is sent live with your overrides.
* `.agenttrace` bundles are a gzip'd tar with the recording, snapshots and file contents. Import
  treats them as untrusted input.

Details and the reasoning behind each decision: [docs/design.md](docs/design.md).

## Status and limits

Verified: unit and integration tests (`go test -race ./...`), an end-to-end run with a real
OpenAI-SDK agent against a scripted model, on Windows and on Linux (Ubuntu under WSL, including the
spend-cap kill of a whole process tree), and one run of the Claude demo agent against the live
Anthropic Messages API (4 streamed steps with parallel tool calls, then a fork that replayed the
recorded first step and went live from the second). CI runs on Linux, macOS and Windows.

**Not verified**

* A run against the live OpenAI API (the `/v1/responses` stream format in particular). The Anthropic
  check was a single small run, not a broad test of real model behaviour.
* macOS (it compiles and CI runs it, but nobody has used it there), and Ctrl+C forwarding on Unix.
* Agents that ignore the base-URL environment variables or hard-code an endpoint are not captured;
  `run` tells you when it saw no LLM calls.

**Know before you use it**

* **Fork re-runs your agent's own tools for real.** Only LLM responses come from the recording. If
  your agent's shell commands or API calls have side effects, they happen again during replay.
* Fork **overwrites the workspace** (it resets it to the run's starting state first). It saves your
  current state as a snapshot and prints the undo command, and needs `-yes`. Forking a bundle from
  elsewhere refuses to delete files that are not in the recording unless you pass `-force`.
* Replay needs the agent to be deterministic given the recorded responses. Volatile text in tool
  output that agentreel doesn't know about will stop a replay with "no longer matches the recording";
  add a regex for it to `.agentreel/normalize.txt` (one per line), or use `-on-diverge live`.
  Run `fork` with the same environment as the original `run`: the model name and other settings
  your agent sends are part of each request, so changing them is reported as a divergence.
* Only LLM traffic is proxied: other HTTP calls are not recorded, replayed or scanned, and
  commands like `rm -rf` are not intercepted. Recorded *responses* are not redacted, so a model that
  echoes a secret would store it. Exports scan for this and refuse unless `-allow-redacted`.
* Bundles include your prompts and replies and may contain paths from your machine. Review before
  sharing publicly. Bundles are not signed.
* Only one lane (the main sequence of calls) can be forked; overlapping calls are recorded but
  always run live in a fork.

## Develop

```sh
go vet ./... && go test -race ./...
```

`cmd/fakellm` is a scripted, offline stand-in for the OpenAI and Anthropic APIs, used by the tests
and the demo. See `internal/` for the packages: `proxy`, `snapshot`, `replay`, `override`,
`firewall`, `pricing`, `bundle`, `runstore`, `provider`.

## License

MIT, see [LICENSE](LICENSE).
