"""The smallest possible agent: it asks Claude two questions, one after the other.

Nothing in this file mentions agentreel. Run it two ways and compare:

    python hello.py                      talks to Claude directly, nothing is recorded
    agentreel run -- python hello.py     the same program, recorded by agentreel

Needs:  pip install anthropic   and   ANTHROPIC_API_KEY set in your environment.
"""
import os

import anthropic

MODEL = os.environ.get("AGENT_MODEL", "claude-haiku-5-5")

# The library reads ANTHROPIC_API_KEY, and ANTHROPIC_BASE_URL (where to send requests) by itself.
client = anthropic.Anthropic()

messages = []
for question in ["Say hello in one short sentence.", "Now say the same thing in French."]:
    messages.append({"role": "user", "content": question})
    reply = client.messages.create(model=MODEL, max_tokens=100, messages=messages)
    answer = reply.content[0].text
    messages.append({"role": "assistant", "content": answer})
    print(f"Q: {question}\nA: {answer}\n")
