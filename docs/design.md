# agentreel — Phase 1 Design

Time-travel sandbox for AI agents: record a run, snapshot the disk at every step, fork from step N, replay 1..N-1 from cache, go live after.

**Stack:** Go, single static binary, no runtime deps. License: Apache-2.0 (decide before first commit).
**Phase 1 scope:** CLI only. `run`, `steps`, `diff`, `fork`, `export`, `import`. Web UI is Phase 2.

---

## 0. How a run works

```
agentreel run -- python agent.py
  1. start reverse proxy on 127.0.0.1:<port>
  2. take snapshot S0 of the workspace
  3. spawn the agent with OPENAI_BASE_URL / ANTHROPIC_BASE_URL / GEMINI base URL
     pointed at the proxy, plus AGENTREEL_RUN_ID
  4. proxy records every LLM turn; snapshotter records disk state at step boundaries
  5. on exit, write .agentreel/runs/<id>/
```

**Phase 1 uses a reverse proxy, not a MITM.** Agents are pointed at us through base-URL env vars, so there is no local CA and no TLS interception. Plain `HTTP_PROXY` capture of non-LLM calls is limited to http:// URLs. HTTPS MITM is a Phase 3 problem.

## 1. Step model

**One step = one LLM request/response + every tool call the agent runs before its next LLM request.**

- Step N opens when the Nth LLM request arrives and closes when the (N+1)th arrives, or the process exits.
- Events inside a step: `llm_request`, `llm_response` (with SSE chunks), `tool_call` and `tool_result` (observed from the next request's `tool_result` messages and from MCP/HTTP interception), `http_call`, `fs_diff`.
- **Snapshots:** `before(N)` = state at the moment request N arrives. `after(N)` = `before(N+1)`. We take one snapshot per boundary, not two.
- **Parallel work:** concurrent LLM requests (subagents, fan-out) get a `lane` id. Step numbering is per lane, and the UI shows lanes as parallel tracks. Phase 1 can fork only on lane 0. Other lanes are recorded, and replaying them works.
- **Tool calls the proxy can't see:** shell commands and in-process functions are not on the wire. We learn about them only from the `tool_result` blocks in the next request and from the filesystem diff. This is why Phase 1 can't block `rm -rf`. It can only show what it did. Command gating arrives with the MCP stdio wrapper and a subprocess shim (Phase 2).

## 2. Replay cache and fork semantics

**Core fact:** agent state lives in the agent's process. To fork at step 14 we re-run the agent from the start, answering steps 1–13 from the cassette, then go live.

**Cache key** for an LLM request:

```
key = sha256( provider, endpoint,
              normalize(body) )
normalize(body):
  - keep: model, messages (role, content, tool_calls, tool_call_id), tools, system,
          temperature/top_p/max_tokens etc.
  - drop: stream, stream_options, user, metadata, request ids
  - scrub: ISO timestamps, UUIDs, epoch-ms numbers, absolute workspace path -> <WS>
           (regexes configurable in .agentreel/normalize.toml)
```

**Lookup:** `(lane, turn_index)` first, then verify `key`. This tolerates reordering of unrelated lanes and keeps step numbers stable.

**On key mismatch before the fork point** (agent code is non-deterministic or was edited): policy `--on-diverge`:
- `fail` (default in CI): stop and print a normalized diff of the two requests.
- `live`: switch to live from that step and label the timeline "diverged at step K".

**Fork at N:**
1. Create branch `run-B` with `parent=run-A, fork_step=N`.
2. Restore the workspace to `S0` and re-run the agent. Steps 1..N-1 are served from the cassette. Tool calls inside the agent re-execute for real against the disk.
3. At the start of step N, hash the workspace and compare it to `before(N)`. If it differs (non-deterministic tools, external side effects), restore `before(N)` exactly and record `drift: true` with the file list.
4. Apply the user's override to request N (edited prompt, swapped model, or injected error), then run live from there.
5. SSE replay: store raw chunks with inter-chunk timing. Replay emits them back-to-back by default (`0ms`) and with original timing under `--realtime`.

**Non-LLM HTTP calls:** cached by `(method, url, normalized body hash)` and replayed in the same order. Unmatched calls during replay are blocked by default (`--allow-live-http` to override). This is what prevents re-sending a real email while replaying.

**Honest limit:** we can restore disk, but not the outside world. Real writes made to external services during recorded steps are not undone. Fork replays them from cache and never repeats them, but a live branch can repeat new ones.

## 3. Snapshot store

Git-style content-addressed store in `.agentreel/objects/`.

- **Blob:** `objects/ab/cdef…` = gzip(file bytes) (M2 uses gzip from the Go stdlib to stay dependency-free; zstd is a later swap), keyed by SHA-256 of the raw bytes. Deduplicated across all snapshots and runs.
- **Tree manifest:** one sorted JSON/CBOR list per snapshot, `path -> {sha256, mode, size}`. Snapshot id = SHA-256 of the manifest.
- **What is included:** the workspace root, minus `.git/`, `.agentreel/`, anything matched by `.gitignore` and `.agentreelignore`, and files over `--max-file-size` (default 25 MB; skipped files are listed in the manifest as `omitted`).
- **Speed:** keep an `(path, size, mtime) -> sha256` cache so unchanged files aren't re-hashed. Hash with a worker pool. No copy-on-write filesystem required, so it behaves the same on Windows, macOS and Linux.
- **Diff:** manifest-to-manifest, then a unified text diff for text blobs.
- **Restore:** write changed files, delete files not in the manifest (within the included set), restore modes. Never touch ignored paths.
- **GC:** `agentreel gc` removes blobs not referenced by any kept run.

## 4. `.agenttrace` bundle

A single zstd-compressed tar with a stable layout:

```
manifest.json     format_version, agentreel_version, run id, parent/fork_step, created,
                  command, env allowlist, models, totals (tokens, cost), redaction report
events.jsonl      ordered events from section 1 (references blobs by hash)
cassette/         llm and http request/response pairs (SSE chunks included)
snapshots/        manifests for S0 and every step boundary
objects/          only the blobs those manifests reference
```

- **Self-contained:** `agentreel import x.agenttrace` and `agentreel fork x.agenttrace --from 14` work on a machine that has never seen the run.
- **Never recorded:** `Authorization`, `x-api-key`, and cookie headers are dropped at capture time, not at export. The export step also runs the secret scanner over bodies and file blobs. Findings are redacted, listed in `manifest.json`, and block export unless `--allow-redacted` is passed.
- **Versioned:** unknown `format_version` major = refuse. Minor = read and warn.

## 5. Firewall (Phase 1 subset)

Both rules run in the proxy before a request goes upstream:

- **Spend cap:** `--max-cost 2.00`. Cost = response `usage` × a bundled price table (`prices.json`, overridable). The cap is checked after each response, so it can overshoot by at most one in-flight call. On breach the proxy returns an error to the agent and kills the process tree.
- **Secret-leak block:** scans outbound request bodies and URLs for (a) contents of `.env`-style files in the workspace and (b) a regex set (API keys, private keys, JWTs). A hit is blocked with HTTP 403 and recorded. Matching the workspace's own `.env` values beats generic regexes, because it has a far lower false-positive rate.

Deferred to Phase 2: approval prompts for `rm -rf`, `git push --force` and SQL writes (needs the MCP wrapper and a subprocess shim).

## 6. CLI surface

```
agentreel run [--max-cost N] [--ignore ...] -- <cmd...>
agentreel steps [run]                       # table: step, model, tokens, cost, files changed
agentreel diff <run> <step> | <runA> <runB> # file diff for a step, or timeline diff
agentreel fork <run> --from N [--model M] [--edit-prompt FILE] [--inject-error STEP:MSG]
agentreel export <run> -o x.agenttrace | agentreel import x.agenttrace
agentreel gc
```

## 7. Milestones

| # | Deliverable | Done when |
|---|---|---|
| M1 | Reverse proxy + recorder for OpenAI-compatible and Anthropic APIs, including SSE | A scripted agent run is fully captured and `steps` prints it |
| M2 | Snapshot store, per-step diff, restore | `diff 3` and restore to step 3 are byte-exact in tests |
| M3 | Replay cache + `fork`, drift detection | Fork at step 4 of the test agent: steps 1–3 cost $0 and run in under 100 ms |
| M4 | Spend cap + secret blocker | Test agent that leaks `.env` is blocked, and a looping one is killed |
| M5 | `.agenttrace` export/import | Bundle forks correctly on a clean machine |
| M6 | Real demo agent (Python SDK coding loop, fails at step 5, fixed by fork at 4) | Demo recorded as a GIF |

**Testing strategy:** a fake LLM server (scripted responses, including SSE) makes everything above testable offline. The tiny deterministic agent (5–6 steps) is the regression suite. The real-agent demo is a manual M6 check.

## 8. Risks and open questions

1. **Drift** during replay (non-deterministic tools, clocks, network) is handled by detect-and-restore. We need real-agent tests to see how often it fires.
2. **Provider coverage:** each provider's SSE format and `usage` shape differ. Start with OpenAI chat/responses and Anthropic messages. Gemini and Ollama come after M3.
3. **SDKs that ignore base-URL env vars**, or agents with hard-coded endpoints, are not captured in Phase 1. We detect "zero LLM calls observed" and say so.
4. **Windows process-tree kill and path normalization** (`\` vs `/` in manifests and cache keys) need tests from day one.
5. **Name and license:** confirm `agentreel` is free as a repo and binary name, and pick the license.

---

## M3 implementation notes (as built)

- **Fork is in place.** `agentreel fork -from N -yes` restores the run's workspace to its starting snapshot, so it overwrites the working directory. The current state is saved as a snapshot first and the undo command is printed. Without `-yes` it only prints the plan.
- **Replay re-executes the agent's own tools.** Only LLM responses come from the cassette. Shell commands and file writes the agent performs itself run again for real, against real disk and network. Replay is therefore only as safe as the agent's tools are repeatable. Drift is caught at step N by comparing snapshot ids and restoring the recorded disk state.
- **Overrides.** `-model` and `-system` apply to step N and every live step after it. `-edit-prompt` and `-inject-error` apply to step N only, because the agent's in-memory history is not changed and later requests carry the original text again.
- **Matching.** Lookup is by (lane 0, step number), then the normalized request hash must match. Normalization drops `stream`, `stream_options`, `user`, `metadata`, `store`, and masks UUIDs, ISO timestamps, epoch-ms values and the workspace path. Extra regexes go in `.agentreel/normalize.txt`.
- **Only lane 0 is replayed.** Overlapping calls (other lanes) always go live.
- **Not yet covered:** non-LLM HTTP calls are not recorded or replayed (planned for M4/M5 with the firewall), and `--inject-error` only rewrites tool results that appear in the step N request.

---

## M4 implementation notes (as built)

- **Spend cap (`-max-cost USD`).** Cost is computed per finished call from the provider's usage block and a price table (`internal/pricing/prices.json`, approximate, overridable with `-prices FILE`). The cap trips when the running total reaches the limit. The call that crosses it is still answered, then the agent's process tree is killed (`taskkill /T /F` on Windows, process-group SIGKILL elsewhere) and the proxy refuses every further LLM request with HTTP 402. Overshoot is therefore at most the calls in flight when it trips. Exit code 4.
- **The cap can't be dodged by naming.** A model with no price entry is charged a conservative fallback (and flagged "fallback price"), and a price table without a fallback is rejected. A stream with no usage block (OpenAI without `include_usage`) is estimated at about 4 characters per token and flagged "tokens estimated". Replayed steps cost $0.
- **Secret firewall (`-secrets block|warn|off`, default block).** Before a request goes upstream the decoded JSON strings and the URL are scanned for (a) secret-looking values from `.env` / `.env.*` in the workspace (templates like `.env.example` are skipped; plain config like `PORT=8080` is not guarded; values are also matched URL-encoded and base64) and (b) known formats (AWS, GitHub, Anthropic, OpenAI, Slack, Stripe, Google, JWT, private-key headers). Headers are not scanned, since the agent's own API key travels there. A hit in block mode returns 403 and never reaches the upstream. Findings show a variable name or pattern and a masked prefix, never the value.
- **Recordings never contain detected secrets.** In every mode the recorded request is redacted (`[REDACTED:NAME]`) before it is written, and fork replay applies the same redaction to the live request before matching.
- **Snapshots exclude secrets by default.** `.env`, `.env.*` (except templates), `*.pem`, `id_rsa` and `id_ed25519` are not stored, so a snapshot or a future `.agenttrace` bundle can't carry them. Re-include with `!.env` in `.agentreelignore`. Found when the demo showed a plaintext `.env` inside an object blob.
- **Known gaps.** Only LLM requests are scanned (non-LLM HTTP is still not proxied); recorded *responses* are not redacted, so a model that echoes a secret back would store it; command approval (`rm -rf`, SQL writes) is still open and needs the MCP wrapper.

---

## M5 implementation notes (as built)

- **Format.** `.agenttrace` is a gzip-compressed tar (gzip, not zstd, to stay dependency-free). `manifest.json` is always the first entry so `agentreel inspect` can read it without unpacking. Then `cassette/NNNN.json`, `events.jsonl`, `meta.json`, `objects/ab/cdef...` (file contents, already compressed in the store, copied as they are) and `snapshots/<sha256>.json`. Entries are written in sorted order, so exporting the same run twice gives identical bytes apart from the manifest's export time.
- **Self-contained.** A bundle holds every snapshot manifest and file content the run refers to. `agentreel fork FILE.agenttrace -from N -workspace DIR` imports it on the fly and forks. Any command that takes a run id also takes a `.agenttrace` path.
- **Secrets.** Export scans cassette requests and responses (including a stream's whole text, so a secret split across chunks is still found), the command line, and the text of every stored file. Any finding blocks the export (exit 5, nothing written, findings listed with masked values). `-allow-redacted` replaces secrets in messages with `[REDACTED:...]` and leaves out files that contain them, listing both in the manifest. Imported runs mark those files as withheld: restore skips them and says so instead of failing. The detector also uses the recorded workspace's `.env` values.
- **Portability.** Machine paths are removed from `meta.json`, and absolute command arguments inside the workspace become relative. Recorded prompts still contain the original machine's workspace path, so import keeps it (`origin_workspace`) and fork normalizes the recorded side with the old path and the live side with the new one. That is why replay matches on another machine.
- **Import is hostile-input safe.** Only five entry shapes are accepted, matched by strict patterns, and entry names are never used as file paths. Symlinks, duplicates, unknown entries, a non-first manifest, newer format versions, bad run ids, snapshot paths that escape the workspace, tampered snapshots (id must equal the content hash), corrupt or swapped file contents (hash checked after decompression), missing contents and missing cassette files are all rejected. Sizes are capped. The run only appears (atomic rename) after everything validated, and a failed import leaves nothing in `runs/`.
- **Fork safety for foreign bundles.** With `-workspace` or an imported run, fork refuses to delete files the recording does not have unless `-force` is given, so you can't wipe a real directory by accident.
- **Known gaps.** The command's executable is not made portable (an absolute `C:\Python\python.exe` is noted in the manifest, not rewritten). Forking a fork of an imported run mixes two workspace paths in its replayed prompts. There is no signature, so a bundle proves nothing about who made it.

---

## M6 implementation notes (as built)

- **A real SDK agent now runs through the proxy.** `examples/demo/agent.py` uses the official `openai` package with streaming tool calls. The proxy recorded and replayed its streams, the SDK reassembled the replayed tool calls correctly, and no code change was needed in the agent: the SDK honours `OPENAI_BASE_URL`.
- **The model is scripted, everything else is real.** `fakellm -scenario FILE` answers the OpenAI chat endpoint per model name and per turn (turn = number of assistant messages in the request + 1). Because the answer depends only on the request, original, replay and fork all see a consistent model, and it can stream tool calls the way real APIs do (id and name first, JSON arguments in pieces, a final usage chunk with no choices).
- **Volatile tool output is masked by default.** The demo's pytest output carries a duration ("3 failed, 1 passed in 0.03s") that differs on every run, which broke replay at step 5. The built-in normalizer now masks `in 0.03s`-style durations, `0.014s`, and 8+ digit hex addresses. This is the kind of drift the design doc warned about; other agents will print other volatile text, which `.agentreel/normalize.txt` is for.
- **Tool calls show in `compare`** as `[tool_name]` next to the reply text, and the agent prints the model the API reports, so a fork's live steps show the swapped model.
- **Recording.** `demo.ps1 -Record` runs the real commands and writes `docs/demo.cast` (asciicast v2) and a self-contained `docs/demo.html` player. Convert the cast to a GIF with `agg`, or screen-record the HTML.
- **Not verified:** a run against a live OpenAI or Anthropic API, the `/v1/responses` streaming format, and a real model's behaviour in this scenario.
