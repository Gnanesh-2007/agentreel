"""The demo coding agent, on Claude: the official `anthropic` Python package, streaming, tool use.

Same task as examples/demo/agent.py (a repo with failing tests; tools list_files, read_file,
write_file, run_tests), written for the Anthropic Messages API.

    AGENT_MODEL          Claude model id (default: claude-haiku-5-5, a small, cheap model)
    ANTHROPIC_API_KEY    your key
    ANTHROPIC_BASE_URL   set automatically by `agentreel run`

Nothing here knows about agentreel: the SDK reads ANTHROPIC_BASE_URL by itself.
"""
import json
import os
import subprocess
import sys

import anthropic

MODEL = os.environ.get("AGENT_MODEL", "claude-haiku-5-5")
MAX_TURNS = 12
ROOT = os.getcwd()

client = anthropic.Anthropic(
    api_key=os.environ.get("ANTHROPIC_API_KEY", "sk-ant-demo-not-a-real-key"), max_retries=0, timeout=120,
)

TOOLS = [
    {"name": "list_files", "description": "List the files of the repository.",
     "input_schema": {"type": "object", "properties": {}}},
    {"name": "read_file", "description": "Read a text file.",
     "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]}},
    {"name": "write_file", "description": "Replace the content of a file.",
     "input_schema": {"type": "object", "properties": {"path": {"type": "string"}, "content": {"type": "string"}},
                      "required": ["path", "content"]}},
    {"name": "run_tests", "description": "Run the test suite and return its output.",
     "input_schema": {"type": "object", "properties": {}}},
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
    with client.messages.stream(
        model=MODEL, max_tokens=2048, system=SYSTEM, tools=TOOLS, messages=messages,
    ) as stream:
        final = stream.get_final_message()
    return final


def main():
    messages = [{"role": "user", "content": "The tests in this repo are failing. Fix the bug. Working directory: " + ROOT}]
    for turn in range(1, MAX_TURNS + 1):
        reply = ask_model(messages)
        text = " ".join(b.text for b in reply.content if b.type == "text").strip()
        uses = [b for b in reply.content if b.type == "tool_use"]
        shown = ", ".join(f"{u.name}({(u.input or {}).get('path', '')})" for u in uses)
        print(f"[step {turn}] {reply.model}: {text[:90]}{' -> ' + shown if shown else ''}", flush=True)

        # Send back exactly the blocks the API accepts as input (no extra response-only fields).
        blocks = []
        for b in reply.content:
            if b.type == "text":
                blocks.append({"type": "text", "text": b.text})
            elif b.type == "tool_use":
                blocks.append({"type": "tool_use", "id": b.id, "name": b.name, "input": b.input})
        messages.append({"role": "assistant", "content": blocks})
        if not uses:
            break
        results = [{"type": "tool_result", "tool_use_id": u.id, "content": run_tool(u.name, u.input or {})} for u in uses]
        messages.append({"role": "user", "content": results})

    # Do not trust what the model claimed: check.
    _, ok = run_tests()
    print("RESULT:", "tests PASS" if ok else "tests FAIL")
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
