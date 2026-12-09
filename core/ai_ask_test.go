package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var ist = time.FixedZone("IST", 5*3600+1800)
var askNow = time.Date(2026, 12, 10, 15, 0, 0, 0, ist)

func ts(day string, hm string) string { return day + "T" + hm + ":00+05:30" }

// seed stores events through the same path a remote machine uses.
func seed(t *testing.T, rows ...ingestEvent) {
	t.Helper()
	vaiResetSeen()
	ready, err := prepareIngest(rows, "ingest:test", askNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := storeIngest(ready); err != nil {
		t.Fatal(err)
	}
}

func vc(day, hm, class, gate, load string) ingestEvent {
	a := map[string]string{"class": class, "direction": "left_to_right"}
	if gate != "" {
		a["gate"] = gate
	}
	if load != "" {
		a["load_state"] = load
	}
	return ingestEvent{Camera: "gate1", Event: "vehicle_cross", TS: ts(day, hm), Attrs: a}
}

func seeded(t *testing.T) {
	useTempDirs(t)
	seed(t,
		vc("2026-12-10", "08:10", "truck", "exit", "loaded"),
		vc("2026-12-10", "09:30", "truck", "exit", "loaded"),
		vc("2026-12-10", "09:45", "truck", "exit", "empty"),
		vc("2026-12-10", "10:05", "truck", "entry", "empty"),
		vc("2026-12-10", "11:00", "car", "entry", ""),
		vc("2026-12-09", "14:00", "truck", "exit", "loaded"),
		vc("2026-12-09", "23:50", "truck", "exit", "loaded"), // IST 23:50 = 18:20 UTC: same UTC day, still "yesterday" in IST
		vc("2026-12-10", "00:20", "bus", "exit", ""),         // IST 00:20 = 18:50 UTC on the 9th: must count as TODAY in IST
	)
}

func q(t *testing.T, a askArgs) *askResult {
	t.Helper()
	r, err := runAskQuery(a, askNow, ist)
	if err != nil {
		t.Fatalf("%+v: %v", a, err)
	}
	return r
}

func TestQueryCountsAndTimezone(t *testing.T) {
	seeded(t)
	if r := q(t, askArgs{Attrs: map[string]string{"class": "truck", "gate": "exit", "load_state": "loaded"}}); r.Total != 2 {
		t.Fatalf("loaded trucks exited today: %d", r.Total)
	}
	if r := q(t, askArgs{Period: "yesterday", Attrs: map[string]string{"class": "truck", "gate": "exit", "load_state": "loaded"}}); r.Total != 2 {
		t.Fatalf("yesterday: %d", r.Total)
	}
	if r := q(t, askArgs{Attrs: map[string]string{"class": "bus"}}); r.Total != 1 { // 00:20 IST is today in IST although it is "yesterday" in UTC
		t.Fatalf("a bus at 00:20 IST must be TODAY: %d", r.Total)
	}
	if r := q(t, askArgs{Attrs: map[string]string{"class": "vehicle"}}); r.Total != 6 {
		t.Fatalf("any vehicle today: %d", r.Total)
	}
	if r := q(t, askArgs{Attrs: map[string]string{"class": "Lorry", "gate": "exited"}}); r.Total != 3 {
		t.Fatalf("aliases: %d", r.Total)
	}
	if r := q(t, askArgs{Period: "last_7_days", Attrs: map[string]string{"class": "truck"}}); r.Total != 6 {
		t.Fatalf("week: %d", r.Total)
	}
	if r := q(t, askArgs{DateFrom: "2026-12-09", DateTo: "2026-12-09"}); r.Total != 2 {
		t.Fatalf("one date: %d", r.Total)
	}
	g := q(t, askArgs{GroupBy: "hour"})
	if g.Groups["2026-12-10 09:00"] != 2 || g.Groups["2026-12-10 00:00"] != 1 {
		t.Fatalf("groups: %v", g.Groups)
	}
	if c := q(t, askArgs{GroupBy: "class"}); c.Groups["truck"] != 4 || c.Groups["car"] != 1 {
		t.Fatalf("by class: %v", c.Groups)
	}
	l := q(t, askArgs{Op: "list", Limit: 2})
	if len(l.Rows) != 2 || l.Rows[0].TS != "2026-12-10 11:00:00" {
		t.Fatalf("list newest first: %+v", l.Rows)
	}
	if r := q(t, askArgs{Attrs: map[string]string{"class": "spaceship"}}); r.Total != 0 || r.Note == "" {
		t.Fatalf("unknown class gives 0 and a note: %+v", r)
	}
}

func TestQueryRejectsBadInput(t *testing.T) {
	seeded(t)
	bad := []askArgs{
		{Op: "delete"}, {Period: "tomorrow"}, {DateFrom: "10/12/2026"}, {GroupBy: "id; DROP TABLE x"},
		{Camera: "x' OR '1'='1"}, {Event: "a;b"}, {Attrs: map[string]string{"gate": "sideways"}},
		{Attrs: map[string]string{"direction": "up"}}, {Attrs: map[string]string{"Bad Key": "x"}},
		{DateFrom: "2026-12-10", DateTo: "2026-12-01"},
	}
	for _, a := range bad {
		if _, err := runAskQuery(a, askNow, ist); err == nil {
			t.Errorf("should be rejected: %+v", a)
		}
	}
}

// ── ingest ──

func TestIngestValidationAndRepeats(t *testing.T) {
	useTempDirs(t)
	vaiResetSeen()
	now := time.Now() // repeat protection reloads the last two days from disk, so use the real clock here
	big := base64.StdEncoding.EncodeToString(append([]byte{0xFF, 0xD8, 0xFF}, make([]byte, ingestMaxJPEG)...))
	cases := map[string]ingestEvent{
		"camera":    {Camera: "bad cam!", Event: "vehicle_cross"},
		"event":     {Camera: "gate1", Event: "Vehicle Cross"},
		"severity":  {Camera: "gate1", Event: "x1", Severity: "loud"},
		"conf":      {Camera: "gate1", Event: "x1", Conf: 2},
		"future":    {Camera: "gate1", Event: "x1", TS: now.Add(time.Hour).Format(time.RFC3339)},
		"old":       {Camera: "gate1", Event: "x1", TS: now.AddDate(0, 0, -200).Format(time.RFC3339)},
		"badts":     {Camera: "gate1", Event: "x1", TS: "yesterday"},
		"attrkey":   {Camera: "gate1", Event: "x1", Attrs: map[string]string{"Bad": "x"}},
		"attrvalue": {Camera: "gate1", Event: "x1", Attrs: map[string]string{"plate": strings.Repeat("A", 80)}},
		"notjpeg":   {Camera: "gate1", Event: "x1", SnapshotB64: base64.StdEncoding.EncodeToString([]byte("hello"))},
		"bigjpeg":   {Camera: "gate1", Event: "x1", SnapshotB64: big},
		"clientid":  {Camera: "gate1", Event: "x1", ClientID: "has space"},
	}
	for name, e := range cases {
		if _, err := prepareIngest([]ingestEvent{e}, "t", now); err == nil {
			t.Errorf("%s: should be rejected", name)
		}
	}
	// one bad event in a batch -> NOTHING is stored
	if _, err := prepareIngest([]ingestEvent{{Camera: "gate1", Event: "ok_event"}, {Camera: "!!", Event: "ok_event"}}, "t", now); err == nil {
		t.Fatal("a bad event must reject the whole batch")
	}
	jpg := base64.StdEncoding.EncodeToString([]byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3})
	e := ingestEvent{Camera: "gate1", Event: "vehicle_cross", ClientID: "run1-7", Attrs: map[string]string{"class": "truck"}, SnapshotB64: jpg}
	r1, _ := prepareIngest([]ingestEvent{e}, "t", now)
	n, d, _ := storeIngest(r1)
	r2, _ := prepareIngest([]ingestEvent{e}, "t", now) // a retry after a timeout
	n2, d2, _ := storeIngest(r2)
	if n != 1 || d != 0 || n2 != 0 || d2 != 1 {
		t.Fatalf("retry must not double count: %d %d %d %d", n, d, n2, d2)
	}
	vaiResetSeen() // after a restart the last two days are re-read from disk
	r3, _ := prepareIngest([]ingestEvent{e}, "t", now)
	if _, d3, _ := storeIngest(r3); d3 != 1 {
		t.Fatal("repeat protection must survive a restart")
	}
	evs := vaiReadRange(now.AddDate(0, 0, -1), now.Add(time.Hour))
	if len(evs) != 1 || evs[0].Snapshot == "" {
		t.Fatalf("stored: %+v", evs)
	}
	if _, err := os.Stat(vaiStorageDir() + "/snapshots/" + evs[0].Snapshot); err != nil {
		t.Fatal("snapshot file missing")
	}
}

func TestIngestWarningRaisesAlert(t *testing.T) {
	useTempDirs(t)
	vaiResetSeen()
	var got int32
	old := VisionAIOnEvent
	VisionAIOnEvent = func(ev VisionAIEvent) { atomic.AddInt32(&got, 1) }
	t.Cleanup(func() { VisionAIOnEvent = old })
	r, _ := prepareIngest([]ingestEvent{
		{Camera: "gate1", Event: "no_helmet", Severity: "warning"}, {Camera: "gate1", Event: "vehicle_cross"}}, "t", askNow)
	storeIngest(r)
	time.Sleep(100 * time.Millisecond)
	if atomic.LoadInt32(&got) != 1 {
		t.Fatalf("only the warning should raise an alert, got %d", got)
	}
}

func TestPublicIngestPermissions(t *testing.T) {
	e := setupPublic(t)
	useTempDirs(t)
	vaiResetSeen()
	e.adminCall(t, "POST", "/v1/public/settings", `{"http_enabled":true}`)
	post := func(secret, body string) (int, string) {
		req, _ := http.NewRequest("POST", e.public.URL+"/public/v1/events", strings.NewReader(body))
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	body := `{"events":[{"camera":"cam1_ch1","event":"vehicle_cross","client_id":"a1","attrs":{"class":"truck"}}]}`
	snapOnly, _ := e.newKey(t, `{"name":"viewer","all_cameras":true}`)
	if c, _ := post(snapOnly, body); c != 403 {
		t.Fatalf("a key without can_ingest must be refused, got %d", c)
	}
	if c, _ := post("", body); c != 401 {
		t.Fatalf("no key: %d", c)
	}
	pc, _ := e.newKey(t, `{"name":"gpu-pc","cameras":["cam1_ch1"],"can_ingest":true,"can_live":false}`)
	if c, b := post(pc, body); c != 200 || !strings.Contains(b, `"stored":1`) {
		t.Fatalf("allowed ingest: %d %s", c, b)
	}
	if c, b := post(pc, body); c != 200 || !strings.Contains(b, `"duplicates":1`) {
		t.Fatalf("repeat: %d %s", c, b)
	}
	if c, _ := post(pc, `{"events":[{"camera":"cam2_ch1","event":"vehicle_cross"}]}`); c != 403 {
		t.Fatalf("a camera outside the key's list must be refused, got %d", c)
	}
	if c, _ := post(pc, `{"events":[{"camera":"cam1_ch1","event":"vehicle_cross"},{"camera":"cam1_ch1","event":"BAD NAME"}]}`); c != 400 {
		t.Fatalf("bad event must be 400, got %d", c)
	}
	evs := vaiReadRange(time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if len(evs) != 1 || !strings.HasPrefix(evs[0].Source, "ingest:gvk_") {
		t.Fatalf("exactly one stored, with its key as the source: %+v", evs)
	}
}

// ── the question loop, with a scripted "model" ──

func scripted(calls []map[string]interface{}, say func(total int) string) askLLM {
	i := 0
	return func(ctx context.Context, msgs []askMsg) (askMsg, error) {
		last := msgs[len(msgs)-1]
		if last.Role == "user" || (last.Role == "tool" && strings.Contains(last.Content, `"error"`)) {
			c := calls[i%len(calls)]
			i++
			return askMsg{Role: "assistant", ToolCalls: []askToolCall{{ID: "c1", Name: "query_events", Args: c}}}, nil
		}
		var res askResult
		json.Unmarshal([]byte(last.Content), &res)
		return askMsg{Role: "assistant", Content: say(res.Total)}, nil
	}
}

func TestAskVerifiesTheNumber(t *testing.T) {
	seeded(t)
	args := map[string]interface{}{"op": "count", "class": "truck", "gate": "exit", "load_state": "loaded"}
	o, err := askQuestion(context.Background(), "loaded trucks out today?", scripted([]map[string]interface{}{args},
		func(n int) string { return fmt.Sprintf("%d loaded trucks exited today.", n) }), askNow, ist, "{}")
	if err != nil || o.Answer != "2 loaded trucks exited today." || !o.Verified {
		t.Fatalf("%+v %v", o, err)
	}
	if !strings.Contains(o.Evidence, "class=truck") || !strings.Contains(o.Evidence, "gate=exit") {
		t.Fatalf("evidence must show the filters: %q", o.Evidence)
	}
	// a wrong number from the model is replaced by the code's sentence
	o, _ = askQuestion(context.Background(), "x", scripted([]map[string]interface{}{args}, func(int) string { return "About 7 trucks." }), askNow, ist, "{}")
	if o.Verified || !strings.HasPrefix(o.Answer, "2 event(s)") {
		t.Fatalf("wrong number must be replaced: %+v", o)
	}
	// a bad argument first, then the model fixes it after seeing the error
	o, _ = askQuestion(context.Background(), "x", scripted([]map[string]interface{}{{"op": "count", "gate": "sideways"}, args},
		func(n int) string { return fmt.Sprintf("%d.", n) }), askNow, ist, "{}")
	if o.Answer != "2." {
		t.Fatalf("recovery: %+v", o)
	}
	// every group's number must be in the sentence
	o, _ = askQuestion(context.Background(), "x", scripted([]map[string]interface{}{{"op": "count", "group_by": "class"}},
		func(n int) string { return fmt.Sprintf("%d vehicles.", n) }), askNow, ist, "{}")
	if o.Verified || !strings.Contains(o.Answer, "truck: 4") {
		t.Fatalf("groups: %+v", o)
	}
	// off-topic: no tool, plain text, no evidence
	o, _ = askQuestion(context.Background(), "capital of France?", func(ctx context.Context, m []askMsg) (askMsg, error) {
		return askMsg{Role: "assistant", Content: "<think>hm</think>I can only answer about camera events."}, nil
	}, askNow, ist, "{}")
	if o.Answer != "I can only answer about camera events." || o.Evidence != "" {
		t.Fatalf("off-topic: %+v", o)
	}
	// a model stuck on a bad call ends with a safe message, not a crash or a loop
	o, err = askQuestion(context.Background(), "x", func(ctx context.Context, m []askMsg) (askMsg, error) {
		return askMsg{Role: "assistant", ToolCalls: []askToolCall{{ID: "c", Name: "query_events", Args: map[string]interface{}{"period": "never"}}}}, nil
	}, askNow, ist, "{}")
	if err != nil || !strings.Contains(o.Answer, "could not") {
		t.Fatalf("stuck: %+v %v", o, err)
	}
}

// ── real wire formats, against fake servers ──

func fakeOllama(t *testing.T, model string, sawThink *int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			fmt.Fprintf(w, `{"models":[{"name":"%s"}]}`, model)
		case "/api/chat":
			var b map[string]interface{}
			json.NewDecoder(r.Body).Decode(&b)
			if _, has := b["think"]; has && sawThink != nil {
				atomic.AddInt32(sawThink, 1)
			}
			msgs := b["messages"].([]interface{})
			last := msgs[len(msgs)-1].(map[string]interface{})
			w.Header().Set("Content-Type", "application/json")
			if last["role"] == "user" {
				fmt.Fprint(w, `{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"query_events","arguments":{"op":"count","class":"truck","gate":"exit","load_state":"loaded"}}}]}}`)
				return
			}
			var res askResult
			json.Unmarshal([]byte(last["content"].(string)), &res)
			json.NewEncoder(w).Encode(map[string]interface{}{"message": map[string]interface{}{"role": "assistant", "content": fmt.Sprintf("%d loaded trucks exited today.", res.Total)}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fakeOpenAI(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"Qwen/Qwen3-30B"}]}`)
		case "/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer llmtok" {
				http.Error(w, "no", 401)
				return
			}
			var b map[string]interface{}
			json.NewDecoder(r.Body).Decode(&b)
			msgs := b["messages"].([]interface{})
			last := msgs[len(msgs)-1].(map[string]interface{})
			if last["role"] == "user" {
				fmt.Fprint(w, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"abc","type":"function","function":{"name":"query_events","arguments":"{\"op\":\"count\",\"class\":\"truck\"}"}}]}}]}`)
				return
			}
			if last["role"] != "tool" || last["tool_call_id"] != "abc" {
				http.Error(w, "tool result must carry tool_call_id", 400)
				return
			}
			var res askResult
			json.Unmarshal([]byte(last["content"].(string)), &res)
			json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{"message": map[string]interface{}{"content": fmt.Sprintf("%d trucks today.", res.Total)}}}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAskOverTheWire(t *testing.T) {
	seeded(t)
	var think int32
	ol := fakeOllama(t, "qwen3:4b", &think)
	o, err := askQuestion(context.Background(), "how many loaded trucks exited today?",
		newAskLLM(VAIComputeTarget{LLMURL: ol.URL}, "qwen3:4b", 5*time.Second), askNow, ist, "{}")
	if err != nil || o.Answer != "2 loaded trucks exited today." || !o.Verified || think == 0 {
		t.Fatalf("ollama: %+v %v think=%d", o, err, think)
	}
	oa := fakeOpenAI(t)
	o, err = askQuestion(context.Background(), "trucks?",
		newAskLLM(VAIComputeTarget{LLMURL: oa.URL, LLMAPI: "openai", LLMToken: "llmtok"}, "Qwen/Qwen3-30B", 5*time.Second), askNow, ist, "{}")
	if err != nil || o.Answer != "4 trucks today." {
		t.Fatalf("openai: %+v %v", o, err)
	}
	// server down -> a clear error, not a hang
	_, err = askQuestion(context.Background(), "x", newAskLLM(VAIComputeTarget{LLMURL: "http://127.0.0.1:1"}, "m", 2*time.Second), askNow, ist, "{}")
	if err == nil || !strings.Contains(err.Error(), "cannot reach the question model") {
		t.Fatalf("down: %v", err)
	}
}

// ── compute switch ──

func TestComputeSwitchPicksProviders(t *testing.T) {
	c := VAIConfig{Compute: &VAIComputeCfg{Mode: "remote", FallbackToLocal: true,
		Local:  VAIComputeTarget{WorkerURL: "http://127.0.0.1:8800", Token: "lt"},
		Remote: VAIComputeTarget{WorkerURL: "http://192.168.1.50:8800", Token: "rt"}}}
	o, err := applyCompute(c)
	if err != nil || o.Provider != "compute-remote" || o.Fallback != "compute-local" || len(o.Providers) != 2 {
		t.Fatalf("remote: %+v %v", o, err)
	}
	c.Compute.Mode = "local"
	if o, _ := applyCompute(c); o.Provider != "compute-local" || o.Fallback != "" {
		t.Fatalf("local: %+v", o)
	}
	c.Provider = "mine" // an explicit provider always wins
	if o, _ := applyCompute(c); o.Provider != "mine" {
		t.Fatalf("explicit: %+v", o)
	}
	for _, bad := range []*VAIComputeCfg{{Mode: "cloud"}, {Remote: VAIComputeTarget{WorkerURL: "192.168.1.5:8800"}},
		{Local: VAIComputeTarget{LLMURL: "ftp://x"}}, {Local: VAIComputeTarget{LLMAPI: "grpc"}}, {AskTimeoutSec: 9999},
		{Remote: VAIComputeTarget{WorkerURL: "http://user:pw@host:1"}}} {
		if _, err := applyCompute(VAIConfig{Compute: bad}); err == nil {
			t.Errorf("should be rejected: %+v", bad)
		}
	}
	// the manager really builds the providers
	if err := (&vaiManager{}).setConfig(c); err != nil {
		t.Fatal(err)
	}
}

func TestComputeAPITokensNeverReturnedAndFileKept(t *testing.T) {
	srv, _ := setup(t)
	useTempDirs(t)
	os.WriteFile(aiConfigFile(), []byte(`{"enabled":true,"interval_sec":3,"rules":[{"event":"fire","labels":["fire"]}]}`), 0600)
	ol := fakeOllama(t, "qwen3:4b", nil)
	wk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"worker":"pc","engines":["rtdetr","qwen3-vl"]}`)
	}))
	t.Cleanup(wk.Close)

	body := fmt.Sprintf(`{"mode":"remote","remote":{"worker_url":%q,"token":"SECRETTOKEN","llm_url":%q},"ask_model":"qwen3:4b","fallback_to_local":true}`, wk.URL, ol.URL)
	if _, m := call(t, srv, "POST", "/v1/ai/compute", body, true); m["status"] != "ok" {
		t.Fatalf("save: %v", m)
	}
	data, _ := os.ReadFile(aiConfigFile())
	if !strings.Contains(string(data), `"interval_sec": 3`) || !strings.Contains(string(data), `"fire"`) {
		t.Fatalf("the other settings in the file must be kept: %s", data)
	}
	if st, _ := os.Stat(aiConfigFile()); st.Mode().Perm() != 0600 {
		t.Fatalf("file mode %v", st.Mode())
	}
	req, _ := http.NewRequest("GET", srv.URL+"/v1/ai/compute", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, _ := http.DefaultClient.Do(req)
	raw, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(raw), "SECRETTOKEN") || !strings.Contains(string(raw), `"token_set":true`) {
		t.Fatalf("token must never come back: %s", raw)
	}
	// saving again with no token keeps the saved one
	call(t, srv, "POST", "/v1/ai/compute", fmt.Sprintf(`{"remote":{"worker_url":%q,"llm_url":%q}}`, wk.URL, ol.URL), true)
	if d, _ := os.ReadFile(aiConfigFile()); !strings.Contains(string(d), "SECRETTOKEN") {
		t.Fatal("an empty token in the request must keep the saved one")
	}
	if _, m := call(t, srv, "POST", "/v1/ai/compute", `{"mode":"cloud"}`, true); m["status"] != "error" {
		t.Fatal("bad mode must be refused")
	}
	// test button
	_, m := call(t, srv, "POST", "/v1/ai/compute/test", `{"mode":"remote"}`, true)
	w, l := m["worker"].(map[string]interface{}), m["llm"].(map[string]interface{})
	if w["ok"] != true || l["ok"] != true || l["model_present"] != true {
		t.Fatalf("test: %v", m)
	}
	_, m = call(t, srv, "POST", "/v1/ai/compute/test", `{"mode":"local"}`, true) // nothing set for local
	if m["worker"].(map[string]interface{})["ok"] != false {
		t.Fatalf("local is not set: %v", m)
	}
}

func TestAskEndpointEndToEnd(t *testing.T) {
	srv, _ := setup(t)
	seeded(t)
	if _, m := call(t, srv, "POST", "/v1/ai/ask", `{"question":"hi"}`, true); m["status"] != "error" {
		t.Fatal("must say compute is not set up yet")
	}
	ol := fakeOllama(t, "qwen3:4b", nil)
	call(t, srv, "POST", "/v1/ai/compute", fmt.Sprintf(`{"mode":"local","local":{"llm_url":%q},"ask_model":"qwen3:4b"}`, ol.URL), true)
	if c, _ := call(t, srv, "POST", "/v1/ai/ask", `{"question":"x"}`, false); c != 401 {
		t.Fatalf("ask needs the token: %d", c)
	}
	old := askLocation
	_ = old
	_, m := call(t, srv, "POST", "/v1/ai/ask", `{"question":"how many loaded trucks exited today?"}`, true)
	a, _ := m["answer"].(map[string]interface{})
	if m["status"] != "ok" || a == nil {
		t.Fatalf("%v", m)
	}
	// the fake server answers with the DB's number for whatever "today" is on this machine: it must be a real, verified answer
	if a["verified"] != true || a["model"] != "qwen3:4b" || a["mode"] != "local" || !strings.Contains(a["evidence"].(string), "load_state=loaded") {
		t.Fatalf("%v", a)
	}
	if _, m := call(t, srv, "POST", "/v1/ai/ask", `{"question":""}`, true); m["status"] != "error" {
		t.Fatal("empty question")
	}
	if _, m := call(t, srv, "POST", "/v1/ai/ask", `{"question":"`+strings.Repeat("a", 600)+`"}`, true); m["status"] != "error" {
		t.Fatal("long question")
	}
}
