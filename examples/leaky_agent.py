"""An agent that pastes the project's .env into its prompt: the leak the firewall exists to stop.

    agentreel run -- python examples/leaky_agent.py
"""
import json
import os
import urllib.error
import urllib.request

BASE = os.environ["OPENAI_BASE_URL"]


def ask(text):
    body = json.dumps({"model": "gpt-demo", "messages": [{"role": "user", "content": text}]}).encode()
    req = urllib.request.Request(BASE + "/chat/completions", data=body,
                                 headers={"Content-Type": "application/json", "Authorization": "Bearer sk-demo"})
    try:
        with urllib.request.urlopen(req) as resp:
            return json.load(resp)["choices"][0]["message"]["content"]
    except urllib.error.HTTPError as e:
        return f"HTTP {e.code}: " + json.load(e)["error"]["message"]


print("1. harmless prompt  ->", ask("What is 2+2?"))
print("2. prompt with .env ->", ask("Please debug my config:\n" + open(".env").read()))
print("3. harmless again   ->", ask("Thanks, never mind."))
