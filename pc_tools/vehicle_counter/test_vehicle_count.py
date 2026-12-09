"""Checks the counting logic with a synthetic road (no model needed). Run: python test_vehicle_count.py"""
import json, os, random, sys, tempfile
import cv2, numpy as np
import supervision as sv
import vehicle_count as vc

W, H, FPS, NF = 640, 360, 10, 330
LINE_X = W / 2

# (start_frame, kind, y_center, w, h, x_center_at_start, vx_px_per_frame, frames)
# vx > 0 = left to right
VEH = [
    ("A", 10, "car",        100, 60, 40, -50, 14, 60),
    ("B", 60, "truck",      160, 90, 50, -60, 10, 90),
    ("C", 120, "motorcycle", 220, 30, 30, -30, 25, 45),
    ("D", 40, "car",        130, 60, 40, 690, -15, 60),
    ("E", 150, "bus",       190, 120, 50, 700, -9, 110),
    ("F", 20, "car",        260, 60, 40, 100, 0, 0),    # drives up to the line, stops short, goes back (special)
    ("G", 100, "car",       300, 60, 40, 320, 0, 0),    # parks on the line, jitters (special)
    ("I", 200, "car",        60, 60, 40, -40, 12, 0),   # U-turn (special)
    ("J", 240, "car",       100, 60, 40, -40, 12, 60),  # J and K pass each other (opposite ways, almost the same height)
    ("K", 240, "truck",     108, 90, 50, 700, -12, 60),
]
CLS = {"car": 1, "truck": 2, "bus": 3, "motorcycle": 4}
random.seed(7)


def center_x(v, f):
    name, f0, kind, y, w, h, x0, vx, n = v
    t = f - f0
    if name == "F":  # 100 -> 290 over 38 frames, then back
        if not 0 <= t < 76: return None
        return 100 + 5 * t if t < 38 else 290 - 5 * (t - 38)
    if name == "G":
        if not 0 <= t < 60: return None
        return 320 + random.choice([-4, -2, 0, 2, 4])
    if name == "I":  # left -> right across the line, then back right -> left
        if not 0 <= t < 90: return None
        return -40 + 12 * t if t < 45 else -40 + 12 * 45 - 12 * (t - 45)
    if not 0 <= t < n: return None
    return x0 + vx * t


per_frame = []
for f in range(NF):
    boxes = []
    for v in VEH:
        cx = center_x(v, f)
        if cx is None: continue
        name, f0, kind, y, w, h = v[:6]
        if cx + w / 2 < 0 or cx - w / 2 > W: continue
        if random.random() < 0.08: continue  # a missed detection now and then
        j = lambda: random.uniform(-2, 2)
        boxes.append((cx - w / 2 + j(), y - h / 2 + j(), cx + w / 2 + j(), y + h / 2 + j(), CLS[kind], random.uniform(0.55, 0.95)))
    per_frame.append(boxes)


class Mock:
    names = {1: "car", 2: "truck", 3: "bus", 4: "motorcycle"}
    def __init__(self): self.i = 0
    def detect(self, frame):
        b = per_frame[self.i]; self.i += 1
        if not b: return sv.Detections.empty()
        a = np.array(b, dtype=np.float32)
        return sv.Detections(xyxy=a[:, :4].clip(0, [W - 1, H - 1, W - 1, H - 1]), confidence=a[:, 5], class_id=a[:, 4].astype(int))


def make_video(path):
    wr = cv2.VideoWriter(path, cv2.VideoWriter_fourcc(*"mp4v"), FPS, (W, H))
    for f in range(NF):
        img = np.full((H, W, 3), 90, np.uint8)
        for b in per_frame[f]:
            cv2.rectangle(img, (int(b[0]), int(b[1])), (int(b[2]), int(b[3])), (200, 200, 200), -1)
        wr.write(img)
    wr.release()


def test_unit():
    c = vc.LineCounter((100, 0), (100, 200), axis="x", margin=5)
    # moves left to right
    ev = []
    for x in [60, 80, 96, 104, 120]: ev += c.update([1], [(x, 50)], ["car"])
    assert [e[2] for e in ev] == ["left_to_right"], ev
    # wobbles inside the dead band: nothing
    ev = []
    for x in [60, 97, 103, 98, 102, 99, 60]: ev += c.update([2], [(x, 50)], ["car"])
    assert ev == [], ev
    # right to left
    ev = []
    for x in [140, 120, 104, 96, 70]: ev += c.update([3], [(x, 50)], ["bus"])
    assert [e[2] for e in ev] == ["right_to_left"]
    # a track that is first seen after the line is not a crossing
    assert c.update([4], [(150, 50)], ["car"]) == []
    # horizontal line, vertical traffic
    h = vc.LineCounter((0, 100), (300, 100), axis="y", margin=5)
    ev = []
    for y in [50, 90, 110, 140]: ev += h.update([9], [(30, y)], ["car"])
    assert [e[2] for e in ev] == ["top_to_bottom"], ev
    # diagonal line still gives left/right from the movement
    d = vc.LineCounter((0, 0), (200, 200), axis="x", margin=3)
    ev = []
    for x, y in [(150, 50), (120, 50), (80, 50), (30, 50)]: ev += d.update([5], [(x, y)], ["car"])
    assert [e[2] for e in ev] == ["right_to_left"], ev
    print("unit tests ok")


def test_synthetic_road():
    tmp = tempfile.mkdtemp()
    video = os.path.join(tmp, "road.mp4")
    make_video(video)
    args = vc.build_parser().parse_args(["--source", video, "--line", "0.5,0;0.5,1", "--out", os.path.join(tmp, "o"),
                                         "--target-fps", str(FPS)])
    s = vc.run(args, detector=Mock())
    got = s["counts"]
    print("counted:", got, "by class:", s["by_class"])
    # expected: left_to_right = A, B, C, I(out), J = 5 ; right_to_left = D, E, I(back), K = 4 ; F and G must not count
    assert got["left_to_right"] == 5 and got["right_to_left"] == 4, got
    rows = open(os.path.join(tmp, "o", "crossings.csv")).read().strip().splitlines()
    assert rows[0] == "time,track_id,class,direction" and len(rows) == 10, rows
    assert os.path.getsize(os.path.join(tmp, "o", "annotated.mp4")) > 1000
    print("synthetic road ok")


def test_db_and_questions():
    import events as evdb, ask
    from datetime import datetime
    tmp = tempfile.mkdtemp()
    video = os.path.join(tmp, "road.mp4")
    make_video(video)
    dbp = os.path.join(tmp, "events.db")
    args = vc.build_parser().parse_args(["--source", video, "--out", os.path.join(tmp, "o"), "--target-fps", str(FPS), "--no-video",
                                         "--db", dbp, "--name", "front-road", "--start-time", "2026-12-10 08:00:00"])
    vc.run(args, detector=Mock())
    db = evdb.connect(dbp)
    rows = db.execute("SELECT * FROM events ORDER BY ts").fetchall()
    assert len(rows) == 9, len(rows)                      # 5 left_to_right + 4 right_to_left
    assert all(r["camera"] == "front-road" and r["ts"].startswith("2026-12-10 08:") for r in rows), [r["ts"] for r in rows]
    assert all(os.path.getsize(r["snapshot"]) > 200 for r in rows)
    first = rows[0]["ts"]
    db.close()
    now = datetime(2026, 12, 10, 12, 0, 0)
    r = ask.answer(dbp, "how many vehicles went left to right today?", now=now, use_llm=False)
    assert r["rows"][0]["n"] == 5 and r["text"].startswith("5 vehicles going left to right"), r["text"]
    r = ask.answer(dbp, "how many trucks today", now=now, use_llm=False)
    assert r["rows"][0]["n"] == 2 and r["text"].startswith("2 trucks"), r["text"]   # truck B and truck K
    print("db + questions ok; first crossing", first)


def test_bytetrack_for_comparison():
    tmp = tempfile.mkdtemp()
    video = os.path.join(tmp, "road.mp4")
    make_video(video)
    for d in per_frame: pass
    args = vc.build_parser().parse_args(["--source", video, "--out", os.path.join(tmp, "o"), "--target-fps", str(FPS),
                                         "--tracker", "bytetrack", "--no-video"])
    m = Mock()
    s = vc.run(args, detector=m)
    print("ByteTrack on the same road (expected 5 / 4):", s["counts"])


if __name__ == "__main__":
    test_unit()
    test_synthetic_road()
    test_bytetrack_for_comparison()
    test_db_and_questions()
