#!/usr/bin/env python3
"""
ask.py - ask questions in plain words about what the cameras saw.

    question -> small language model (Ollama) -> picks a safe query -> events.db -> exact number -> answer

The model never counts. It only chooses the filters (like "truck", "exit", "today").
The number in the answer comes from the database, and is checked in code.

    python ask.py --db events.db "how many trucks went left to right today?"
    python ask.py --db events.db            (chat mode)
"""
import argparse
import json
import re
import sys
import urllib.request
from datetime import datetime

import events as ev

TOOL = {
    "type": "function",
    "function": {
        "name": "query_events",
        "description": "Look up what the cameras saw. Use it for EVERY question about counts, times, vehicles or events. "
                       "Never answer such a question from memory.",
        "parameters": {
            "type": "object",
            "properties": {
                "op": {"type": "string", "enum": ["count", "list"], "description": "count = how many; list = show the latest matching events"},
                "object_class": {"type": "string", "enum": ev.CLASSES + ["vehicle"], "description": "vehicle = any kind"},
                "direction": {"type": "string", "enum": ev.DIRECTIONS, "description": "as seen by the camera"},
                "gate": {"type": "string", "enum": ev.GATES, "description": "entry = came in, exit = went out"},
                "load_state": {"type": "string", "enum": ev.LOAD_STATES},
                "camera": {"type": "string", "description": "camera name, only if the user named one"},
                "plate": {"type": "string", "description": "number plate, only if the user gave one"},
                "period": {"type": "string", "enum": ev.PERIODS},
                "date_from": {"type": "string", "description": "YYYY-MM-DD, only for a specific date or range"},
                "date_to": {"type": "string", "description": "YYYY-MM-DD, inclusive"},
                "group_by": {"type": "string", "enum": ev.GROUPS, "description": "to split the count, e.g. by hour or by object_class"},
            },
            "required": ["op"],
        },
    },
}

SYSTEM = """You answer questions about CCTV events for a factory or road.
Rules:
- For any question about counts, times, vehicles or events, call the tool query_events. Never guess a number.
- Pick the filters from the question. Leave a filter out if the user did not ask for it.
- If the user says nothing about the time, use period "today".
- Reply in the same language as the question, in one or two short sentences, and quote the number from the tool result.
- If the tool says an error, fix the arguments and call it again.
- If the question is not about the cameras' events, say you can only answer about camera events.
Now: {now}. Data available: {info}."""


class OllamaClient:
    def __init__(self, model="qwen3:4b", host="http://localhost:11434", keep_alive="2m", num_ctx=4096, timeout=180):
        self.model, self.host, self.keep_alive, self.num_ctx, self.timeout = model, host.rstrip("/"), keep_alive, num_ctx, timeout

    def __call__(self, messages, tools):
        body = {"model": self.model, "messages": messages, "tools": tools, "stream": False, "think": False,
                "keep_alive": self.keep_alive, "options": {"temperature": 0, "num_ctx": self.num_ctx}}
        for attempt in (0, 1):
            req = urllib.request.Request(self.host + "/api/chat", data=json.dumps(body).encode(),
                                         headers={"Content-Type": "application/json"})
            try:
                with urllib.request.urlopen(req, timeout=self.timeout) as r:
                    return json.load(r)["message"]
            except urllib.error.HTTPError as e:
                text = e.read().decode("utf-8", "replace")[:300]
                if attempt == 0 and e.code == 400 and "think" in text.lower():
                    body.pop("think")  # an older Ollama that does not know "think"
                    continue
                sys.exit("Ollama said HTTP %d: %s\n(Is the model installed?  ollama pull %s)" % (e.code, text, self.model))
            except OSError as e:
                sys.exit("Cannot reach Ollama at %s (%s). Start it first (the Ollama app, or: ollama serve)." % (self.host, e))


def _numbers(text):
    return {int(n) for n in re.findall(r"\d+", text.replace(",", ""))}


def answer(question, store, llm, now=None, max_rounds=4):
    """Returns (answer_text, evidence_text). `llm(messages, tools)` -> message dict (injectable for tests)."""
    now = now or datetime.now()
    system = SYSTEM.format(now=now.strftime("%A %Y-%m-%d %H:%M"), info=json.dumps(store.info()))
    msgs = [{"role": "system", "content": system}, {"role": "user", "content": question}]
    last = None
    for _ in range(max_rounds):
        m = llm(msgs, [TOOL])
        calls = m.get("tool_calls") or []
        if not calls:
            text = (m.get("content") or "").strip()
            text = re.sub(r"<think>.*?</think>", "", text, flags=re.S).strip()
            if last is None:
                return text or "I can only answer questions about the camera events.", ""
            return _verified(text, last)
        msgs.append({"role": "assistant", "content": m.get("content") or "", "tool_calls": calls})
        for c in calls:
            fn = c.get("function", {})
            args = fn.get("arguments") or {}
            if isinstance(args, str):
                try:
                    args = json.loads(args)
                except ValueError:
                    args = {}
            try:
                if fn.get("name") != "query_events":
                    raise ValueError("unknown tool; use query_events")
                res = store.query(now=now, **{k: v for k, v in args.items() if k in TOOL["function"]["parameters"]["properties"]})
                last = res
                content = json.dumps(res)
            except (ValueError, TypeError) as e:
                content = json.dumps({"error": str(e)})
            msgs.append({"role": "tool", "tool_name": fn.get("name", ""), "content": content})
    if last is not None:
        return _verified("", last)
    return "Sorry, I could not work out a query for that question.", ""


def _verified(text, res):
    """The number in the answer must match the database. If not, replace the model's text with a code-made sentence."""
    evidence = ev.describe(res)
    ok = bool(text) and res["total"] in _numbers(text)
    if res.get("groups") and text:  # for a split, every group number must appear
        ok = ok and all(v in _numbers(text) for v in res["groups"].values())
    if not ok:
        text = evidence
    lines = [evidence]
    for r in res.get("rows", [])[:5]:
        lines.append("  #%s %s %s %s %s%s %s" % (r["id"], r["ts"], r["camera"], r["object_class"] or "", (r["gate"] or r["direction"] or ""),
                                                 (" plate " + r["plate"]) if r.get("plate") else "", r["snapshot"] or ""))
    return text, "\n".join(lines)


def main():
    ap = argparse.ArgumentParser(description="Ask questions about camera events.")
    ap.add_argument("question", nargs="*", help="your question (leave empty for chat mode)")
    ap.add_argument("--db", default="vehicle_out/events.db")
    ap.add_argument("--model", default="qwen3:4b", help="Ollama model. 4 GB GPU: qwen3:4b, or qwen3:1.7b if it does not fit")
    ap.add_argument("--host", default="http://localhost:11434")
    args = ap.parse_args()
    store = ev.EventStore(args.db)
    llm = OllamaClient(args.model, args.host)
    qs = [" ".join(args.question)] if args.question else None
    while True:
        if qs is not None:
            q = qs.pop(0) if qs else None
            if q is None:
                break
        else:
            try:
                q = input("\nAsk> ").strip()
            except (EOFError, KeyboardInterrupt):
                break
            if not q:
                continue
        text, evidence = answer(q, store, llm)
        print("\n" + text)
        if evidence:
            print("\n[evidence] " + evidence)


if __name__ == "__main__":
    main()
