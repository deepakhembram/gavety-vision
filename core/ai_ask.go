package main

// ai_ask.go - "how many loaded trucks exited today?"
//
//   question -> language model (local or remote, ollama or openai-style) -> it picks the FILTERS of one fixed
//   query -> the app runs that query on its own event files -> exact number -> short answer
//
// The model never counts and never sees files. If its sentence does not contain the number the query
// returned, the sentence is replaced by one made by code. Every answer carries an evidence line.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type askToolCall struct {
	ID   string
	Name string
	Args map[string]interface{}
}

type askMsg struct {
	Role       string // system | user | assistant | tool
	Content    string
	ToolCalls  []askToolCall
	ToolCallID string
	ToolName   string
}

type askLLM func(ctx context.Context, msgs []askMsg) (askMsg, error)

var askToolDef = map[string]interface{}{
	"type": "function",
	"function": map[string]interface{}{
		"name": "query_events",
		"description": "Look up what the cameras saw. Use it for EVERY question about counts, times, vehicles, people or events. " +
			"Never answer such a question from memory.",
		"parameters": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"op":         map[string]interface{}{"type": "string", "enum": []string{"count", "list"}, "description": "count = how many; list = show the latest matching events"},
				"event":      map[string]interface{}{"type": "string", "description": "kind of event, e.g. vehicle_cross, no_helmet. Leave out unless the user asks for a kind"},
				"class":      map[string]interface{}{"type": "string", "description": "car, truck, bus, motorcycle, bicycle, person or vehicle (= any)"},
				"direction":  map[string]interface{}{"type": "string", "enum": []string{"left_to_right", "right_to_left"}},
				"gate":       map[string]interface{}{"type": "string", "enum": []string{"entry", "exit"}, "description": "entry = came in, exit = went out"},
				"load_state": map[string]interface{}{"type": "string", "enum": []string{"loaded", "empty", "unknown"}},
				"plate":      map[string]interface{}{"type": "string", "description": "number plate, only if the user gave one"},
				"camera":     map[string]interface{}{"type": "string", "description": "camera name, only if the user named one"},
				"period":     map[string]interface{}{"type": "string", "enum": askPeriods},
				"date_from":  map[string]interface{}{"type": "string", "description": "YYYY-MM-DD, only for a specific date or range"},
				"date_to":    map[string]interface{}{"type": "string", "description": "YYYY-MM-DD, inclusive"},
				"group_by":   map[string]interface{}{"type": "string", "enum": askGroups, "description": "split the count, e.g. by hour or class"},
			},
			"required": []string{"op"},
		},
	},
}

const askSystem = `You answer questions about CCTV events for a factory, mine or road.
Rules:
- For any question about counts, times, vehicles, people or events, call the tool query_events. Never guess a number.
- Pick the filters from the question. Leave a filter out if the user did not ask for it.
- If the user says nothing about the time, use period "today".
- Reply in the same language as the question, in one or two short sentences, and quote the number from the tool result.
- If the tool returns an error, fix the arguments and call it again.
- If the question is not about the cameras' events, say you can only answer about camera events.
Now: %s. Data available: %s.`

// ─── clients ───

func llmBase(t VAIComputeTarget) string { return strings.TrimRight(t.LLMURL, "/") }

func newAskLLM(t VAIComputeTarget, model string, timeout time.Duration) askLLM {
	cl := &http.Client{Timeout: timeout}
	if t.LLMAPI == "openai" {
		return func(ctx context.Context, msgs []askMsg) (askMsg, error) { return openaiChat(ctx, cl, t, model, msgs) }
	}
	return func(ctx context.Context, msgs []askMsg) (askMsg, error) { return ollamaChat(ctx, cl, t, model, msgs) }
}

func llmPost(ctx context.Context, cl *http.Client, url, bearer string, body interface{}) ([]byte, int, error) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("cannot reach the question model: %s", shortErr(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return raw, resp.StatusCode, nil
}

func ollamaChat(ctx context.Context, cl *http.Client, t VAIComputeTarget, model string, msgs []askMsg) (askMsg, error) {
	var wire []map[string]interface{}
	for _, m := range msgs {
		w := map[string]interface{}{"role": m.Role, "content": m.Content}
		if len(m.ToolCalls) > 0 {
			var tcs []map[string]interface{}
			for _, c := range m.ToolCalls {
				tcs = append(tcs, map[string]interface{}{"function": map[string]interface{}{"name": c.Name, "arguments": c.Args}})
			}
			w["tool_calls"] = tcs
		}
		if m.Role == "tool" {
			w["tool_name"] = m.ToolName
		}
		wire = append(wire, w)
	}
	body := map[string]interface{}{"model": model, "messages": wire, "tools": []interface{}{askToolDef}, "stream": false,
		"think": false, "keep_alive": "5m", "options": map[string]interface{}{"temperature": 0, "num_ctx": 4096}}
	var raw []byte
	var code int
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		raw, code, err = llmPost(ctx, cl, llmBase(t)+"/api/chat", t.LLMToken, body)
		if err != nil {
			return askMsg{}, err
		}
		if code == 400 && strings.Contains(strings.ToLower(string(raw)), "think") {
			delete(body, "think") // an older Ollama that does not know "think"
			continue
		}
		break
	}
	if code != 200 {
		return askMsg{}, fmt.Errorf("question model said HTTP %d: %s (is the model installed? ollama pull %s)", code, trim(string(raw), 200), model)
	}
	var v struct {
		Message struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Function struct {
					Name      string                 `json:"name"`
					Arguments map[string]interface{} `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return askMsg{}, fmt.Errorf("bad reply from the question model")
	}
	out := askMsg{Role: "assistant", Content: v.Message.Content}
	for i, c := range v.Message.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, askToolCall{ID: "call_" + strconv.Itoa(i), Name: c.Function.Name, Args: c.Function.Arguments})
	}
	return out, nil
}

func openaiChat(ctx context.Context, cl *http.Client, t VAIComputeTarget, model string, msgs []askMsg) (askMsg, error) {
	var wire []map[string]interface{}
	for _, m := range msgs {
		w := map[string]interface{}{"role": m.Role, "content": m.Content}
		if len(m.ToolCalls) > 0 {
			var tcs []map[string]interface{}
			for _, c := range m.ToolCalls {
				a, _ := json.Marshal(c.Args)
				tcs = append(tcs, map[string]interface{}{"id": c.ID, "type": "function", "function": map[string]interface{}{"name": c.Name, "arguments": string(a)}})
			}
			w["tool_calls"] = tcs
		}
		if m.Role == "tool" {
			w["tool_call_id"] = m.ToolCallID
		}
		wire = append(wire, w)
	}
	body := map[string]interface{}{"model": model, "messages": wire, "tools": []interface{}{askToolDef}, "temperature": 0,
		"max_tokens": 400, "chat_template_kwargs": map[string]interface{}{"enable_thinking": false}}
	raw, code, err := llmPost(ctx, cl, llmBase(t)+"/v1/chat/completions", t.LLMToken, body)
	if err != nil {
		return askMsg{}, err
	}
	if code != 200 {
		return askMsg{}, fmt.Errorf("question model said HTTP %d: %s", code, trim(string(raw), 200))
	}
	var v struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || len(v.Choices) == 0 {
		return askMsg{}, fmt.Errorf("bad reply from the question model")
	}
	m := v.Choices[0].Message
	out := askMsg{Role: "assistant", Content: m.Content}
	for i, c := range m.ToolCalls {
		args := map[string]interface{}{}
		json.Unmarshal([]byte(c.Function.Arguments), &args)
		id := c.ID
		if id == "" {
			id = "call_" + strconv.Itoa(i)
		}
		out.ToolCalls = append(out.ToolCalls, askToolCall{ID: id, Name: c.Function.Name, Args: args})
	}
	return out, nil
}

func trim(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ─── the loop ───

type askOutcome struct {
	Answer   string     `json:"answer"`
	Evidence string     `json:"evidence"`
	Query    *askResult `json:"query,omitempty"`
	Verified bool       `json:"verified"` // true = the model's own sentence contained the exact number
	Model    string     `json:"model"`
	Mode     string     `json:"mode"`
}

var thinkRe = regexp.MustCompile(`(?s)<think>.*?</think>`)
var numRe = regexp.MustCompile(`\d+`)

func numbersIn(s string) map[int]bool {
	out := map[int]bool{}
	for _, m := range numRe.FindAllString(strings.ReplaceAll(s, ",", ""), -1) {
		if n, err := strconv.Atoi(m); err == nil {
			out[n] = true
		}
	}
	return out
}

func argsToAsk(m map[string]interface{}) (askArgs, error) {
	str := func(k string) string {
		if v, ok := m[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
		return ""
	}
	a := askArgs{Op: str("op"), Event: str("event"), Camera: str("camera"), Period: str("period"), DateFrom: str("date_from"),
		DateTo: str("date_to"), GroupBy: str("group_by"), Attrs: map[string]string{}}
	if v, ok := m["limit"]; ok && v != nil {
		f, err := strconv.ParseFloat(fmt.Sprint(v), 64)
		if err != nil {
			return a, fmt.Errorf("limit must be a number")
		}
		a.Limit = int(f)
	}
	for _, k := range []string{"class", "direction", "gate", "load_state", "plate"} {
		if v := str(k); v != "" {
			a.Attrs[k] = v
		}
	}
	if v := str("object_class"); v != "" && a.Attrs["class"] == "" { // a model may use the longer name
		a.Attrs["class"] = v
	}
	return a, nil
}

// askQuestion runs the whole loop. `llm` is injectable, so tests need no real model.
func askQuestion(ctx context.Context, question string, llm askLLM, now time.Time, loc *time.Location, info string) (*askOutcome, error) {
	msgs := []askMsg{{Role: "system", Content: fmt.Sprintf(askSystem, now.In(loc).Format("Monday 2006-01-02 15:04"), info)},
		{Role: "user", Content: question}}
	var last *askResult
	for round := 0; round < 4; round++ {
		m, err := llm(ctx, msgs)
		if err != nil {
			return nil, err
		}
		if len(m.ToolCalls) == 0 {
			text := strings.TrimSpace(thinkRe.ReplaceAllString(m.Content, ""))
			if last == nil {
				if text == "" {
					text = "I can only answer questions about the camera events."
				}
				return &askOutcome{Answer: text}, nil
			}
			return verifyAnswer(text, last), nil
		}
		msgs = append(msgs, askMsg{Role: "assistant", Content: m.Content, ToolCalls: m.ToolCalls})
		for _, c := range m.ToolCalls {
			content := ""
			if c.Name != "query_events" {
				content = `{"error":"unknown tool; use query_events"}`
			} else if a, err := argsToAsk(c.Args); err != nil {
				content = errJSON(err)
			} else if res, err := runAskQuery(a, now, loc); err != nil {
				content = errJSON(err)
			} else {
				last = res
				b, _ := json.Marshal(res)
				content = string(b)
			}
			msgs = append(msgs, askMsg{Role: "tool", Content: content, ToolName: c.Name, ToolCallID: c.ID})
		}
	}
	if last != nil {
		return verifyAnswer("", last), nil
	}
	return &askOutcome{Answer: "Sorry, I could not turn that question into a lookup. Try asking it another way."}, nil
}

func errJSON(err error) string {
	b, _ := json.Marshal(map[string]string{"error": err.Error()})
	return string(b)
}

// verifyAnswer: the sentence must carry the database's number (and every group's number). If not, code writes it.
func verifyAnswer(text string, res *askResult) *askOutcome {
	nums := numbersIn(text)
	ok := text != "" && nums[res.Total]
	if ok && len(res.Groups) > 0 {
		for _, n := range res.Groups {
			ok = ok && nums[n]
		}
	}
	ev := describeAsk(res)
	if !ok {
		text = ev
	}
	lines := []string{ev}
	for i, r := range res.Rows {
		if i >= 5 {
			break
		}
		var at []string
		keys := make([]string, 0, len(r.Attrs))
		for k := range r.Attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			at = append(at, k+"="+r.Attrs[k])
		}
		lines = append(lines, fmt.Sprintf("  %s %s %s %s", r.TS, r.Camera, r.Event, strings.Join(at, " ")))
	}
	return &askOutcome{Answer: text, Evidence: strings.Join(lines, "\n"), Query: res, Verified: ok}
}

// ─── data summary shown to the model (cached for a minute) ───

var askInfoCache struct {
	mu   sync.Mutex
	at   time.Time
	text string
}

func askInfo(now time.Time) string {
	c := &askInfoCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < time.Minute && c.text != "" {
		return c.text
	}
	evs := vaiReadRange(now.AddDate(0, 0, -30), now.Add(time.Hour))
	kinds, cams, classes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, e := range evs {
		kinds[e.Event], cams[e.Camera] = true, true
		if c := e.Attrs["class"]; c != "" {
			classes[c] = true
		}
	}
	keys := func(m map[string]bool) []string {
		var o []string
		for k := range m {
			o = append(o, k)
		}
		sort.Strings(o)
		if len(o) > 20 {
			o = o[:20]
		}
		return o
	}
	b, _ := json.Marshal(map[string]interface{}{"events_last_30_days": len(evs), "event_kinds": keys(kinds), "cameras": keys(cams), "classes": keys(classes)})
	c.at, c.text = time.Now(), string(b)
	return c.text
}

// ─── HTTP ───

var askSlots = make(chan struct{}, 2) // a small GPU should not be asked ten things at once

func apiAIAsk(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Question string `json:"question"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil || strings.TrimSpace(in.Question) == "" {
		writeJSON(w, errBody("send {\"question\": \"...\"}"))
		return
	}
	if len(in.Question) > 500 {
		writeJSON(w, errBody("the question is too long (500 characters max)"))
		return
	}
	c, err := readComputeFile()
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	t := c.active()
	if t.LLMURL == "" || c.AskModel == "" {
		writeJSON(w, errBody(fmt.Sprintf("set the %s question-model address and ask_model first (Vision → AI → Compute)", c.mode())))
		return
	}
	select {
	case askSlots <- struct{}{}:
		defer func() { <-askSlots }()
	case <-time.After(10 * time.Second):
		writeJSON(w, errBody("busy answering other questions; try again in a moment"))
		return
	}
	timeout := time.Duration(c.AskTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	loc := askLocation()
	now := time.Now()
	out, err := askQuestion(ctx, in.Question, newAskLLM(t, c.AskModel, timeout), now, loc, askInfo(now))
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	out.Model, out.Mode = c.AskModel, c.mode()
	writeJSON(w, map[string]interface{}{"status": "ok", "answer": out})
}

func askLocation() *time.Location {
	visionAI.mu.Lock()
	tz := visionAI.cfg.Timezone
	visionAI.mu.Unlock()
	if tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			return l
		}
	}
	return time.Local
}
