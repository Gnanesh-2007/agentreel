# The same demo, on Claude

`agent.py` here is the coding agent from [../demo](../demo/README.md), written for the Anthropic
Messages API with the official `anthropic` Python package (streaming, tool use). Same task: a repo
with failing tests, tools `list_files`, `read_file`, `write_file`, `run_tests`.

## Offline check (free)

The scripted model answers the Anthropic endpoint too, so you can run the whole flow without a key:

```bat
set PATH=%TEMP%\abx-venv\Scripts;%PATH%
bin\fakellm.exe -addr 127.0.0.1:9914 -scenario examples\demo\scenario.json
```

In another window, from a folder holding a copy of `examples\demo\repo` and this `agent.py`:

```bat
set ANTHROPIC_BASE_URL=http://127.0.0.1:9914
set AGENT_MODEL=weak-model
agentreel run -- python agent.py
agentreel fork -from 4 -model strong-model -yes
```

## With a real Claude key

Install the SDK in a virtual environment, copy the demo repo and this agent into a scratch folder,
and set the key in that window yourself:

```bat
python -m venv %TEMP%\abx-venv
%TEMP%\abx-venv\Scripts\pip install anthropic pytest
set PATH=%TEMP%\abx-venv\Scripts;%PATH%
mkdir %TEMP%\claude-test
xcopy examples\demo\repo %TEMP%\claude-test /E /I /Y
copy examples\claude\agent.py %TEMP%\claude-test
cd /d %TEMP%\claude-test
set ANTHROPIC_API_KEY=your-key-here
set AGENT_MODEL=claude-haiku-5-5
agentreel run -max-cost 0.50 -- python agent.py
agentreel steps
agentreel fork -from 2 -yes
```

* `-max-cost 0.50` stops the agent at fifty cents of estimated spend. The built-in Claude prices
  are family-level guesses: check them against Anthropic's pricing page, or pass `-prices FILE`.
* Run `fork` in a window with **the same environment as the `run`** (same `AGENT_MODEL`, same
  variables). The model name is part of each request, so a different one stops the replay with
  "step 1 no longer matches the recording at $.model". That is the check working, not a bug.
* Verified once against the live API (Claude Haiku, 4 steps, about a cent): `run`, `steps` and
  `fork -from 2` all worked, with the first step replayed from the recording. One run is not a
  broad test; tell us if you hit a problem.
