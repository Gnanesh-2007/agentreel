"""A tiny stdlib-only agent for trying agentreel.

Each step asks the (fake or real) LLM what to do, then writes the answer to notes.txt.
Run it through agentreel so OPENAI_BASE_URL points at the recording proxy:

    agentreel run -- python examples/tiny_agent.py
"""
import json
import os
import urllib.request

BASE = os.environ.get("OPENAI_BASE_URL", "https://api.openai.com/v1")
KEY = os.environ.get("OPENAI_API_KEY", "sk-demo-not-real")
MODEL = os.environ.get("AGENT_MODEL", "gpt-demo")


def chat(messages, stream):
    body = json.dumps({"model": MODEL, "messages": messages, "stream": stream}).encode()
    req = urllib.request.Request(
        BASE + "/chat/completions", data=body,
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + KEY},
    )
    with urllib.request.urlopen(req) as resp:
        if not stream:
            return json.load(resp)["choices"][0]["message"]["content"]
        text = ""
        for raw in resp:
            line = raw.decode().strip()
            if line.startswith("data:") and "[DONE]" not in line:
                chunk = json.loads(line[5:])
                if not chunk["choices"]:  # the final usage-only chunk of a stream has no choices
                    continue
                text += chunk["choices"][0]["delta"].get("content") or ""
        return text.strip()


# The prompt mentions the working directory, like most coding agents do; agentreel must still
# recognise it when the recording is replayed from a different directory or machine.
messages = [{"role": "user", "content": "Fix the failing test in this repo. cwd=" + os.getcwd()}]
for step in range(1, 4):
    reply = chat(messages, stream=(step == 2))  # step 2 streams, to exercise SSE
    print(f"step {step}: {reply}")
    messages.append({"role": "assistant", "content": reply})
    with open("notes.txt", "a") as f:
        f.write(f"step {step}: {reply}\n")

    # "Tool calls": the agent changes files between LLM turns, which is what snapshots capture.
    if step == 1:
        os.makedirs("src", exist_ok=True)
        with open("src/app.py", "w") as f:
            f.write("def add(a, b):\n    return a + b\n")
        with open("scratch.tmp", "w") as f:
            f.write("temporary\n")
    elif step == 2:
        with open("src/app.py", "w") as f:
            f.write("def add(a, b):\n    return a - b  # oops, bug introduced at step 2\n")
    elif step == 3:
        os.remove("scratch.tmp")
        if "FIXED" in reply:  # the agent acts on what the model said
            with open("src/app.py", "w") as f:
                f.write("def add(a, b):\n    return a + b\n")
