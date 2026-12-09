package main

// ai_events.go - events that come from ANOTHER machine (your GPU PC counted a truck, saw no helmet ...),
// plus the safe, fixed query that the question feature uses. The language model never touches files or SQL:
// it can only fill in the fields of askArgs, and every field is checked here.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	camNameRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	evNameRe   = regexp.MustCompile(`^[a-z][a-z0-9_]{1,40}$`)
	attrKeyRe  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	clientIDRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,80}$`)
)

type ingestEvent struct {
	Camera      string            `json:"camera"`
	Event       string            `json:"event"` // e.g. vehicle_cross, no_helmet
	TS          string            `json:"ts"`    // RFC3339; empty = now
	Severity    string            `json:"severity"`
	Conf        float64           `json:"conf"`
	Detail      string            `json:"detail"`
	Attrs       map[string]string `json:"attrs"`
	SnapshotB64 string            `json:"snapshot_b64"` // optional JPEG, up to 1 MB
	ClientID    string            `json:"client_id"`    // optional; a repeat is ignored (safe retries)
}

type ingestBody struct {
	Events []ingestEvent `json:"events"`
}

const (
	ingestMaxEvents = 50
	ingestMaxBody   = 8 << 20
	ingestMaxJPEG   = 1 << 20
)

// parseIngest accepts {"events":[...]} or one bare event object.
func parseIngest(body []byte) ([]ingestEvent, error) {
	var b ingestBody
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, errors.New("body is not valid JSON")
	}
	if len(b.Events) == 0 {
		var one ingestEvent
		if json.Unmarshal(body, &one) == nil && one.Camera != "" {
			b.Events = []ingestEvent{one}
		}
	}
	if len(b.Events) == 0 {
		return nil, errors.New(`send {"events":[{...}]}`)
	}
	if len(b.Events) > ingestMaxEvents {
		return nil, fmt.Errorf("at most %d events per request", ingestMaxEvents)
	}
	return b.Events, nil
}

type readyEvent struct {
	ev  VisionAIEvent
	jpg []byte
}

// prepareIngest checks EVERY event first, so a request is stored completely or not at all.
func prepareIngest(evs []ingestEvent, source string, now time.Time) ([]readyEvent, error) {
	out := make([]readyEvent, 0, len(evs))
	for i, e := range evs {
		bad := func(msg string) error { return fmt.Errorf("event %d: %s", i+1, msg) }
		if !camNameRe.MatchString(e.Camera) {
			return nil, bad("camera must be 1-64 letters, digits, _ . -")
		}
		if !evNameRe.MatchString(e.Event) {
			return nil, bad("event must be lower-case letters, digits and _ (e.g. vehicle_cross)")
		}
		sev := e.Severity
		if sev == "" {
			sev = "info"
		}
		if sev != "info" && sev != "warning" && sev != "critical" {
			return nil, bad(`severity must be "info", "warning" or "critical"`)
		}
		if e.Conf < 0 || e.Conf > 1 {
			return nil, bad("conf must be 0 to 1")
		}
		if len(e.Detail) > 300 {
			return nil, bad("detail is longer than 300 characters")
		}
		if e.ClientID != "" && !clientIDRe.MatchString(e.ClientID) {
			return nil, bad("client_id must be 1-80 characters: letters, digits, _ . : -")
		}
		if len(e.Attrs) > 12 {
			return nil, bad("at most 12 attrs")
		}
		attrs := map[string]string{}
		for k, v := range e.Attrs {
			if !attrKeyRe.MatchString(k) {
				return nil, bad("attr names must be lower-case letters, digits, _")
			}
			v = strings.TrimSpace(v)
			if len(v) > 64 || strings.ContainsAny(v, "\r\n\x00") {
				return nil, bad("attr " + k + " is too long or has a line break")
			}
			attrs[k] = v
		}
		ts := now
		if e.TS != "" {
			t, err := time.Parse(time.RFC3339, e.TS)
			if err != nil {
				return nil, bad("ts must look like 2026-12-10T08:15:00+05:30")
			}
			ts = t
		}
		if ts.After(now.Add(5*time.Minute)) || ts.Before(now.AddDate(0, 0, -90)) {
			return nil, bad("ts is in the future or older than 90 days")
		}
		var jpg []byte
		if e.SnapshotB64 != "" {
			if len(e.SnapshotB64) > ingestMaxJPEG*4/3+8 {
				return nil, bad("snapshot is larger than 1 MB")
			}
			b, err := base64.StdEncoding.DecodeString(e.SnapshotB64)
			if err != nil || len(b) > ingestMaxJPEG || !bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}) {
				return nil, bad("snapshot_b64 must be a base64 JPEG up to 1 MB")
			}
			jpg = b
		}
		ev := VisionAIEvent{ID: vaiNewID(), TS: ts, Camera: e.Camera, Event: e.Event, Severity: sev, Conf: e.Conf,
			Detail: e.Detail, Attrs: attrs, ClientID: e.ClientID, Source: source}
		if len(jpg) > 0 {
			ev.Snapshot = ev.ID + ".jpg"
		}
		out = append(out, readyEvent{ev, jpg})
	}
	return out, nil
}

// ─── repeat protection ───

var vaiSeen = struct {
	mu     sync.Mutex
	set    map[string]struct{}
	order  []string
	loaded bool
}{set: map[string]struct{}{}}

const seenCap = 20000

// vaiMarkSeen returns true if the id was already stored. It loads the last two days from disk the first time.
func vaiMarkSeen(id string) bool {
	if id == "" {
		return false
	}
	s := &vaiSeen
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		s.loaded = true
		for _, ev := range vaiReadRange(time.Now().Add(-48*time.Hour), time.Now().Add(time.Hour)) {
			if ev.ClientID != "" {
				s.set[ev.ClientID] = struct{}{}
				s.order = append(s.order, ev.ClientID)
			}
		}
	}
	if _, dup := s.set[id]; dup {
		return true
	}
	s.set[id] = struct{}{}
	s.order = append(s.order, id)
	if len(s.order) > seenCap {
		for _, old := range s.order[:len(s.order)-seenCap] {
			delete(s.set, old)
		}
		s.order = append([]string(nil), s.order[len(s.order)-seenCap:]...)
	}
	return false
}

func vaiResetSeen() {
	vaiSeen.mu.Lock()
	vaiSeen.set, vaiSeen.order, vaiSeen.loaded = map[string]struct{}{}, nil, false
	vaiSeen.mu.Unlock()
}

// storeIngest writes the events. Returns how many were stored and how many were repeats.
func storeIngest(ready []readyEvent) (stored, dup int, err error) {
	for _, r := range ready {
		if vaiMarkSeen(r.ev.ClientID) {
			dup++
			continue
		}
		if err := vaiStoreEvent(r.ev, r.jpg); err != nil {
			return stored, dup, err
		}
		stored++
		if r.ev.Severity != "info" && VisionAIOnEvent != nil { // warnings/criticals raise the same alerts as local detections
			go VisionAIOnEvent(r.ev)
		}
	}
	return stored, dup, nil
}

func readIngestBody(w http.ResponseWriter, r *http.Request) ([]ingestEvent, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ingestMaxBody))
	if err != nil {
		return nil, errors.New("request too large (8 MB max) or unreadable")
	}
	return parseIngest(body)
}

// apiAIIngest: the loopback (owner) route. The outside route with an API key is in public_server.go.
func apiAIIngest(w http.ResponseWriter, r *http.Request) {
	evs, err := readIngestBody(w, r)
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	ready, err := prepareIngest(evs, "ingest:local", time.Now())
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	n, d, err := storeIngest(ready)
	if err != nil {
		writeJSON(w, errBody("could not store: "+err.Error()))
		return
	}
	writeJSON(w, map[string]interface{}{"status": "ok", "stored": n, "duplicates": d})
}

// ─── reading by time range ───

// vaiReadRange returns events with start <= TS < end, oldest first.
func vaiReadRange(start, end time.Time) []VisionAIEvent {
	var out []VisionAIEvent
	for d := start.UTC().AddDate(0, 0, -1); !d.After(end.UTC().AddDate(0, 0, 1)); d = d.AddDate(0, 0, 1) {
		data, err := os.ReadFile(filepath.Join(vaiStorageDir(), "events-"+d.Format("2006-01-02")+".jsonl"))
		if err != nil {
			continue
		}
		for _, line := range bytes.Split(data, []byte{'\n'}) {
			if len(line) == 0 {
				continue
			}
			var ev VisionAIEvent
			if json.Unmarshal(line, &ev) == nil && !ev.TS.Before(start) && ev.TS.Before(end) {
				out = append(out, ev)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TS.Before(out[j].TS) })
	return out
}

// ─── the safe query ───

var askPeriods = []string{"today", "yesterday", "last_hour", "last_24_hours", "last_7_days", "this_month", "all"}
var askGroups = []string{"class", "direction", "gate", "camera", "load_state", "event", "hour", "day"}

type askArgs struct {
	Op       string
	Event    string
	Camera   string
	Period   string
	DateFrom string
	DateTo   string
	GroupBy  string
	Limit    int
	Attrs    map[string]string // class, direction, gate, load_state, plate
}

type askRow struct {
	ID       string            `json:"id"`
	TS       string            `json:"ts"`
	Camera   string            `json:"camera"`
	Event    string            `json:"event"`
	Attrs    map[string]string `json:"attrs,omitempty"`
	Snapshot string            `json:"snapshot,omitempty"`
}

type askResult struct {
	Op      string            `json:"op"`
	Filters map[string]string `json:"filters"`
	From    string            `json:"from"`
	Until   string            `json:"until"`
	Total   int               `json:"total"`
	Groups  map[string]int    `json:"groups,omitempty"`
	Rows    []askRow          `json:"rows,omitempty"`
	Note    string            `json:"note,omitempty"`
}

var askAliases = map[string]string{
	"lorry": "truck", "trucks": "truck", "cars": "car", "buses": "bus", "bikes": "motorcycle", "bike": "motorcycle",
	"motorbike": "motorcycle", "two_wheeler": "motorcycle", "exited": "exit", "exiting": "exit", "out": "exit",
	"entered": "entry", "entering": "entry", "enter": "entry", "in": "entry", "people": "person", "persons": "person",
}

func normWord(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer(" ", "_", "-", "_").Replace(s)
	if a, ok := askAliases[s]; ok {
		return a
	}
	return s
}

func oneOf(v string, set []string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

func askPeriodRange(a askArgs, now time.Time, loc *time.Location) (time.Time, time.Time, string, error) {
	now = now.In(loc)
	mid := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	if a.DateFrom != "" || a.DateTo != "" {
		start, end := time.Date(2000, 1, 1, 0, 0, 0, 0, loc), now.Add(time.Second)
		var err error
		if a.DateFrom != "" {
			if start, err = time.ParseInLocation("2006-01-02", a.DateFrom, loc); err != nil {
				return start, end, "", errors.New("date_from must look like YYYY-MM-DD")
			}
		}
		if a.DateTo != "" {
			t, err := time.ParseInLocation("2006-01-02", a.DateTo, loc)
			if err != nil {
				return start, end, "", errors.New("date_to must look like YYYY-MM-DD")
			}
			end = t.AddDate(0, 0, 1)
		}
		if !end.After(start) {
			return start, end, "", errors.New("date_to is before date_from")
		}
		return start, end, a.DateFrom + ".." + a.DateTo, nil
	}
	p := a.Period
	if p == "" {
		p = "today"
	}
	switch p {
	case "today":
		return mid, mid.AddDate(0, 0, 1), p, nil
	case "yesterday":
		return mid.AddDate(0, 0, -1), mid, p, nil
	case "last_hour":
		return now.Add(-time.Hour), now.Add(time.Second), p, nil
	case "last_24_hours":
		return now.Add(-24 * time.Hour), now.Add(time.Second), p, nil
	case "last_7_days":
		return mid.AddDate(0, 0, -6), mid.AddDate(0, 0, 1), p, nil
	case "this_month":
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc), mid.AddDate(0, 0, 1), p, nil
	case "all":
		return time.Date(2000, 1, 1, 0, 0, 0, 0, loc), now.AddDate(0, 0, 1), p, nil
	}
	return mid, mid, "", fmt.Errorf("period must be one of: %s", strings.Join(askPeriods, ", "))
}

const tsFmt = "2006-01-02 15:04:05"

func runAskQuery(a askArgs, now time.Time, loc *time.Location) (*askResult, error) {
	if a.Op == "" {
		a.Op = "count"
	}
	if a.Op != "count" && a.Op != "list" {
		return nil, errors.New("op must be count or list")
	}
	a.GroupBy = normWord(a.GroupBy)
	if a.GroupBy == "object_class" {
		a.GroupBy = "class"
	}
	if a.GroupBy != "" && !oneOf(a.GroupBy, askGroups) {
		return nil, fmt.Errorf("group_by must be one of: %s", strings.Join(askGroups, ", "))
	}
	a.Period = normWord(a.Period)
	if a.Event != "" && !evNameRe.MatchString(normWord(a.Event)) {
		return nil, errors.New("event must be a name like vehicle_cross")
	}
	a.Event = normWord(a.Event)
	if a.Camera != "" && !camNameRe.MatchString(a.Camera) {
		return nil, errors.New("camera has characters that are not allowed")
	}
	if a.Limit <= 0 || a.Limit > 50 {
		a.Limit = 10
	}
	start, end, period, err := askPeriodRange(a, now, loc)
	if err != nil {
		return nil, err
	}
	filt := map[string]string{}
	if a.Event != "" {
		filt["event"] = a.Event
	}
	if a.Camera != "" {
		filt["camera"] = a.Camera
	}
	for k, v := range a.Attrs {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		if !attrKeyRe.MatchString(k) {
			return nil, errors.New("unknown filter " + k)
		}
		switch k {
		case "plate":
			v = strings.ToUpper(strings.ReplaceAll(v, " ", ""))
		default:
			v = normWord(v)
		}
		if k == "class" && v == "vehicle" {
			continue // any kind
		}
		filt[k] = v
	}
	if filt["gate"] != "" && !oneOf(filt["gate"], []string{"entry", "exit"}) {
		return nil, errors.New("gate must be entry or exit")
	}
	if filt["direction"] != "" && !oneOf(filt["direction"], []string{"left_to_right", "right_to_left"}) {
		return nil, errors.New("direction must be left_to_right or right_to_left")
	}
	if filt["load_state"] != "" && !oneOf(filt["load_state"], []string{"loaded", "empty", "unknown"}) {
		return nil, errors.New("load_state must be loaded, empty or unknown")
	}

	res := &askResult{Op: a.Op, Filters: filt, From: start.In(loc).Format(tsFmt), Until: end.In(loc).Format(tsFmt)}
	_ = period
	var hits []VisionAIEvent
	for _, ev := range vaiReadRange(start, end) {
		if matchAsk(ev, filt) {
			hits = append(hits, ev)
		}
	}
	res.Total = len(hits)
	if a.GroupBy != "" {
		res.Groups = map[string]int{}
		for _, ev := range hits {
			res.Groups[groupKey(ev, a.GroupBy, loc)]++
		}
	}
	if a.Op == "list" {
		for i := len(hits) - 1; i >= 0 && len(res.Rows) < a.Limit; i-- {
			ev := hits[i]
			res.Rows = append(res.Rows, askRow{ID: ev.ID, TS: ev.TS.In(loc).Format(tsFmt), Camera: ev.Camera, Event: ev.Event, Attrs: ev.Attrs, Snapshot: ev.Snapshot})
		}
	}
	if res.Total == 0 {
		res.Note = "no matching events in this time range"
	}
	return res, nil
}

func matchAsk(ev VisionAIEvent, f map[string]string) bool {
	for k, v := range f {
		switch k {
		case "event":
			if ev.Event != v {
				return false
			}
		case "camera":
			if ev.Camera != v {
				return false
			}
		case "plate":
			if strings.ToUpper(strings.ReplaceAll(ev.Attrs["plate"], " ", "")) != v {
				return false
			}
		default:
			if normWord(ev.Attrs[k]) != v {
				return false
			}
		}
	}
	return true
}

func groupKey(ev VisionAIEvent, by string, loc *time.Location) string {
	switch by {
	case "event":
		return ev.Event
	case "camera":
		return ev.Camera
	case "hour":
		return ev.TS.In(loc).Format("2006-01-02 15") + ":00"
	case "day":
		return ev.TS.In(loc).Format("2006-01-02")
	}
	if v := ev.Attrs[by]; v != "" {
		return v
	}
	return "unknown"
}

// describeAsk is a plain sentence made by code (no language model): the safe fallback and the evidence line.
func describeAsk(r *askResult) string {
	var parts []string
	keys := make([]string, 0, len(r.Filters))
	for k := range r.Filters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, k+"="+r.Filters[k])
	}
	f := "all events"
	if len(parts) > 0 {
		f = strings.Join(parts, ", ")
	}
	s := fmt.Sprintf("%d event(s) [%s] between %s and %s", r.Total, f, r.From, r.Until)
	if len(r.Groups) > 0 {
		gk := make([]string, 0, len(r.Groups))
		for k := range r.Groups {
			gk = append(gk, k)
		}
		sort.Strings(gk)
		var g []string
		for _, k := range gk {
			g = append(g, fmt.Sprintf("%s: %d", k, r.Groups[k]))
		}
		s += " | " + strings.Join(g, ", ")
	}
	return s
}
