"""
events.py - the event database (SQLite, one file, nothing to install).

The detectors WRITE events here. The question layer (ask.py) only READS from here.
All numbers in every answer come from this file, never from a language model.
"""
import json
import os
import sqlite3
import threading
from datetime import datetime, timedelta

SCHEMA = """
CREATE TABLE IF NOT EXISTS events(
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  ts           TEXT NOT NULL,     -- local time 'YYYY-MM-DD HH:MM:SS'
  camera       TEXT NOT NULL,
  kind         TEXT NOT NULL,     -- vehicle_cross (later: no_helmet, fire, attendance ...)
  object_class TEXT,              -- car / truck / bus / motorcycle / bicycle
  direction    TEXT,              -- left_to_right / right_to_left (raw, as seen by the camera)
  gate         TEXT,              -- entry / exit (only if the camera's entry direction is known)
  track_id     INTEGER,
  plate        TEXT,              -- filled later by the plate reader
  load_state   TEXT,              -- loaded / empty / unknown (filled later by the load classifier)
  snapshot     TEXT,              -- path of the evidence picture
  extra        TEXT               -- JSON for anything else
);
CREATE INDEX IF NOT EXISTS ix_events_ts   ON events(ts);
CREATE INDEX IF NOT EXISTS ix_events_kind ON events(kind, ts);
"""

KINDS = ["vehicle_cross"]
CLASSES = ["car", "truck", "bus", "motorcycle", "bicycle"]
DIRECTIONS = ["left_to_right", "right_to_left"]
GATES = ["entry", "exit"]
LOAD_STATES = ["loaded", "empty", "unknown"]
PERIODS = ["today", "yesterday", "last_hour", "last_24_hours", "last_7_days", "this_month", "all"]
GROUPS = ["object_class", "direction", "gate", "camera", "load_state", "hour", "day"]
FMT = "%Y-%m-%d %H:%M:%S"


def resolve_period(period="today", date_from=None, date_to=None, now=None):
    """-> (start, end) datetimes, start inclusive, end exclusive."""
    now = now or datetime.now()
    midnight = now.replace(hour=0, minute=0, second=0, microsecond=0)
    if date_from or date_to:
        try:
            start = datetime.strptime(date_from, "%Y-%m-%d") if date_from else datetime(2000, 1, 1)
            end = (datetime.strptime(date_to, "%Y-%m-%d") + timedelta(days=1)) if date_to else now + timedelta(seconds=1)
        except ValueError:
            raise ValueError("dates must look like YYYY-MM-DD")
        if end <= start:
            raise ValueError("date_to is before date_from")
        return start, end
    if period == "today":
        return midnight, midnight + timedelta(days=1)
    if period == "yesterday":
        return midnight - timedelta(days=1), midnight
    if period == "last_hour":
        return now - timedelta(hours=1), now + timedelta(seconds=1)
    if period == "last_24_hours":
        return now - timedelta(hours=24), now + timedelta(seconds=1)
    if period == "last_7_days":
        return midnight - timedelta(days=6), midnight + timedelta(days=1)
    if period == "this_month":
        return midnight.replace(day=1), midnight + timedelta(days=1)
    if period == "all":
        return datetime(2000, 1, 1), now + timedelta(days=1)
    raise ValueError("period must be one of: %s" % ", ".join(PERIODS))


def _check(name, value, allowed):
    if value is None or value == "":
        return None
    v = str(value).strip().lower().replace(" ", "_").replace("-", "_")
    aliases = {"lorry": "truck", "trucks": "truck", "cars": "car", "buses": "bus", "bikes": "motorcycle",
               "bike": "motorcycle", "motorbike": "motorcycle", "exited": "exit", "exiting": "exit",
               "entered": "entry", "entering": "entry", "enter": "entry", "in": "entry", "out": "exit"}
    v = aliases.get(v, v)
    if v not in allowed:
        raise ValueError("%s must be one of: %s (got %r)" % (name, ", ".join(allowed), value))
    return v


class EventStore:
    def __init__(self, path):
        self.path = path
        d = os.path.dirname(os.path.abspath(path))
        os.makedirs(d, exist_ok=True)
        self.lock = threading.Lock()
        self.db = sqlite3.connect(path, check_same_thread=False)
        self.db.executescript(SCHEMA)
        self.db.commit()

    def add(self, ts, camera, kind, object_class=None, direction=None, gate=None, track_id=None,
            plate=None, load_state=None, snapshot=None, extra=None):
        if isinstance(ts, datetime):
            ts = ts.strftime(FMT)
        with self.lock:
            cur = self.db.execute(
                "INSERT INTO events(ts,camera,kind,object_class,direction,gate,track_id,plate,load_state,snapshot,extra)"
                " VALUES(?,?,?,?,?,?,?,?,?,?,?)",
                (ts, camera, kind, object_class, direction, gate, track_id, plate, load_state, snapshot,
                 json.dumps(extra) if extra else None))
            self.db.commit()
            return cur.lastrowid

    def close(self):
        with self.lock:
            self.db.close()

    def info(self):
        """Small summary the question layer shows the model (cameras, date range, count)."""
        with self.lock:
            n, lo, hi = self.db.execute("SELECT COUNT(*), MIN(ts), MAX(ts) FROM events").fetchone()
            cams = [r[0] for r in self.db.execute("SELECT DISTINCT camera FROM events ORDER BY 1")]
        return {"events": n, "first": lo, "last": hi, "cameras": cams}

    def query(self, op="count", kind="vehicle_cross", object_class=None, direction=None, gate=None, camera=None,
              load_state=None, plate=None, period="today", date_from=None, date_to=None, group_by=None,
              limit=10, now=None):
        """The ONLY way the question layer reads data. Every value is checked; SQL is parametrised."""
        if op not in ("count", "list"):
            raise ValueError("op must be count or list")
        kind = _check("kind", kind, KINDS) if kind else None
        object_class = _check("object_class", object_class, CLASSES + ["vehicle"])
        if object_class == "vehicle":
            object_class = None
        direction = _check("direction", direction, DIRECTIONS)
        gate = _check("gate", gate, GATES)
        load_state = _check("load_state", load_state, LOAD_STATES)
        group_by = _check("group_by", group_by, GROUPS)
        period = period or "today"
        start, end = resolve_period(period, date_from, date_to, now)
        try:
            limit = max(1, min(int(limit or 10), 50))
        except (TypeError, ValueError):
            raise ValueError("limit must be a number")

        where, args = ["ts >= ?", "ts < ?"], [start.strftime(FMT), end.strftime(FMT)]
        for col, val in (("kind", kind), ("object_class", object_class), ("direction", direction), ("gate", gate),
                         ("load_state", load_state)):
            if val:
                where.append("%s = ?" % col)
                args.append(val)
        if camera:
            where.append("camera = ?")
            args.append(str(camera))
        if plate:
            where.append("REPLACE(UPPER(plate),' ','') = ?")
            args.append(str(plate).upper().replace(" ", ""))
        w = " AND ".join(where)
        filters = {k: v for k, v in dict(kind=kind, object_class=object_class, direction=direction, gate=gate,
                                         load_state=load_state, camera=camera, plate=plate).items() if v}
        out = {"op": op, "filters": filters, "from": start.strftime(FMT), "until": end.strftime(FMT),
               "period": period if not (date_from or date_to) else "%s..%s" % (date_from or "", date_to or "")}
        with self.lock:
            out["total"] = self.db.execute("SELECT COUNT(*) FROM events WHERE " + w, args).fetchone()[0]
            if group_by:
                expr = {"hour": "substr(ts,1,13) || ':00'", "day": "substr(ts,1,10)"}.get(group_by, group_by)
                rows = self.db.execute("SELECT COALESCE(%s,'unknown'), COUNT(*) FROM events WHERE %s GROUP BY 1 ORDER BY 1"
                                       % (expr, w), args).fetchall()
                out["groups"] = {r[0]: r[1] for r in rows}
            if op == "list":
                cur = self.db.execute("SELECT id,ts,camera,object_class,direction,gate,plate,load_state,snapshot FROM events"
                                      " WHERE %s ORDER BY ts DESC LIMIT ?" % w, args + [limit])
                cols = [c[0] for c in cur.description]
                out["rows"] = [dict(zip(cols, r)) for r in cur.fetchall()]
        return out


def describe(result):
    """A plain sentence built by code (no language model). Used as the safe fallback and as the evidence line."""
    f = result["filters"]
    what = " ".join(x for x in [f.get("load_state"), f.get("object_class")] if x) or "vehicle"
    where = []
    if f.get("gate"):
        where.append("went %s" % ("in" if f["gate"] == "entry" else "out"))
    if f.get("direction"):
        where.append(f["direction"].replace("_", " "))
    if f.get("camera"):
        where.append("on camera %s" % f["camera"])
    if f.get("plate"):
        where.append("with plate %s" % f["plate"])
    s = "%d %s event(s)%s between %s and %s" % (result["total"], what, (" (" + ", ".join(where) + ")") if where else "",
                                                result["from"], result["until"])
    if result.get("groups"):
        s += " | " + ", ".join("%s: %d" % (k, v) for k, v in result["groups"].items())
    return s
