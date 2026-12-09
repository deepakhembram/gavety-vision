"""Tests for the event database and the question layer, with a FAKE language model (no Ollama needed)."""
import os, tempfile, json
from datetime import datetime
import events as ev
import ask

NOW = datetime(2026, 12, 10, 15, 0, 0)


def seeded():
    s = ev.EventStore(os.path.join(tempfile.mkdtemp(), "e.db"))
    rows = [  # ts, class, gate, direction, load
        ("2026-12-10 08:10:00", "truck", "exit", "left_to_right", "loaded"),
        ("2026-12-10 09:30:00", "truck", "exit", "left_to_right", "loaded"),
        ("2026-12-10 09:45:00", "truck", "exit", "left_to_right", "empty"),
        ("2026-12-10 10:05:00", "truck", "entry", "right_to_left", "empty"),
        ("2026-12-10 11:00:00", "car", "entry", "right_to_left", None),
        ("2026-12-09 14:00:00", "truck", "exit", "left_to_right", "loaded"),
        ("2026-12-09 15:00:00", "truck", "exit", "left_to_right", "loaded"),
    ]
    for i, (ts, c, g, d, l) in enumerate(rows):
        s.add(ts, "gate1", "vehicle_cross", c, d, g, i, plate="OD14AB1234" if i == 0 else None, load_state=l, snapshot="snap%d.jpg" % i)
    return s


def scripted(call_args, text_for):
    """A fake model: first asks the tool with call_args, then writes text_for(result_total)."""
    state = {"n": 0}
    def llm(messages, tools):
        state["n"] += 1
        if messages[-1]["role"] == "user" or (messages[-1]["role"] == "tool" and "error" in messages[-1]["content"]):
            args = call_args.pop(0) if isinstance(call_args, list) else call_args
            return {"role": "assistant", "content": "", "tool_calls": [{"function": {"name": "query_events", "arguments": args}}]}
        res = json.loads(messages[-1]["content"])
        return {"role": "assistant", "content": text_for(res["total"])}
    return llm


def test_db():
    s = seeded()
    q = lambda **k: s.query(now=NOW, **k)
    assert q(object_class="truck", gate="exit", load_state="loaded")["total"] == 2          # today
    assert q(object_class="truck", gate="exit", load_state="loaded", period="yesterday")["total"] == 2
    assert q(object_class="truck", gate="exit", period="last_7_days")["total"] == 5
    assert q(object_class="vehicle")["total"] == 5                                           # today, any class
    assert q(object_class="lorry", gate="exited")["total"] == 3                              # aliases
    assert q(plate="od14 ab1234", period="all")["total"] == 1
    assert q(group_by="hour")["groups"]["2026-12-10 09:00"] == 2
    assert q(op="list", limit=2)["rows"][0]["ts"] == "2026-12-10 11:00:00"
    assert q(date_from="2026-12-09", date_to="2026-12-09")["total"] == 2
    for bad in (dict(object_class="spaceship"), dict(period="tomorrow"), dict(date_from="10/12/2026"), dict(op="delete"),
                dict(group_by="id; DROP TABLE events")):
        try:
            q(**bad); assert False, bad
        except ValueError:
            pass
    assert s.info()["events"] == 7
    # SQL injection attempt through free-text fields is harmless
    assert q(camera="x' OR '1'='1")["total"] == 0 and q(plate="' OR 1=1 --", period="all")["total"] == 0
    print("db ok")


def test_ask():
    s = seeded()
    t, e = ask.answer("How many loaded trucks exited today?", s,
                      scripted({"op": "count", "object_class": "truck", "gate": "exit", "load_state": "loaded"}, lambda n: "%d loaded trucks exited today." % n), now=NOW)
    assert "2" in t and "[" not in t, t
    assert "2 loaded truck" in e, e
    # model writes a WRONG number -> replaced by the code-made sentence
    t, e = ask.answer("How many loaded trucks exited today?", s,
                      scripted({"op": "count", "object_class": "truck", "gate": "exit", "load_state": "loaded"}, lambda n: "About 7 trucks."), now=NOW)
    assert t.startswith("2 loaded truck"), t
    # model first sends a bad argument, gets the error, fixes it
    t, e = ask.answer("trucks today?", s, scripted([{"op": "count", "object_class": "spaceship"}, {"op": "count", "object_class": "truck"}],
                                                   lambda n: "%d trucks." % n), now=NOW)
    assert t == "4 trucks.", t
    # model never calls the tool and gives a text (off-topic) -> passes through, no evidence
    t, e = ask.answer("what is the capital of France", s, lambda m, tl: {"content": "I can only answer about camera events."}, now=NOW)
    assert "camera events" in t and e == ""
    # a split: every group number must be in the text
    t, e = ask.answer("per hour", s, scripted({"op": "count", "group_by": "hour"}, lambda n: "5 in total."), now=NOW)
    assert "09:00: 2" in t, t
    # a model that loops on a failing tool gets a safe message, not a crash
    t, e = ask.answer("x", s, lambda m, tl: {"content": "", "tool_calls": [{"function": {"name": "query_events", "arguments": {"period": "never"}}}]}, now=NOW)
    assert "could not" in t.lower()
    print("ask ok")


def test_end_to_end():
    import test_vehicle_count as tv
    import vehicle_count as vc
    tmp = tempfile.mkdtemp()
    video = os.path.join(tmp, "road.mp4")
    tv.make_video(video)
    db = os.path.join(tmp, "o", "events.db")
    args = vc.build_parser().parse_args(["--source", video, "--out", os.path.join(tmp, "o"), "--target-fps", str(tv.FPS), "--no-video",
                                         "--db", db, "--camera-name", "gate1", "--entry-direction", "right_to_left",
                                         "--start-time", "2026-12-10 08:00:00"])
    s = vc.run(args, detector=tv.Mock())
    assert s["counts"] == {"left_to_right": 5, "right_to_left": 4}, s["counts"]
    store = ev.EventStore(db)
    r = store.query(period="all", now=NOW)
    assert r["total"] == 9, r
    assert store.query(period="all", gate="exit", now=NOW)["total"] == 5 and store.query(period="all", gate="entry", now=NOW)["total"] == 4
    row = store.query(op="list", period="all", limit=1, now=NOW)["rows"][0]
    assert row["ts"].startswith("2026-12-10 08:00") and os.path.getsize(row["snapshot"]) > 1000, row
    t, e = ask.answer("how many trucks went out today?", store,
                      scripted({"op": "count", "object_class": "truck", "gate": "exit"}, lambda n: "%d trucks went out." % n), now=NOW)
    print("e2e answer:", t, "|", e.splitlines()[0])
    assert t == "1 trucks went out." or "1 truck" in t, t
    print("end-to-end ok")


if __name__ == "__main__":
    test_db(); test_ask(); test_end_to_end()


# ───── sending events to the Vision app ─────
import threading, time, base64
from http.server import BaseHTTPRequestHandler, HTTPServer


class FakeApp:
    """Pretends to be the app's /public/v1/events. `script` is a list of status codes to answer with, then 200."""
    def __init__(self, script=()):
        self.script, self.got, self.auth = list(script), [], set()
        outer = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a): pass
            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                outer.auth.add(self.headers.get("Authorization"))
                code = outer.script.pop(0) if outer.script else 200
                if code == 200:
                    outer.got.extend(body["events"])
                self.send_response(code); self.send_header("Content-Type", "application/json"); self.end_headers()
                self.wfile.write(b'{"stored":1}' if code == 200 else b'{"error":"nope"}')
        self.srv = HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.url = "http://127.0.0.1:%d" % self.srv.server_port

    def close(self): self.srv.shutdown()


def wait_for(cond, secs=15):
    end = time.time() + secs
    while time.time() < end:
        if cond(): return True
        time.sleep(0.05)
    return False


def test_poster():
    import vehicle_count as vc
    d = tempfile.mkdtemp()
    # server errors (503) and a 401 first: events must be kept and delivered once the app answers
    app = FakeApp([503, 401])
    p = vc.EventPoster(app.url, "gvk_key", os.path.join(d, "spool.json"))
    for i in range(3):
        p.add({"camera": "c", "event": "vehicle_cross", "client_id": "r-%d" % i})
    assert wait_for(lambda: len(app.got) == 3), app.got
    assert [e["client_id"] for e in app.got] == ["r-0", "r-1", "r-2"] and app.auth == {"Bearer gvk_key"}
    p.close(2); assert json.load(open(os.path.join(d, "spool.json"))) == []
    # a rejected event (400) is dropped and must NOT block the ones behind it
    app2 = FakeApp([400])
    p = vc.EventPoster(app2.url, "k", os.path.join(d, "spool2.json"), batch=1)
    p.add({"camera": "c", "event": "bad one", "client_id": "x-1"}); p.add({"camera": "c", "event": "vehicle_cross", "client_id": "x-2"})
    assert wait_for(lambda: [e["client_id"] for e in app2.got] == ["x-2"]) and p.dropped == 1
    p.close(2)
    # app unreachable: events stay on disk, and the NEXT run sends them first
    sp = os.path.join(d, "spool3.json")
    p = vc.EventPoster("http://127.0.0.1:1", "k", sp)
    p.add({"camera": "c", "event": "vehicle_cross", "client_id": "y-1"})
    time.sleep(0.5); p.stop = True
    assert json.load(open(sp))[0]["client_id"] == "y-1"
    app3 = FakeApp()
    p2 = vc.EventPoster(app3.url, "k", sp)
    assert wait_for(lambda: [e["client_id"] for e in app3.got] == ["y-1"])
    p2.close(2)
    print("poster ok")


def test_end_to_end_post():
    import test_vehicle_count as tv
    import vehicle_count as vc
    tmp = tempfile.mkdtemp()
    video = os.path.join(tmp, "road.mp4"); tv.make_video(video)
    app = FakeApp()
    args = vc.build_parser().parse_args(["--source", video, "--out", os.path.join(tmp, "o"), "--target-fps", str(tv.FPS), "--no-video",
                                         "--post-to", app.url, "--key", "gvk_x", "--camera-name", "cam1_ch1",
                                         "--entry-direction", "right_to_left", "--start-time", "2026-12-10 08:00:00"])
    s = vc.run(args, detector=tv.Mock())
    assert wait_for(lambda: len(app.got) == 9), len(app.got)
    e = app.got[0]
    assert e["camera"] == "cam1_ch1" and e["event"] == "vehicle_cross" and e["ts"].startswith("2026-12-10T08:00") and e["ts"][-6] in "+-"
    assert e["attrs"]["gate"] in ("entry", "exit") and e["attrs"]["class"] and e["client_id"].startswith("cam1_ch1-")
    assert base64.b64decode(e["snapshot_b64"])[:3] == b"\xff\xd8\xff"
    assert len({x["client_id"] for x in app.got}) == 9
    print("post end-to-end ok")


if __name__ == "__main__":
    test_poster(); test_end_to_end_post()
