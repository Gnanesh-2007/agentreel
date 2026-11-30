"""A small coding agent built on the real OpenAI Python SDK.

It gets a failing repo, and loops: ask the model what to do, run the tool calls it asks for
(list_files, read_file, write_file, run_tests), send the results back. Streaming is on, like
most real agents.

Nothing here knows about agentreel. `agentreel run -- python agent.py` points OPENAI_BASE_URL at
its proxy, and the SDK picks that up by itself.

    AGENT_MODEL   model name to use (default: weak-model)
    OPENAI_API_KEY, OPENAI_BASE_URL   as for any OpenAI client
"""
import json
import os
import subprocess
import sys

from openai import OpenAI

MODEL = os.environ.get("AGENT_MODEL", "weak-model")
MAX_TURNS = 12
ROOT = os.getcwd()

client = OpenAI(api_key=os.environ.get("OPENAI_API_KEY", "sk-demo-not-a-real-key"), max_retries=0, timeout=120)

TOOLS = [
    {"type": "function", "function": {
        "name": "list_files", "description": "List the files of the repository.",
        "parameters": {"type": "object", "properties": {}}}},
    {"type": "function", "function": {
        "name": "read_file", "description": "Read a text file.",
        "parameters": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]}}},
    {"type": "function", "function": {
        "name": "write_file", "description": "Replace the content of a file.",
        "parameters": {"type": "object", "properties": {"path": {"type": "string"}, "content": {"type": "string"}},
                       "required": ["path", "content"]}}},
    {"type": "function", "function": {
        "name": "run_tests", "description": "Run the test suite and return its output.",
        "parameters": {"type": "object", "properties": {}}}},
]

SYSTEM = "You are a careful coding agent. Use the tools to fix the failing tests. Change the code, not the tests."


def safe_path(rel):
    path = os.path.abspath(os.path.join(ROOT, rel))
    if os.path.commonpath([path, ROOT]) != ROOT:
        raise ValueError("path is outside the repository")
    return path


def run_tests():
    proc = subprocess.run(
        [sys.executable, "-m", "pytest", "-q", "--tb=short", "-p", "no:cacheprovider"],
        capture_output=True, text=True, timeout=120, cwd=ROOT,
    )
    return (proc.stdout + proc.stderr)[-4000:], proc.returncode == 0


def run_tool(name, args):
    try:
        if name == "list_files":
            files = []
            for base, dirs, names in os.walk(ROOT):
                dirs[:] = [d for d in dirs if d not in (".git", "__pycache__", ".pytest_cache", ".agentreel", ".venv")]
                files += [os.path.relpath(os.path.join(base, n), ROOT).replace("\\", "/") for n in names]
            return "\n".join(sorted(files))
        if name == "read_file":
            with open(safe_path(args["path"]), encoding="utf-8") as f:
                return f.read()
        if name == "write_file":
            with open(safe_path(args["path"]), "w", encoding="utf-8", newline="\n") as f:
                f.write(args["content"])
            return f"wrote {len(args['content'])} bytes to {args['path']}"
        if name == "run_tests":
            return run_tests()[0]
        return f"unknown tool {name}"
    except Exception as e:  # tool errors go back to the model, as they would in a real agent
        return f"error: {e}"


def ask_model(messages):
    stream = client.chat.completions.create(
        model=MODEL, messages=messages, tools=TOOLS, stream=True, stream_options={"include_usage": True},
    )
    text, calls, model = "", {}, MODEL
    for chunk in stream:
        model = chunk.model or model  # the model that actually answered, as the API reports it
        if not chunk.choices:
            continue
        delta = chunk.choices[0].delta
        if delta.content:
            text += delta.content
        for tc in delta.tool_calls or []:
            c = calls.setdefault(tc.index, {"id": "", "name": "", "args": ""})
            c["id"] = tc.id or c["id"]
            if tc.function:
                c["name"] += tc.function.name or ""
                c["args"] += tc.function.arguments or ""
    return text.strip(), [calls[i] for i in sorted(calls)], model


def main():
    messages = [
        {"role": "system", "content": SYSTEM},
        {"role": "user", "content": "The tests in this repo are failing. Fix the bug. Working directory: " + ROOT},
    ]
    for turn in range(1, MAX_TURNS + 1):
        text, calls, model = ask_model(messages)
        shown = ", ".join(f"{c['name']}({json.loads(c['args'] or '{}').get('path', '')})" for c in calls)
        print(f"[step {turn}] {model}: {text[:90]}{' -> ' + shown if shown else ''}", flush=True)

        msg = {"role": "assistant", "content": text or None}
        if calls:
            msg["tool_calls"] = [{"id": c["id"], "type": "function",
                                  "function": {"name": c["name"], "arguments": c["args"]}} for c in calls]
        messages.append(msg)
        if not calls:
            break
        for c in calls:
            result = run_tool(c["name"], json.loads(c["args"] or "{}"))
            messages.append({"role": "tool", "tool_call_id": c["id"], "content": result})

    # Do not trust what the model claimed: check.
    _, ok = run_tests()
    print("RESULT:", "tests PASS" if ok else "tests FAIL")
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
