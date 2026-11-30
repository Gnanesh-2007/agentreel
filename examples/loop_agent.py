"""A runaway agent: calls the LLM in an endless loop and leaves a helper process running.

    agentreel run -max-cost 0.002 -- python examples/loop_agent.py

The spend cap should stop it, and kill the helper too.
"""
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request

# A "tool" the agent started and never cleaned up.
subprocess.Popen([sys.executable, "-c", "import time; time.sleep(600)  # agentreel-demo-helper"])

BASE = os.environ["OPENAI_BASE_URL"]
messages = [{"role": "user", "content": "keep going"}]
n = 0
while True:
    n += 1
    body = json.dumps({"model": "gpt-demo", "messages": messages}).encode()
    req = urllib.request.Request(BASE + "/chat/completions", data=body,
                                 headers={"Content-Type": "application/json", "Authorization": "Bearer sk-demo"})
    try:
        with urllib.request.urlopen(req) as resp:
            reply = json.load(resp)["choices"][0]["message"]["content"]
    except urllib.error.HTTPError as e:
        print(f"call {n} refused: HTTP {e.code}", flush=True)
        time.sleep(0.2)
        continue
    print(f"call {n}: {reply}", flush=True)
    messages.append({"role": "assistant", "content": reply})
    time.sleep(0.05)
