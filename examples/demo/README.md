# The demo: rewind an agent to step 4

A small coding agent (`agent.py`, built on the official `openai` Python package, streaming tool
calls) is given a repo whose tests fail. It reads the code, writes a fix, runs the tests, and
announces success. The fix is subtly wrong (`//` instead of `/`), so its own final check fails.

With agentreel you can see what each step did, rewind to step 4, let a different model take
over, and replay steps 1-3 from the recording for free.

## Run it (offline, free)

```powershell
python -m venv $env:TEMP\abx-venv
& $env:TEMP\abx-venv\Scripts\pip install openai pytest
powershell -File examples\demo\demo.ps1           # add -Record to write docs\demo.cast and docs\demo.html
```

## What is real and what is scripted

| Real | Scripted |
|---|---|
| the agent and the OpenAI SDK (streaming, tool calls) | the model's answers |
| the recording proxy, snapshots, diffs, restore | `scenario.json`: `weak-model` fixes it wrongly, `strong-model` fixes it right |
| the file edits and the pytest runs | |
| fork, replay, compare, export | |

The scripted model (`cmd/fakellm`) answers from the request alone (model name + how many
assistant turns are in the conversation), so a replay, a fork and the original all see a
consistent model. It makes the demo repeatable and free. It is not evidence about how real
models behave.

## Try it with a real model (not verified by the author)

```powershell
$env:OPENAI_API_KEY = "<your key>"
$env:AGENT_MODEL = "gpt-4o-mini"
agentreel run -max-cost 1 -- python agent.py          # record
agentreel steps
agentreel fork -from 4 -model gpt-4o -yes             # rewind to step 4, switch model
```

Expect differences from the scripted run: a real model may fix the bug at once, or fail
differently. This costs real money (`-max-cost` stops the agent at the cap you set; the built-in
prices are approximate, check them or pass `-prices`). The demo repo's tests print timings and
the agent includes its working directory in the prompt; agentreel masks both when matching a
replay, but another agent may print other volatile text. If a replay stops with "no longer matches
the recording", add a regex for that text to `.agentreel/normalize.txt`.
