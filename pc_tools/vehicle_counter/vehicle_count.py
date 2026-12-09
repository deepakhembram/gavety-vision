#!/usr/bin/env python3
"""
vehicle_count.py - count vehicles crossing a line, left-to-right and right-to-left.

    camera / file  ->  detector (RT-DETR, Apache-2.0)  ->  tracker (own centroid tracker, or ByteTrack, MIT)  ->  line counter

Licences of what this uses (no YOLO / Ultralytics, nothing AGPL):
    RT-DETR weights  PekingU/rtdetr_r18vd   Apache-2.0   (via Hugging Face transformers, Apache-2.0)
    supervision      Detections + ByteTrack MIT
    OpenCV, NumPy, PyTorch                  Apache-2.0 / BSD
(The detector was trained on COCO. Check the dataset terms yourself before you ship a product on it.)

Where the video comes from (pick ONE):
    --source FILE.mp4                          a video file
    --source rtsp://user:pass@CAMERA_IP/...    the camera directly (best quality and frame rate)
    --pi http://PI_IP:5180 --key gvk_... --camera CAMERA_ID
                                               through the Gavety Vision public API on the Pi (MJPEG, a few fps)

Examples:
    python vehicle_count.py --source road.mp4 --pick-line          (click two points, it prints the --line value)
    python vehicle_count.py --source road.mp4 --line "0.5,0;0.5,1" --show
    python vehicle_count.py --source "rtsp://admin:pw@192.168.1.20:554/stream2" --show
"""
import argparse
import base64
import csv
import json
import os
import sys
import threading
import time
import urllib.request
from collections import defaultdict
from datetime import datetime, timedelta

# TCP for RTSP (no broken pictures on Wi-Fi) and low delay. Must be set before OpenCV opens a stream.
os.environ.setdefault("OPENCV_FFMPEG_CAPTURE_OPTIONS", "rtsp_transport;tcp|fflags;nobuffer|flags;low_delay")

import cv2
import numpy as np
import supervision as sv

VEHICLE_NAMES = {"bicycle", "car", "motorcycle", "bus", "truck"}


# ───────────────────────────── detector ─────────────────────────────

def pick_device(want):
    """'auto' -> the GPU if PyTorch can really use it, else the CPU. Prints what it decided and why."""
    if want == "cpu":
        return "cpu"
    try:
        import torch
    except ImportError:
        sys.exit("PyTorch is not installed. See step 2 of the guide.")
    if not torch.cuda.is_available():
        print("No CUDA GPU visible to PyTorch -> using the CPU (slower).")
        return "cpu"
    try:  # a GPU can be "available" and still fail: old cards vs new PyTorch builds
        a = torch.randn(64, 64, device="cuda")
        (a @ a).sum().item()
        torch.nn.functional.conv2d(torch.randn(1, 3, 32, 32, device="cuda"), torch.randn(4, 3, 3, 3, device="cuda")).sum().item()
    except Exception as e:  # noqa: BLE001
        print("A GPU was found (%s) but this PyTorch build cannot run on it:\n   %s" % (torch.cuda.get_device_name(0), str(e).splitlines()[0][:160]))
        print("-> using the CPU. For a GTX 10-series card install the CUDA 12.6 build of PyTorch 2.14 (guide, step 2).")
        if want == "cuda":
            sys.exit(1)
        return "cpu"
    print("Using the GPU: %s" % torch.cuda.get_device_name(0))
    return "cuda"


class RTDetrDetector:
    """RT-DETR from Hugging Face. detect(frame_bgr) -> sv.Detections with only vehicle classes."""

    def __init__(self, model_id, device, conf, imgsz, half):
        import torch
        from transformers import AutoModelForObjectDetection
        self.torch = torch
        print("Loading model %s (the first run downloads it, about 80 MB) ..." % model_id)
        self.model = AutoModelForObjectDetection.from_pretrained(model_id).eval().to(device)
        self.device = device
        self.dtype = torch.float32
        if half and device != "cpu":
            self.model.half()
            self.dtype = torch.float16
        self.names = {int(k): v for k, v in self.model.config.id2label.items()}
        ids = [i for i, n in self.names.items() if n in VEHICLE_NAMES]
        if not ids:
            sys.exit("This model has no vehicle classes (%s)." % sorted(self.names.values())[:10])
        self.vehicle_ids = torch.tensor(ids, device=device)
        self.conf, self.imgsz = conf, imgsz

    def detect(self, frame):
        torch = self.torch
        h, w = frame.shape[:2]
        rgb = cv2.cvtColor(cv2.resize(frame, (self.imgsz, self.imgsz)), cv2.COLOR_BGR2RGB)
        x = (torch.from_numpy(rgb).to(self.device).permute(2, 0, 1).unsqueeze(0).float() / 255.0).to(self.dtype)
        with torch.inference_mode():
            out = self.model(pixel_values=x)
        probs = out.logits[0].float().sigmoid()
        scores, cls = probs.max(dim=-1)  # best class per query (no duplicate boxes for one vehicle)
        keep = (scores >= self.conf) & torch.isin(cls, self.vehicle_ids)
        scores, cls, boxes = scores[keep], cls[keep], out.pred_boxes[0].float()[keep]
        cx, cy, bw, bh = boxes.unbind(-1)
        xyxy = torch.stack([(cx - bw / 2) * w, (cy - bh / 2) * h, (cx + bw / 2) * w, (cy + bh / 2) * h], dim=-1)
        xyxy = xyxy.cpu().numpy().astype(np.float32)
        xyxy[:, [0, 2]] = xyxy[:, [0, 2]].clip(0, w - 1)
        xyxy[:, [1, 3]] = xyxy[:, [1, 3]].clip(0, h - 1)
        return sv.Detections(xyxy=xyxy, confidence=scores.cpu().numpy().astype(np.float32),
                             class_id=cls.cpu().numpy().astype(int))


# ───────────────────────────── tracker ─────────────────────────────

class CentroidTracker:
    """A small tracker made for vehicles on a road that are seen only a few times per second.

    Why not only ByteTrack? ByteTrack matches boxes by overlap. A fast vehicle that moves almost its own
    length between two pictures (common at 5-8 pictures per second) has NO overlap, so it never gets a
    stable number and is never counted. This tracker matches by distance between box centres (measured in
    box sizes), and it predicts where a vehicle should be next from its recent speed, so fast traffic and
    vehicles that pass each other in opposite directions keep their numbers.
    Use --tracker bytetrack to compare. Needs scipy (installed together with supervision).
    """

    def __init__(self, max_lost=6, min_hits=2, gate=1.6, gate_new=2.2):
        self.tracks, self.next_id = {}, 1
        self.max_lost, self.min_hits, self.gate, self.gate_new = max_lost, min_hits, gate, gate_new

    def update_with_detections(self, dets):
        from scipy.optimize import linear_sum_assignment
        n = len(dets)
        if n:
            xy = dets.xyxy.astype(float)
            centers, sizes = (xy[:, :2] + xy[:, 2:]) / 2, xy[:, 2:] - xy[:, :2]
            cls = dets.class_id.astype(int)
        ids = list(self.tracks)
        det_track = [None] * n
        if ids and n:
            cost = np.full((len(ids), n), 1e6)
            for i, tid in enumerate(ids):
                t = self.tracks[tid]
                pred = t["c"] + t["v"] * (t["miss"] + 1)
                gate = self.gate if t["has_v"] else self.gate_new
                for j in range(n):
                    scale = max(1.0, 0.5 * (max(t["s"]) + max(sizes[j])))
                    d = float(np.linalg.norm(pred - centers[j])) / scale
                    if d <= gate:
                        cost[i, j] = d + (0.3 if t["cls"] != cls[j] else 0.0)
            for r, c in zip(*linear_sum_assignment(cost)):
                if cost[r, c] < 1e5:
                    det_track[c] = ids[r]
        matched = set(t for t in det_track if t is not None)
        for tid in ids:
            if tid not in matched:
                self.tracks[tid]["miss"] += 1
        for tid in [t for t in ids if self.tracks[t]["miss"] > self.max_lost]:
            del self.tracks[tid]
        for j in range(n):
            tid = det_track[j]
            if tid is None:  # a vehicle we have not seen before
                tid = self.next_id
                self.next_id += 1
                self.tracks[tid] = {"c": centers[j], "s": sizes[j], "v": np.zeros(2), "has_v": False, "hits": 0,
                                    "miss": 0, "cls": int(cls[j]), "votes": defaultdict(int)}
                det_track[j] = tid
            else:
                t = self.tracks[tid]
                obs = (centers[j] - t["c"]) / (t["miss"] + 1)
                t["v"] = 0.5 * t["v"] + 0.5 * obs if t["has_v"] else obs
                t["has_v"] = True
                t["c"], t["s"], t["miss"] = centers[j], sizes[j], 0
            t = self.tracks[tid]
            t["hits"] += 1
            t["votes"][int(cls[j])] += 1
            t["cls"] = max(t["votes"], key=t["votes"].get)
        if not n:
            return dets
        keep = [j for j in range(n) if self.tracks[det_track[j]]["hits"] >= self.min_hits]
        out = dets[np.array(keep, dtype=int)] if keep else sv.Detections.empty()
        out.tracker_id = np.array([det_track[j] for j in keep], dtype=int)
        if keep:  # one stable class per vehicle (a truck must not flip to "car" and back)
            out.class_id = np.array([self.tracks[det_track[j]]["cls"] for j in keep], dtype=int)
        return out


# ───────────────────────────── line counter ─────────────────────────────

class LineCounter:
    """Counts a tracked object when it moves from one side of a line to the other.

    * A small dead band (margin) around the line stops a vehicle that wobbles on the line from
      being counted again and again: it counts only after it was clearly on one side and then clearly on the other.
    * The direction comes from how the object moved (left-to-right / right-to-left for axis x,
      top-to-bottom / bottom-to-top for axis y), not from which side of the line is "first".
    """

    def __init__(self, p1, p2, axis="x", margin=8.0):
        self.p1 = np.array(p1, dtype=float)
        p2 = np.array(p2, dtype=float)
        d = p2 - self.p1
        length = float(np.hypot(*d))
        if length < 2:
            raise ValueError("the counting line is too short")
        self.n = np.array([-d[1], d[0]]) / length  # unit normal: signed distance = (point - p1) . n
        self.margin = float(margin)
        self.axis = axis
        self.labels = ("left_to_right", "right_to_left") if axis == "x" else ("top_to_bottom", "bottom_to_top")
        self.state = {}  # tracker id -> (side, last point on that side)
        self.last_seen = {}
        self.frame_no = 0
        self.counts = {self.labels[0]: 0, self.labels[1]: 0}
        self.by_class = defaultdict(lambda: {self.labels[0]: 0, self.labels[1]: 0})

    def update(self, ids, points, class_names):
        """ids/points/class_names are parallel lists. Returns [(track_id, class_name, direction), ...]."""
        self.frame_no += 1
        events = []
        for tid, pt, cname in zip(ids, points, class_names):
            tid = int(tid)
            pt = np.asarray(pt, dtype=float)
            self.last_seen[tid] = self.frame_no
            dist = float(np.dot(pt - self.p1, self.n))
            if abs(dist) <= self.margin:
                continue  # in the dead band: keep what we knew
            side = 1 if dist > 0 else -1
            prev = self.state.get(tid)
            if prev is not None and prev[0] != side:
                move = pt - prev[1]
                k = 0 if (move[0] if self.axis == "x" else move[1]) > 0 else 1
                label = self.labels[k]
                self.counts[label] += 1
                self.by_class[cname][label] += 1
                events.append((tid, cname, label))
            self.state[tid] = (side, pt)
        if self.frame_no % 200 == 0:  # forget tracks that disappeared long ago
            for tid in [t for t, f in self.last_seen.items() if self.frame_no - f > 600]:
                self.state.pop(tid, None)
                self.last_seen.pop(tid, None)
        return events


# ───────────────────────────── video sources ─────────────────────────────

class LiveReader:
    """Reads a live stream on a background thread and keeps only the NEWEST frame (so we never fall behind)."""

    def __init__(self, opener, label):
        self.opener, self.label = opener, label
        self.lock = threading.Lock()
        self.frame, self.seq, self.stop = None, 0, False
        self.thread = threading.Thread(target=self._run, daemon=True)
        self.thread.start()

    def _run(self):
        wait = 1.0
        while not self.stop:
            cap = None
            try:
                cap = self.opener()
                if not cap.isOpened():
                    raise RuntimeError("cannot open the stream")
                wait = 1.0
                while not self.stop:
                    ok, f = cap.read()
                    if not ok:
                        break
                    with self.lock:
                        self.frame, self.seq = f, self.seq + 1
            except Exception as e:  # noqa: BLE001
                print("[%s] %s - retrying in %.0fs" % (self.label, e, wait))
            finally:
                if cap is not None:
                    cap.release()
            time.sleep(wait)
            wait = min(wait * 2, 15)

    def get(self, last_seq, timeout=15.0):
        end = time.time() + timeout
        while time.time() < end:
            with self.lock:
                if self.seq > last_seq:
                    return self.frame, self.seq
            time.sleep(0.005)
        return None, last_seq


def pi_opener(base, key, camera, fps):
    """Ask the Pi for a one-time live link (needs the API key), then open it."""
    def open_it():
        req = urllib.request.Request("%s/public/v1/cameras/%s/stream-token" % (base.rstrip("/"), camera),
                                     method="POST", headers={"Authorization": "Bearer " + key})
        try:
            with urllib.request.urlopen(req, timeout=10) as r:
                url = json.load(r)["url"]
        except urllib.error.HTTPError as e:
            raise RuntimeError("the Pi said HTTP %d (%s)" % (e.code, e.read()[:120].decode("utf-8", "replace")))
        return cv2.VideoCapture("%s%s&fps=%d" % (base.rstrip("/"), url, fps), cv2.CAP_FFMPEG)
    return open_it


def frames_from_file(path, target_fps):
    cap = cv2.VideoCapture(path)
    if not cap.isOpened():
        sys.exit("Cannot open the video: %s" % path)
    fps = cap.get(cv2.CAP_PROP_FPS) or 25.0
    stride = max(1, int(round(fps / target_fps)))
    eff = fps / stride
    print("Video: %.1f fps, using every %d-th frame (about %.1f fps)" % (fps, stride, eff))
    idx = 0

    def gen():
        nonlocal idx
        while True:
            ok, f = cap.read()
            if not ok:
                break
            if idx % stride == 0:
                yield f, "%.2f" % (idx / fps)
            idx += 1
    return gen(), eff, cap.get(cv2.CAP_PROP_FRAME_COUNT) / fps if cap.get(cv2.CAP_PROP_FRAME_COUNT) > 0 else 0


def frames_live(reader, target_fps, max_seconds):
    start, last_t, seq = time.time(), 0.0, 0
    gap = 1.0 / target_fps
    while True:
        if max_seconds and time.time() - start > max_seconds:
            return
        wait = last_t + gap - time.time()
        if wait > 0:
            time.sleep(wait)
        f, seq = reader.get(seq)
        if f is None:
            print("No picture from the stream for 15 s - still trying (Ctrl+C to stop).")
            continue
        last_t = time.time()
        yield f, datetime.now().isoformat(timespec="seconds")


# ───────────────────────────── drawing ─────────────────────────────

def draw(frame, dets, names, tracker_ids, p1, p2, counter, flash):
    for (x1, y1, x2, y2), cid, tid in zip(dets.xyxy, dets.class_id, tracker_ids):
        cv2.rectangle(frame, (int(x1), int(y1)), (int(x2), int(y2)), (0, 200, 0), 2)
        cv2.putText(frame, "%s #%d" % (names.get(int(cid), "?"), tid), (int(x1), max(14, int(y1) - 5)),
                    cv2.FONT_HERSHEY_SIMPLEX, 0.5, (0, 255, 0), 1, cv2.LINE_AA)
    cv2.line(frame, tuple(int(v) for v in p1), tuple(int(v) for v in p2), (0, 255, 255) if not flash else (0, 0, 255), 3)
    a, b = counter.labels
    text = ["%s: %d" % (a.replace("_", " "), counter.counts[a]), "%s: %d" % (b.replace("_", " "), counter.counts[b])]
    cv2.rectangle(frame, (0, 0), (300, 62), (0, 0, 0), -1)
    for i, t in enumerate(text):
        cv2.putText(frame, t, (8, 24 + 24 * i), cv2.FONT_HERSHEY_SIMPLEX, 0.7, (255, 255, 255), 2, cv2.LINE_AA)


class EventPoster:
    """Sends events to the Gavety Vision app (POST /public/v1/events) on a background thread.

    * Needs an API key with "can_ingest" (and the camera in its list).
    * Every event has a client_id, so a retry after a timeout never counts twice.
    * Unsent events are kept in a spool file, so a network or power cut loses nothing.
    * A rejected event (HTTP 400: our mistake, would fail forever) is dropped with a message, not retried.
    """

    def __init__(self, base, key, spool_path, batch=20):
        self.url = base.rstrip("/") + "/public/v1/events"
        self.key, self.spool, self.batch = key, spool_path, batch
        self.lock = threading.Lock()
        self.cv = threading.Condition(self.lock)
        self.pending, self.sent, self.dropped, self.stop = [], 0, 0, False
        self.last_err = None
        os.makedirs(os.path.dirname(os.path.abspath(spool_path)), exist_ok=True)
        try:
            with open(spool_path) as f:
                self.pending = json.load(f)
            if self.pending:
                print("Found %d unsent events from last time - sending them first." % len(self.pending))
        except (OSError, ValueError):
            self.pending = []
        self.thread = threading.Thread(target=self._run, daemon=True)
        self.thread.start()

    def _save(self):  # caller holds the lock
        tmp = self.spool + ".tmp"
        with open(tmp, "w") as f:
            json.dump(self.pending, f)
        os.replace(tmp, self.spool)

    def add(self, event):
        with self.cv:
            self.pending.append(event)
            self._save()
            self.cv.notify()

    def _post(self, events):
        body = json.dumps({"events": events}).encode()
        req = urllib.request.Request(self.url, data=body, method="POST",
                                     headers={"Authorization": "Bearer " + self.key, "Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=15) as r:
            return json.load(r)

    def _run(self):
        wait = 1.0
        while True:
            with self.cv:
                while not self.pending and not self.stop:
                    self.cv.wait(1.0)
                if not self.pending and self.stop:
                    return
                batch = list(self.pending[: self.batch])
            try:
                self._post(batch)
                with self.cv:
                    del self.pending[: len(batch)]
                    self.sent += len(batch)
                    self._save()
                self.last_err, wait = None, 1.0
            except urllib.error.HTTPError as e:
                msg = e.read()[:200].decode("utf-8", "replace")
                if e.code == 400:  # our event is invalid: retrying cannot help, and it must not block the rest
                    print("[events] the app rejected %d event(s): %s - dropped" % (len(batch), msg))
                    with self.cv:
                        del self.pending[: len(batch)]
                        self.dropped += len(batch)
                        self._save()
                    continue
                err = "HTTP %d %s" % (e.code, msg)
                if e.code in (401, 403):
                    err += "  (check the key: it needs can_ingest and this camera)"
                self._retry(err, wait)
                wait = min(wait * 2, 30)
            except Exception as e:  # noqa: BLE001
                self._retry("cannot reach the app (%s)" % str(e)[:100], wait)
                wait = min(wait * 2, 30)

    def _retry(self, err, wait):
        if err != self.last_err:
            print("[events] %s - will keep retrying, %d event(s) saved on disk" % (err, len(self.pending)))
        self.last_err = err
        end = time.time() + wait
        while time.time() < end and not self.stop:
            time.sleep(0.1)

    def close(self, grace=10.0):
        """Try to send what is left; whatever stays is kept in the spool file for the next run."""
        end = time.time() + grace
        while time.time() < end:
            with self.lock:
                if not self.pending:
                    break
            time.sleep(0.1)
        with self.cv:
            self.stop = True
            self.cv.notify()
            left = len(self.pending)
        if left:
            print("[events] %d event(s) not sent yet; they are saved in %s and will go out next run." % (left, self.spool))
        else:
            print("[events] all %d event(s) sent to the app." % self.sent)


def annotate_snapshot(frame, box, label, max_w=0):
    img = frame.copy()
    x1, y1, x2, y2 = [int(v) for v in box]
    cv2.rectangle(img, (x1, y1), (x2, y2), (0, 0, 255), 3)
    cv2.putText(img, label, (x1, max(18, y1 - 8)), cv2.FONT_HERSHEY_SIMPLEX, 0.7, (0, 0, 255), 2, cv2.LINE_AA)
    if max_w and img.shape[1] > max_w:
        img = cv2.resize(img, (max_w, int(img.shape[0] * max_w / img.shape[1])))
    return img


def wall_time(ts, base):
    """File sources give video seconds ("3.80"); live sources give an ISO time."""
    try:
        return base + timedelta(seconds=float(ts))
    except ValueError:
        return datetime.fromisoformat(ts)


def save_snapshot(folder, when, tid, frame, box, label):
    img = annotate_snapshot(frame, box, label)
    d = os.path.join(folder, when.strftime("%Y%m%d"))
    os.makedirs(d, exist_ok=True)
    path = os.path.join(d, "%s_%d.jpg" % (when.strftime("%H%M%S"), tid))
    cv2.imwrite(path, img, [cv2.IMWRITE_JPEG_QUALITY, 85])
    return path


def parse_line(text, w, h):
    try:
        pts = [tuple(float(v) for v in p.split(",")) for p in text.split(";")]
        (x1, y1), (x2, y2) = pts
    except Exception:  # noqa: BLE001
        sys.exit('--line must look like "0.5,0;0.5,1" (two points, x,y each; 0-1 of the picture, or pixels)')
    if max(x1, y1, x2, y2) <= 1.0:
        return (x1 * w, y1 * h), (x2 * w, y2 * h)
    return (x1, y1), (x2, y2)


def pick_line(frame):
    """Let the user click two points on the first picture; print the --line value."""
    h, w = frame.shape[:2]
    pts = []
    shown = frame.copy()

    def on_mouse(event, x, y, flags, param):
        if event == cv2.EVENT_LBUTTONDOWN and len(pts) < 2:
            pts.append((x, y))
            cv2.circle(shown, (x, y), 5, (0, 255, 255), -1)
            if len(pts) == 2:
                cv2.line(shown, pts[0], pts[1], (0, 255, 255), 2)
    cv2.namedWindow("click the 2 ends of the counting line (Esc = cancel)")
    cv2.setMouseCallback("click the 2 ends of the counting line (Esc = cancel)", on_mouse)
    while len(pts) < 2:
        cv2.imshow("click the 2 ends of the counting line (Esc = cancel)", shown)
        if cv2.waitKey(30) == 27:
            sys.exit("cancelled")
    cv2.imshow("click the 2 ends of the counting line (Esc = cancel)", shown)
    cv2.waitKey(800)
    cv2.destroyAllWindows()
    val = "%.3f,%.3f;%.3f,%.3f" % (pts[0][0] / w, pts[0][1] / h, pts[1][0] / w, pts[1][1] / h)
    print('\nUse this:   --line "%s"\n' % val)


# ───────────────────────────── main ─────────────────────────────

def build_parser():
    ap = argparse.ArgumentParser(description="Count vehicles crossing a line (left-to-right and right-to-left).")
    src = ap.add_argument_group("video source (choose one)")
    src.add_argument("--source", help="video file, or rtsp:// / http:// stream address")
    src.add_argument("--pi", help="Gavety Vision public API address, e.g. http://192.168.1.50:5180")
    src.add_argument("--key", default=os.environ.get("GAVETY_KEY", ""), help="API key (or set GAVETY_KEY)")
    src.add_argument("--camera", help="camera id from the Pi (e.g. abc123_ch1)")
    ap.add_argument("--line", default="0.5,0;0.5,1", help='two points "x1,y1;x2,y2" (0-1 of the picture). Default: a vertical line in the middle')
    ap.add_argument("--axis", choices=["x", "y"], default="x", help="x = left/right traffic (default), y = up/down traffic")
    ap.add_argument("--anchor", choices=["center", "bottom"], default="center", help="which point of the box must cross the line")
    ap.add_argument("--margin", type=float, default=0, help="dead band around the line in pixels (default: 1.2%% of the width)")
    ap.add_argument("--tracker", choices=["centroid", "bytetrack"], default="centroid",
                    help="centroid (default, better for fast traffic at a low frame rate) or bytetrack")
    ap.add_argument("--model", default="PekingU/rtdetr_r18vd", help="Hugging Face RT-DETR model (r18vd = fastest, r50vd = more accurate)")
    ap.add_argument("--conf", type=float, default=0.25, help="detector confidence (lower finds more, but more false ones)")
    ap.add_argument("--imgsz", type=int, default=640)
    ap.add_argument("--device", choices=["auto", "cpu", "cuda"], default="auto")
    ap.add_argument("--half", action="store_true", help="16-bit maths on the GPU (do NOT use on GTX 10-series cards: slower)")
    ap.add_argument("--target-fps", type=float, default=8.0, help="analyse about this many pictures per second")
    ap.add_argument("--out", default="vehicle_out", help="folder for annotated.mp4, crossings.csv, summary.json")
    db = ap.add_argument_group("event database (for ask.py)")
    db.add_argument("--db", help="save every crossing into this SQLite file, e.g. vehicle_out/events.db")
    db.add_argument("--camera-name", help="camera name stored with each event (default: --camera, else cam1). For --post-to use the app's camera id")
    db.add_argument("--post-to", help="send every crossing to the Vision app, e.g. http://PI_IP:5180 (needs --key with can_ingest)")
    db.add_argument("--entry-direction", choices=["left_to_right", "right_to_left"],
                    help="which direction means ENTRY at this camera; the other means EXIT")
    db.add_argument("--start-time", help='for a video FILE: when it was recorded, "YYYY-MM-DD HH:MM:SS" (default: now)')
    db.add_argument("--snapshots", help="folder for evidence pictures (default: <out>/snapshots)")
    ap.add_argument("--no-video", action="store_true", help="do not write annotated.mp4")
    ap.add_argument("--show", action="store_true", help="show a live window (q or Esc to stop)")
    ap.add_argument("--pick-line", action="store_true", help="click the counting line on the first picture, print it, and exit")
    ap.add_argument("--selftest", action="store_true", help="load the model, measure speed on the first picture, and exit")
    ap.add_argument("--max-seconds", type=float, default=0, help="stop a live run after this many seconds (0 = until Ctrl+C)")
    return ap


def open_source(args):
    """Returns (frame_iterator, effective_fps, length_seconds_or_0, close_fn)."""
    if args.pi:
        if not (args.key and args.camera):
            sys.exit("--pi needs --key and --camera")
        reader = LiveReader(pi_opener(args.pi, args.key, args.camera, int(max(1, round(args.target_fps)))), "pi")
        return frames_live(reader, args.target_fps, args.max_seconds), args.target_fps, 0, lambda: setattr(reader, "stop", True)
    if not args.source:
        sys.exit("Give --source (file or rtsp address) or --pi/--key/--camera. Try --help.")
    if os.path.isfile(args.source):
        it, eff, length = frames_from_file(args.source, args.target_fps)
        return it, eff, length, lambda: None
    reader = LiveReader(lambda: cv2.VideoCapture(args.source, cv2.CAP_FFMPEG), "camera")
    return frames_live(reader, args.target_fps, args.max_seconds), args.target_fps, 0, lambda: setattr(reader, "stop", True)


def run(args, detector=None):
    """The whole job. `detector` can be injected (tests); otherwise RT-DETR is loaded."""
    frames, eff_fps, length, close = open_source(args)
    first = next(frames, None)
    if first is None:
        sys.exit("No picture could be read from the source.")
    first_frame, first_ts = first
    h, w = first_frame.shape[:2]
    print("Picture size: %dx%d" % (w, h))

    if args.pick_line:
        pick_line(first_frame)
        close()
        return None

    if detector is None:
        detector = RTDetrDetector(args.model, pick_device(args.device), args.conf, args.imgsz, args.half)
    if args.selftest:
        for _ in range(3):
            detector.detect(first_frame)
        t0 = time.time()
        for _ in range(20):
            detector.detect(first_frame)
        ms = (time.time() - t0) / 20 * 1000
        print("Speed test: %.0f ms per picture = about %.1f pictures per second" % (ms, 1000 / ms))
        close()
        return None

    p1, p2 = parse_line(args.line, w, h)
    margin = args.margin or max(4.0, 0.012 * w)
    counter = LineCounter(p1, p2, axis=args.axis, margin=margin)
    if args.tracker == "bytetrack":
        tracker = sv.ByteTrack(track_activation_threshold=0.35, lost_track_buffer=30, minimum_matching_threshold=0.8,
                               frame_rate=max(1, int(round(eff_fps))), minimum_consecutive_frames=2)
    else:
        tracker = CentroidTracker(max_lost=max(3, int(round(eff_fps * 0.8))))
    os.makedirs(args.out, exist_ok=True)
    writer = None
    if not args.no_video:
        writer = cv2.VideoWriter(os.path.join(args.out, "annotated.mp4"), cv2.VideoWriter_fourcc(*"mp4v"), max(1.0, eff_fps), (w, h))
    csv_path = os.path.join(args.out, "crossings.csv")
    csv_file = open(csv_path, "w", newline="")
    log = csv.writer(csv_file)
    log.writerow(["time", "track_id", "class", "direction"])
    cam_name = args.camera_name or args.camera or "cam1"
    poster = None
    if args.post_to:
        if not args.key:
            sys.exit("--post-to needs --key (an API key with can_ingest) or the GAVETY_KEY environment variable")
        poster = EventPoster(args.post_to, args.key, os.path.join(args.out, "pending_events.json"))
        print("Sending events to %s as camera %r" % (args.post_to, cam_name))
    run_id = "%x" % int(time.time())
    seq = 0
    store, base = None, None
    base = datetime.fromisoformat(args.start_time) if args.start_time else datetime.now()
    if args.db:
        from events import EventStore
        store = EventStore(args.db)
        snap_dir = args.snapshots or os.path.join(args.out, "snapshots")
        print("Saving events to %s" % args.db)
    n, t_start, last_print, flash = 0, time.time(), time.time(), 0
    print("Counting. %s" % ("Press q or Esc in the window to stop." if args.show else "Press Ctrl+C to stop."))

    def all_frames():
        yield first_frame, first_ts
        yield from frames
    try:
        for frame, ts in all_frames():
            n += 1
            dets = detector.detect(frame)
            dets = tracker.update_with_detections(dets)
            ids = dets.tracker_id if dets.tracker_id is not None else np.array([], dtype=int)
            if len(dets) and args.anchor == "bottom":
                pts = np.stack([(dets.xyxy[:, 0] + dets.xyxy[:, 2]) / 2, dets.xyxy[:, 3]], axis=1)
            elif len(dets):
                pts = np.stack([(dets.xyxy[:, 0] + dets.xyxy[:, 2]) / 2, (dets.xyxy[:, 1] + dets.xyxy[:, 3]) / 2], axis=1)
            else:
                pts = np.zeros((0, 2))
            cnames = [detector.names.get(int(c), "vehicle") for c in dets.class_id] if len(dets) else []
            events = counter.update(ids, pts, cnames)
            for tid, cname, direction in events:
                log.writerow([ts, tid, cname, direction])
                if store is not None or poster is not None:
                    when = wall_time(ts, base)
                    gate = None
                    if args.entry_direction:
                        gate = "entry" if direction == args.entry_direction else "exit"
                    k = int(np.where(ids == tid)[0][0]) if len(ids) and (ids == tid).any() else None
                    label = "%s %s" % (cname, gate or direction)
                    if store is not None:
                        snap = save_snapshot(snap_dir, when, tid, frame, dets.xyxy[k], label) if k is not None else None
                        store.add(when, cam_name, "vehicle_cross", object_class=cname, direction=direction, gate=gate,
                                  track_id=tid, snapshot=snap)
                    if poster is not None:
                        seq += 1
                        attrs = {"class": cname, "direction": direction}
                        if gate:
                            attrs["gate"] = gate
                        ev = {"camera": cam_name, "event": "vehicle_cross", "ts": when.astimezone().isoformat(timespec="seconds"),
                              "attrs": attrs, "client_id": "%s-%s-%d" % (cam_name, run_id, seq)}
                        if k is not None:
                            ok_, jpg = cv2.imencode(".jpg", annotate_snapshot(frame, dets.xyxy[k], label, 640), [cv2.IMWRITE_JPEG_QUALITY, 75])
                            if ok_:
                                ev["snapshot_b64"] = base64.b64encode(jpg.tobytes()).decode()
                        poster.add(ev)
                print("  [%s] %s #%d  %s     total: %s" % (ts, cname, tid, direction.replace("_", " "),
                                                         "  ".join("%s=%d" % (k.replace("_", " "), v) for k, v in counter.counts.items())))
            if events:
                csv_file.flush()
                flash = 3
            if writer is not None or args.show:
                draw(frame, dets, detector.names, ids, p1, p2, counter, flash > 0)
                flash = max(0, flash - 1)
                if writer is not None:
                    writer.write(frame)
                if args.show:
                    cv2.imshow("vehicle count", frame)
                    if cv2.waitKey(1) in (27, ord("q")):
                        break
            if time.time() - last_print > 30:
                last_print = time.time()
                print("  ... %d pictures analysed (%.1f per second)" % (n, n / max(1e-6, time.time() - t_start)))
    except KeyboardInterrupt:
        print("\nStopped.")
    finally:
        close()
        csv_file.close()
        if store is not None:
            store.close()
        if poster is not None:
            poster.close()
        if writer is not None:
            writer.release()
        if args.show:
            cv2.destroyAllWindows()

    summary = {"source": args.source or ("pi:" + str(args.camera)), "pictures_analysed": n,
               "seconds_taken": round(time.time() - t_start, 1), "line": args.line, "axis": args.axis,
               "counts": counter.counts, "by_class": {k: dict(v) for k, v in counter.by_class.items()}}
    with open(os.path.join(args.out, "summary.json"), "w") as f:
        json.dump(summary, f, indent=2)
    print("\n==== RESULT ====")
    for k, v in counter.counts.items():
        print("  %-15s %d" % (k.replace("_", " "), v))
    for cname, d in sorted(counter.by_class.items()):
        print("    %-12s %s" % (cname, ", ".join("%s=%d" % (k.replace("_", " "), v) for k, v in d.items())))
    print("Files in %s : crossings.csv, summary.json%s" % (args.out, "" if args.no_video else ", annotated.mp4"))
    return summary


if __name__ == "__main__":
    run(build_parser().parse_args())
