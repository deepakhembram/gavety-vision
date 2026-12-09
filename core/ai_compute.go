package main

// ai_compute.go - ONE switch for where the AI work runs: "local" (this machine) or "remote" (another
// PC, a cloud GPU, a Kaggle tunnel ...). Two jobs follow the switch:
//   1. picture analysis: the Gavety worker (detectors + Qwen3-VL), called through the existing provider code
//   2. questions ("how many trucks exited today?"): a language model on an Ollama / OpenAI-compatible server
// Model names are plain settings, so a bigger GPU later is a config change, not a code change.
// Stored in vision_ai.json under "compute". Tokens are never sent back to the UI.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type VAIComputeTarget struct {
	WorkerURL string `json:"worker_url"` // Gavety worker: detectors + Qwen3-VL, e.g. http://192.168.1.50:8800
	Token     string `json:"token"`      // worker bearer token (GAVETY_TOKEN on the worker)
	LLMURL    string `json:"llm_url"`    // question model server, e.g. http://192.168.1.50:11434 (Ollama) or :8000 (vLLM)
	LLMAPI    string `json:"llm_api"`    // "ollama" (default) or "openai" (vLLM, llama.cpp server, LM Studio)
	LLMToken  string `json:"llm_token"`  // only if a proxy in front of the LLM server wants one
}

type VAIComputeCfg struct {
	Mode            string           `json:"mode"` // "local" (default) or "remote"
	Local           VAIComputeTarget `json:"local"`
	Remote          VAIComputeTarget `json:"remote"`
	FallbackToLocal bool             `json:"fallback_to_local"` // remote worker down -> try the local one
	AskModel        string           `json:"ask_model"`         // e.g. "qwen3:4b" on a small laptop, a bigger one on a big GPU
	AskTimeoutSec   int              `json:"ask_timeout_sec"`   // default 90
}

func (c *VAIComputeCfg) mode() string {
	if c == nil || c.Mode == "" {
		return "local"
	}
	return c.Mode
}

func (c *VAIComputeCfg) active() VAIComputeTarget {
	if c.mode() == "remote" {
		return c.Remote
	}
	return c.Local
}

func validURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "http" || p.Scheme == "https") && p.Host != "" && p.User == nil
}

func validateCompute(c *VAIComputeCfg) error {
	if c == nil {
		return nil
	}
	if c.Mode != "" && c.Mode != "local" && c.Mode != "remote" {
		return errors.New(`compute.mode must be "local" or "remote"`)
	}
	for name, t := range map[string]VAIComputeTarget{"local": c.Local, "remote": c.Remote} {
		for field, u := range map[string]string{"worker_url": t.WorkerURL, "llm_url": t.LLMURL} {
			if u != "" && !validURL(u) {
				return fmt.Errorf("compute.%s.%s must be a full http:// or https:// address", name, field)
			}
		}
		if t.LLMAPI != "" && t.LLMAPI != "ollama" && t.LLMAPI != "openai" {
			return fmt.Errorf(`compute.%s.llm_api must be "ollama" or "openai"`, name)
		}
	}
	if c.AskTimeoutSec < 0 || c.AskTimeoutSec > 600 {
		return errors.New("compute.ask_timeout_sec must be 0-600")
	}
	return nil
}

// applyCompute turns the compute block into ordinary providers and picks the default one.
// An explicit "provider" in the file, or on a camera, still wins.
func applyCompute(c VAIConfig) (VAIConfig, error) {
	if c.Compute == nil {
		return c, nil
	}
	if err := validateCompute(c.Compute); err != nil {
		return c, err
	}
	provs := append([]VAIProviderCfg(nil), c.Providers...)
	have := map[string]bool{}
	for _, p := range provs {
		have[p.Name] = true
	}
	for name, t := range map[string]VAIComputeTarget{"compute-local": c.Compute.Local, "compute-remote": c.Compute.Remote} {
		if t.WorkerURL != "" && !have[name] {
			provs = append(provs, VAIProviderCfg{Name: name, Type: "http", URL: t.WorkerURL, Token: t.Token, TimeoutSec: 30})
		}
	}
	c.Providers = provs
	mode := c.Compute.mode()
	if c.Provider == "" && ((mode == "local" && c.Compute.Local.WorkerURL != "") || (mode == "remote" && c.Compute.Remote.WorkerURL != "")) {
		c.Provider = "compute-" + mode
	}
	if mode == "remote" && c.Compute.FallbackToLocal && c.Fallback == "" && c.Compute.Local.WorkerURL != "" {
		c.Fallback = "compute-local"
	}
	return c, nil
}

// ─── reading / writing the "compute" block of vision_ai.json ───

func readComputeFile() (*VAIComputeCfg, error) {
	data, err := os.ReadFile(aiConfigFile())
	if err != nil {
		if os.IsNotExist(err) {
			return &VAIComputeCfg{}, nil
		}
		return nil, err
	}
	var c VAIConfig
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	if c.Compute == nil {
		return &VAIComputeCfg{}, nil
	}
	return c.Compute, nil
}

// writeComputeFile replaces only the "compute" key; every other setting in the file is kept as it was.
func writeComputeFile(c *VAIComputeCfg) error {
	raw := map[string]json.RawMessage{}
	if data, err := os.ReadFile(aiConfigFile()); err == nil {
		if err := json.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("vision_ai.json is not valid JSON: %v", err)
		}
	}
	b, _ := json.Marshal(c)
	raw["compute"] = b
	out, _ := json.MarshalIndent(raw, "", "  ")
	if err := os.MkdirAll(filepath.Dir(aiConfigFile()), 0755); err != nil {
		return err
	}
	tmp := aiConfigFile() + ".tmp"
	if err := os.WriteFile(tmp, out, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, aiConfigFile())
}

// maskedTarget is what the UI sees: the addresses, and only whether a token exists.
type maskedTarget struct {
	WorkerURL   string `json:"worker_url"`
	TokenSet    bool   `json:"token_set"`
	LLMURL      string `json:"llm_url"`
	LLMAPI      string `json:"llm_api"`
	LLMTokenSet bool   `json:"llm_token_set"`
}

func mask(t VAIComputeTarget) maskedTarget {
	api := t.LLMAPI
	if api == "" {
		api = "ollama"
	}
	return maskedTarget{t.WorkerURL, t.Token != "", t.LLMURL, api, t.LLMToken != ""}
}

func apiAIComputeGet(w http.ResponseWriter, r *http.Request) {
	c, err := readComputeFile()
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	writeJSON(w, map[string]interface{}{"status": "ok", "compute": map[string]interface{}{
		"mode": c.mode(), "local": mask(c.Local), "remote": mask(c.Remote), "fallback_to_local": c.FallbackToLocal,
		"ask_model": c.AskModel, "ask_timeout_sec": c.AskTimeoutSec}})
}

type computeIn struct {
	Mode            string `json:"mode"`
	Local, Remote   *VAIComputeTarget
	FallbackToLocal *bool  `json:"fallback_to_local"`
	AskModel        string `json:"ask_model"`
	AskTimeoutSec   *int   `json:"ask_timeout_sec"`
}

// merge: an empty token in the request means "keep the saved one".
func mergeTarget(old VAIComputeTarget, in *VAIComputeTarget) VAIComputeTarget {
	if in == nil {
		return old
	}
	n := *in
	if n.Token == "" {
		n.Token = old.Token
	}
	if n.LLMToken == "" {
		n.LLMToken = old.LLMToken
	}
	return n
}

func apiAIComputeSave(w http.ResponseWriter, r *http.Request) {
	var in computeIn
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&in); err != nil {
		writeJSON(w, errBody("bad request"))
		return
	}
	cur, err := readComputeFile()
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	n := *cur
	if in.Mode != "" {
		n.Mode = in.Mode
	}
	n.Local, n.Remote = mergeTarget(cur.Local, in.Local), mergeTarget(cur.Remote, in.Remote)
	if in.FallbackToLocal != nil {
		n.FallbackToLocal = *in.FallbackToLocal
	}
	if in.AskModel != "" {
		n.AskModel = strings.TrimSpace(in.AskModel)
	}
	if in.AskTimeoutSec != nil {
		n.AskTimeoutSec = *in.AskTimeoutSec
	}
	if err := validateCompute(&n); err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	if err := writeComputeFile(&n); err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	writeJSON(w, map[string]interface{}{"status": "ok", "message": "Saved. The picture analysis switches within about 10 seconds; questions use it at once."})
}

// apiAIComputeTest checks the worker and the question model of one mode ("local"/"remote"; default: the active one).
func apiAIComputeTest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode string `json:"mode"`
	}
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in)
	c, err := readComputeFile()
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	if in.Mode == "local" || in.Mode == "remote" {
		c.Mode = in.Mode
	}
	t := c.active()
	cl := &http.Client{Timeout: 8 * time.Second}
	out := map[string]interface{}{"status": "ok", "mode": c.mode()}

	wk := map[string]interface{}{"ok": false}
	if t.WorkerURL == "" {
		wk["error"] = "no worker address set"
	} else {
		t0 := time.Now()
		var h struct {
			OK      bool     `json:"ok"`
			Worker  string   `json:"worker"`
			Engines []string `json:"engines"`
		}
		if err := getJSON(cl, strings.TrimRight(t.WorkerURL, "/")+"/health", "", &h); err != nil {
			wk["error"] = err.Error()
		} else {
			wk["ok"], wk["ms"], wk["engines"] = h.OK, int(time.Since(t0).Milliseconds()), h.Engines
		}
	}
	out["worker"] = wk

	lm := map[string]interface{}{"ok": false}
	if t.LLMURL == "" {
		lm["error"] = "no question-model address set"
	} else {
		t0 := time.Now()
		models, err := listLLMModels(cl, t)
		if err != nil {
			lm["error"] = err.Error()
		} else {
			lm["ok"], lm["ms"] = true, int(time.Since(t0).Milliseconds())
			if len(models) > 30 {
				models = models[:30]
			}
			lm["models"] = models
			if c.AskModel == "" {
				lm["warning"] = "no ask_model chosen yet"
			} else {
				found := false
				for _, m := range models {
					if m == c.AskModel || strings.TrimSuffix(m, ":latest") == c.AskModel {
						found = true
					}
				}
				lm["model_present"] = found
				if !found {
					lm["warning"] = fmt.Sprintf("model %q is not on that server (e.g. run: ollama pull %s)", c.AskModel, c.AskModel)
				}
			}
		}
	}
	out["llm"] = lm
	writeJSON(w, out)
}

func getJSON(cl *http.Client, u, bearer string, v interface{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), cl.Timeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return errors.New("cannot reach it: " + shortErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(v)
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

func listLLMModels(cl *http.Client, t VAIComputeTarget) ([]string, error) {
	base := strings.TrimRight(t.LLMURL, "/")
	if t.LLMAPI == "openai" {
		var v struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := getJSON(cl, base+"/v1/models", t.LLMToken, &v); err != nil {
			return nil, err
		}
		var out []string
		for _, m := range v.Data {
			out = append(out, m.ID)
		}
		return out, nil
	}
	var v struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := getJSON(cl, base+"/api/tags", t.LLMToken, &v); err != nil {
		return nil, err
	}
	var out []string
	for _, m := range v.Models {
		out = append(out, m.Name)
	}
	return out, nil
}
