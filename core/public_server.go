package main

// public_server.go - the PUBLIC API handlers: what an outside app calls with an API key.
//
//   GET  /public/v1/cameras                         the cameras this key may see
//   GET  /public/v1/cameras/{id}/snapshot.jpg       newest frame (key needs can_snapshot)
//   POST /public/v1/cameras/{id}/stream-token       a short-lived, single-use link for live video (key needs can_live)
//   GET  /public/v1/stream/mjpeg?token=...          live MJPEG; the token IS the credential (players cannot send headers)
//
// Rules this file enforces:
//   - the camera's own address and password never leave the box (we only relay Frigate's JPEG frames);
//   - a key sees only its cameras; "lan" keys are refused from outside the LAN; outside callers need
//     internet_enabled, a key marked "any", and direct TLS;
//   - viewer limits (per key / per camera / total) and a session time limit;
//   - repeated wrong keys from one address lock that address out for a while;
//   - every use goes to an audit log, and open streams can be listed and kicked.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	streamTokenTTL = 30 * time.Second
	failWindow     = 5 * time.Minute
	failMax        = 10 // wrong keys per address in failWindow before lock-out (LAN)
	failMaxNet     = 5  // the same, for callers from the internet
	frameCacheTTL  = 150 * time.Millisecond
	auditMaxBytes  = 5 << 20
)

type pubSession struct {
	ID      string    `json:"id"`
	KeyID   string    `json:"key_id"`
	KeyName string    `json:"key_name"`
	Camera  string    `json:"camera"`
	IP      string    `json:"ip"`
	From    string    `json:"from"` // "lan" or "internet"
	Proto   string    `json:"proto"`
	Started time.Time `json:"started"`
	cancel  context.CancelFunc
	reason  string // why it was ended early (kicked / revoked / ...)
}

type pubToken struct {
	keyID   string
	camera  string
	expires time.Time
}

type frameEntry struct {
	mu   sync.Mutex
	data []byte
	at   time.Time
}

type publicServer struct {
	mu       sync.Mutex
	sessions map[string]*pubSession
	tokens   map[string]pubToken
	fails    map[string][]time.Time
	snapHits map[string][]time.Time
	touched  map[string]time.Time
	frames   map[string]*frameEntry

	auditMu sync.Mutex
	client  *http.Client
}

var (
	pubSrv     *publicServer
	pubSrvOnce sync.Once
)

func getPub() *publicServer {
	pubSrvOnce.Do(func() { pubSrv = newPublicServer() })
	return pubSrv
}

func newPublicServer() *publicServer {
	return &publicServer{
		sessions: map[string]*pubSession{}, tokens: map[string]pubToken{},
		fails: map[string][]time.Time{}, snapHits: map[string][]time.Time{},
		touched: map[string]time.Time{}, frames: map[string]*frameEntry{},
		client: &http.Client{Timeout: 8 * time.Second},
	}
}

// ─── who is calling, and from where ───

// isLANAddr: loopback, private (10/8, 172.16/12, 192.168/16, fc00::/7) and link-local addresses.
// Note: we deliberately do NOT trust X-Forwarded-For here; it is a header the caller controls.
func isLANAddr(ip string) bool {
	a := net.ParseIP(ip)
	if a == nil {
		return false
	}
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
}

func originOf(r *http.Request) string { return ciOf(r).Origin }

func protoOf(r *http.Request) string {
	if ciOf(r).HTTPS {
		return "https"
	}
	return "http"
}

func jsonErr(w http.ResponseWriter, code int, msg string, extra map[string]interface{}) {
	body := map[string]interface{}{"error": msg}
	for k, v := range extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body)
}

// ─── audit log ───

func publicAuditFile() string { return filepath.Join(stateDir, "vision_public_audit.jsonl") }

type auditRec struct {
	Time    string `json:"time"`
	Event   string `json:"event"`
	KeyID   string `json:"key_id,omitempty"`
	KeyName string `json:"key_name,omitempty"`
	Camera  string `json:"camera,omitempty"`
	IP      string `json:"ip,omitempty"`
	From    string `json:"from,omitempty"`
	Proto   string `json:"proto,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

func (p *publicServer) audit(rec auditRec) {
	rec.Time = time.Now().UTC().Format(time.RFC3339)
	b, _ := json.Marshal(rec)
	p.auditMu.Lock()
	defer p.auditMu.Unlock()
	os.MkdirAll(stateDir, 0700)
	f := publicAuditFile()
	if st, err := os.Stat(f); err == nil && st.Size() > auditMaxBytes {
		os.Rename(f, f+".1") // keep one older file; the log never grows without bound
	}
	fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer fh.Close()
	fh.Write(append(b, '\n'))
}

func (p *publicServer) auditKey(event string, k PublicKey, cam string, r *http.Request, detail string) {
	p.audit(auditRec{Event: event, KeyID: k.ID, KeyName: k.Name, Camera: cam, IP: ciOf(r).IP,
		From: originOf(r), Proto: protoOf(r), Detail: detail})
}

// readAudit returns the newest records first, optionally filtered.
func readPublicAudit(limit int, keyID, camera string) []auditRec {
	var all []auditRec
	for _, f := range []string{publicAuditFile() + ".1", publicAuditFile()} {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if line == "" {
				continue
			}
			var rec auditRec
			if json.Unmarshal([]byte(line), &rec) != nil {
				continue
			}
			if keyID != "" && rec.KeyID != keyID {
				continue
			}
			if camera != "" && rec.Camera != camera {
				continue
			}
			all = append(all, rec)
		}
	}
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	if len(all) > limit {
		all = all[:limit]
	}
	return all
}

// ─── lock-out after repeated wrong keys ───

// lockedOut reports whether this address has too many recent failures.
func (p *publicServer) lockedOut(ip, origin string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	recent := p.fails[ip][:0]
	for _, t := range p.fails[ip] {
		if now.Sub(t) < failWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 {
		delete(p.fails, ip)
	} else {
		p.fails[ip] = recent
	}
	if origin == "internet" {
		return len(recent) >= failMaxNet
	}
	return len(recent) >= failMax
}

func (p *publicServer) noteFail(ip string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.fails) > 5000 { // an address-spraying attacker must not grow memory forever
		p.fails = map[string][]time.Time{}
	}
	p.fails[ip] = append(p.fails[ip], time.Now())
}

// ─── authentication ───

// authenticate checks the bearer key, where the caller is, and (if given) the permission.
// On failure it has already written the reply and returns ok=false.
func (p *publicServer) authenticate(w http.ResponseWriter, r *http.Request, perm string) (PublicKey, bool) {
	ip := ciOf(r).IP
	if p.lockedOut(ip, originOf(r)) {
		p.audit(auditRec{Event: "locked_out", IP: ip, From: originOf(r), Proto: protoOf(r)})
		w.Header().Set("Retry-After", "300")
		jsonErr(w, http.StatusTooManyRequests, "too many failed attempts; try again later", nil)
		return PublicKey{}, false
	}
	raw := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		raw = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	k, why, err := verifyPublicKey(raw)
	if err != nil {
		p.noteFail(ip)
		p.audit(auditRec{Event: "key_denied", IP: ip, From: originOf(r), Proto: protoOf(r), Detail: why})
		w.Header().Set("WWW-Authenticate", `Bearer realm="gavety-vision"`)
		jsonErr(w, http.StatusUnauthorized, "invalid or missing API key", nil)
		return PublicKey{}, false
	}
	if !p.originAllowed(w, r, k) {
		return PublicKey{}, false
	}
	if len(k.AllowedIPs) > 0 { // the key only works from these addresses (the calling app's server)
		nets, _ := parseNets(k.AllowedIPs)
		if !inNets(ciOf(r).IP, nets) {
			p.auditKey("denied", k, "", r, "address not in this key's allow-list")
			jsonErr(w, http.StatusForbidden, "this key cannot be used from here", nil)
			return PublicKey{}, false
		}
	}
	switch perm {
	case "snapshot":
		if !k.CanSnapshot {
			p.auditKey("denied", k, "", r, "no snapshot permission")
			jsonErr(w, http.StatusForbidden, "this key cannot take snapshots", nil)
			return PublicKey{}, false
		}
	case "ingest":
		if !k.CanIngest {
			p.auditKey("denied", k, "", r, "no ingest permission")
			jsonErr(w, http.StatusForbidden, "this key cannot send events", nil)
			return PublicKey{}, false
		}
	case "live":
		if !k.CanLive {
			p.auditKey("denied", k, "", r, "no live permission")
			jsonErr(w, http.StatusForbidden, "this key cannot watch live video", nil)
			return PublicKey{}, false
		}
	}
	p.touch(k.ID)
	return k, true
}

// originAllowed: a caller outside the LAN needs the internet switch on, a key marked "any", and TLS.
func (p *publicServer) originAllowed(w http.ResponseWriter, r *http.Request, k PublicKey) bool {
	if originOf(r) == "lan" {
		return true
	}
	s := loadPublicSettings()
	switch {
	case !s.InternetEnabled:
		p.auditKey("denied", k, "", r, "internet access is off")
	case k.From != "any":
		p.auditKey("denied", k, "", r, "key is LAN only")
	case !ciOf(r).HTTPS:
		p.auditKey("denied", k, "", r, "internet needs HTTPS")
	default:
		return true
	}
	jsonErr(w, http.StatusForbidden, "this key cannot be used from here", nil)
	return false
}

func (p *publicServer) touch(keyID string) {
	p.mu.Lock()
	last := p.touched[keyID]
	due := time.Since(last) > time.Minute
	if due {
		p.touched[keyID] = time.Now()
	}
	p.mu.Unlock()
	if due {
		touchPublicKey(keyID)
	}
}

// ─── cameras ───

type pubCamera struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// allCameras lists every camera by its Frigate name (main stream). Name has no address or login.
func allCameras() []pubCamera {
	devs, err := loadVisionDevices()
	if err != nil {
		return nil
	}
	var out []pubCamera
	for _, rc := range resolveCameras(devs) {
		name := rc.Device.Nickname
		if rc.Device.DeviceType == "multi" && rc.Device.Channels > 1 {
			name = fmt.Sprintf("%s - channel %d", name, rc.Channel)
		}
		out = append(out, pubCamera{ID: channelName(rc.Device, rc.Channel, false), Name: name})
	}
	return out
}

func camerasFor(k PublicKey) []pubCamera {
	out := []pubCamera{}
	for _, c := range allCameras() {
		if k.allows(c.ID) {
			out = append(out, c)
		}
	}
	return out
}

func cameraKnown(id string) bool {
	for _, c := range allCameras() {
		if c.ID == id {
			return true
		}
	}
	return false
}

// resolveCamera checks the key may use this camera. The same reply is given for "no such camera"
// and "not yours", so a key cannot be used to discover which cameras exist.
func (p *publicServer) resolveCamera(w http.ResponseWriter, r *http.Request, k PublicKey) (string, bool) {
	id := r.PathValue("id")
	if !deviceIDRe.MatchString(id) || !k.allows(id) || !cameraKnown(id) {
		p.auditKey("denied", k, id, r, "camera not available to this key")
		jsonErr(w, http.StatusNotFound, "camera not found", nil)
		return "", false
	}
	return id, true
}

// ─── frames (shared, so many viewers do not each hit Frigate) ───

func (p *publicServer) getFrame(cam string, height int) ([]byte, error) {
	key := cam + "|" + strconv.Itoa(height)
	p.mu.Lock()
	fe := p.frames[key]
	if fe == nil {
		if len(p.frames) > 200 {
			p.frames = map[string]*frameEntry{}
		}
		fe = &frameEntry{}
		p.frames[key] = fe
	}
	p.mu.Unlock()

	fe.mu.Lock() // one fetch at a time per camera+size; the others reuse the result
	defer fe.mu.Unlock()
	if fe.data != nil && time.Since(fe.at) < frameCacheTTL {
		return fe.data, nil
	}
	u := fmt.Sprintf("%s/api/%s/latest.jpg", strings.TrimRight(frigateBaseURL, "/"), cam)
	if height > 0 {
		u += "?h=" + strconv.Itoa(height)
	}
	resp, err := p.client.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("camera engine HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil || len(b) == 0 {
		return nil, fmt.Errorf("empty frame")
	}
	fe.data, fe.at = b, time.Now()
	return b, nil
}

func heightParam(r *http.Request) int {
	h, _ := strconv.Atoi(r.URL.Query().Get("h"))
	if h < 0 {
		h = 0
	}
	if h > 1080 {
		h = 1080
	}
	return h
}

// ─── handlers ───

func (p *publicServer) handleCameras(w http.ResponseWriter, r *http.Request) {
	k, ok := p.authenticate(w, r, "")
	if !ok {
		return
	}
	p.auditKey("cameras_list", k, "", r, "")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]interface{}{"cameras": camerasFor(k)})
}

func (p *publicServer) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	k, ok := p.authenticate(w, r, "snapshot")
	if !ok {
		return
	}
	cam, ok := p.resolveCamera(w, r, k)
	if !ok {
		return
	}
	limit := loadPublicSettings().Limits.SnapshotRatePerMin
	if !p.allowSnapshot(k.ID, limit) {
		p.auditKey("limit_reached", k, cam, r, "snapshot rate")
		w.Header().Set("Retry-After", "10")
		jsonErr(w, http.StatusTooManyRequests, "snapshot rate limit reached", map[string]interface{}{"limit": "snapshot_rate_per_min"})
		return
	}
	b, err := p.getFrame(cam, heightParam(r))
	if err != nil {
		jsonErr(w, http.StatusBadGateway, "camera frame not available", nil)
		return
	}
	p.auditKey("snapshot", k, cam, r, "")
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

func (p *publicServer) allowSnapshot(keyID string, perMin int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	hits := p.snapHits[keyID][:0]
	for _, t := range p.snapHits[keyID] {
		if now.Sub(t) < time.Minute {
			hits = append(hits, t)
		}
	}
	if len(hits) >= perMin {
		p.snapHits[keyID] = hits
		return false
	}
	p.snapHits[keyID] = append(hits, now)
	return true
}

// ─── viewer limits ───

type limitHit struct {
	scope string // "per_key" | "per_camera" | "total"
	max   int
}

func (l limitHit) String() string { return fmt.Sprintf("%s (max %d)", l.scope, l.max) }

// fullScopeLocked returns which limit (if any) a new viewer would break. p.mu must be held.
func (p *publicServer) fullScopeLocked(k PublicKey, cam string, s PublicSettings, internet bool) *limitHit {
	lim := s.Limits
	perKey := lim.MaxPerKey
	if k.MaxViewers > 0 {
		perKey = k.MaxViewers
	}
	var nKey, nCam, nNet, nNetKey int
	for _, ss := range p.sessions {
		if ss.KeyID == k.ID {
			nKey++
		}
		if ss.Camera == cam {
			nCam++
		}
		if ss.From == "internet" {
			nNet++
			if ss.KeyID == k.ID {
				nNetKey++
			}
		}
	}
	if internet { // the internet is stricter: upload bandwidth is small and the callers are unknown
		il := s.Internet
		if nNetKey >= il.MaxPerKey {
			return &limitHit{"internet_per_key", il.MaxPerKey}
		}
		if nNet >= il.MaxTotal {
			return &limitHit{"internet_total", il.MaxTotal}
		}
	}
	switch {
	case nKey >= perKey:
		return &limitHit{"per_key", perKey}
	case nCam >= lim.MaxPerCamera:
		return &limitHit{"per_camera", lim.MaxPerCamera}
	case len(p.sessions) >= lim.MaxTotal:
		return &limitHit{"total", lim.MaxTotal}
	}
	return nil
}

// oldestInScopeLocked picks the oldest open session that belongs to the broken limit.
func (p *publicServer) oldestInScopeLocked(h limitHit, k PublicKey, cam string) *pubSession {
	var oldest *pubSession
	for _, s := range p.sessions {
		in := h.scope == "total" ||
			(h.scope == "per_key" && s.KeyID == k.ID) ||
			(h.scope == "per_camera" && s.Camera == cam) ||
			(h.scope == "internet_total" && s.From == "internet") ||
			(h.scope == "internet_per_key" && s.From == "internet" && s.KeyID == k.ID)
		if in && (oldest == nil || s.Started.Before(oldest.Started)) {
			oldest = s
		}
	}
	return oldest
}

// admit registers a new viewer or says which limit stopped it. With when_full=drop_oldest it ends the
// oldest viewer in the broken scope to make room.
func (p *publicServer) admit(k PublicKey, cam string, r *http.Request, cancel context.CancelFunc) (*pubSession, *limitHit) {
	st := loadPublicSettings()
	lim := st.Limits
	internet := originOf(r) == "internet"
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := 0; i < 5; i++ {
		h := p.fullScopeLocked(k, cam, st, internet)
		if h == nil {
			break
		}
		if lim.WhenFull != "drop_oldest" {
			return nil, h
		}
		old := p.oldestInScopeLocked(*h, k, cam)
		if old == nil {
			return nil, h
		}
		old.reason = "replaced by a newer viewer"
		old.cancel()
		delete(p.sessions, old.ID)
	}
	if h := p.fullScopeLocked(k, cam, st, internet); h != nil {
		return nil, h
	}
	s := &pubSession{ID: randHex(6), KeyID: k.ID, KeyName: k.Name, Camera: cam, IP: ciOf(r).IP,
		From: originOf(r), Proto: "mjpeg", Started: time.Now(), cancel: cancel}
	p.sessions[s.ID] = s
	return s, nil
}

// wouldBeFull is the check at token time: no registration, just "is there room right now".
func (p *publicServer) wouldBeFull(k PublicKey, cam string, internet bool) *limitHit {
	st := loadPublicSettings()
	if st.Limits.WhenFull == "drop_oldest" {
		return nil // a new viewer will push the oldest out
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fullScopeLocked(k, cam, st, internet)
}

func (p *publicServer) endSession(id string) {
	p.mu.Lock()
	delete(p.sessions, id)
	p.mu.Unlock()
}

// kickMatching ends every open stream for which match returns true. Returns how many.
func (p *publicServer) kickMatching(reason string, match func(*pubSession) bool) int {
	p.mu.Lock()
	var hit []*pubSession
	for id, s := range p.sessions {
		if match(s) {
			s.reason = reason
			hit = append(hit, s)
			delete(p.sessions, id)
		}
	}
	p.mu.Unlock()
	for _, s := range hit {
		s.cancel()
	}
	return len(hit)
}

func (p *publicServer) listSessions() []pubSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]pubSession, 0, len(p.sessions))
	for _, s := range p.sessions {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out
}

// ─── stream tokens ───

func (p *publicServer) handleStreamToken(w http.ResponseWriter, r *http.Request) {
	k, ok := p.authenticate(w, r, "live")
	if !ok {
		return
	}
	cam, ok := p.resolveCamera(w, r, k)
	if !ok {
		return
	}
	if h := p.wouldBeFull(k, cam, originOf(r) == "internet"); h != nil {
		p.auditKey("limit_reached", k, cam, r, h.String())
		jsonErr(w, http.StatusTooManyRequests, "viewer limit reached", map[string]interface{}{"limit": h.scope})
		return
	}
	tok := randHex(24)
	p.mu.Lock()
	now := time.Now()
	for t, v := range p.tokens { // forget tokens that were never used
		if now.After(v.expires) {
			delete(p.tokens, t)
		}
	}
	if len(p.tokens) > 5000 {
		p.mu.Unlock()
		jsonErr(w, http.StatusServiceUnavailable, "too many pending stream links", nil)
		return
	}
	p.tokens[tok] = pubToken{keyID: k.ID, camera: cam, expires: now.Add(streamTokenTTL)}
	p.mu.Unlock()
	p.auditKey("token_issued", k, cam, r, "")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]interface{}{
		"url":        "/public/v1/stream/mjpeg?token=" + tok,
		"expires_in": int(streamTokenTTL.Seconds()),
		"type":       "mjpeg",
	})
}

// takeToken uses a token up: it works once.
func (p *publicServer) takeToken(tok string) (pubToken, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tokens[tok]
	if ok {
		delete(p.tokens, tok)
	}
	if !ok || time.Now().After(t.expires) {
		return pubToken{}, false
	}
	return t, true
}

// ─── MJPEG live ───

func (p *publicServer) handleMJPEG(w http.ResponseWriter, r *http.Request) {
	ip := ciOf(r).IP
	if p.lockedOut(ip, originOf(r)) {
		jsonErr(w, http.StatusTooManyRequests, "too many failed attempts; try again later", nil)
		return
	}
	t, ok := p.takeToken(r.URL.Query().Get("token"))
	if !ok {
		p.noteFail(ip)
		p.audit(auditRec{Event: "token_denied", IP: ip, From: originOf(r), Proto: protoOf(r), Detail: "unknown, used or expired stream link"})
		jsonErr(w, http.StatusUnauthorized, "stream link is invalid or expired", nil)
		return
	}
	// The key may have been revoked or changed since the link was issued.
	k, ok := getPublicKey(t.keyID)
	if !ok || !k.CanLive || !k.allows(t.camera) || !cameraKnown(t.camera) {
		p.audit(auditRec{Event: "token_denied", KeyID: t.keyID, Camera: t.camera, IP: ip, From: originOf(r), Proto: protoOf(r), Detail: "key no longer allowed"})
		jsonErr(w, http.StatusUnauthorized, "stream link is invalid or expired", nil)
		return
	}
	if !p.originAllowed(w, r, k) {
		return
	}
	st := loadPublicSettings()
	lim := st.Limits
	fps := 5 // default; callers can ask for another rate with ?fps=, never above the limit
	if v, _ := strconv.Atoi(r.URL.Query().Get("fps")); v > 0 {
		fps = v
	}
	maxFPS := lim.MJPEGMaxFPS
	if originOf(r) == "internet" && st.Internet.MaxFPS < maxFPS {
		maxFPS = st.Internet.MaxFPS
	}
	if fps > maxFPS {
		fps = maxFPS
	}
	height := heightParam(r)

	maxLife := time.Duration(lim.MaxSessionMinutes) * time.Minute
	if k.ExpiresAt > 0 {
		if left := time.Until(time.Unix(k.ExpiresAt, 0)); left < maxLife {
			maxLife = left
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), maxLife)
	defer cancel()
	sess, hit := p.admit(k, t.camera, r, cancel)
	if hit != nil {
		p.auditKey("limit_reached", k, t.camera, r, hit.String())
		jsonErr(w, http.StatusTooManyRequests, "viewer limit reached", map[string]interface{}{"limit": hit.scope})
		return
	}
	defer p.endSession(sess.ID)
	p.auditKey("stream_start", k, t.camera, r, "session "+sess.ID)
	started := time.Now()
	reason := "closed by viewer"
	defer func() {
		p.mu.Lock()
		if sess.reason != "" {
			reason = sess.reason
		}
		p.mu.Unlock()
		if reason == "closed by viewer" && ctx.Err() == context.DeadlineExceeded {
			reason = "time limit reached"
		}
		p.auditKey("stream_end", k, t.camera, r, fmt.Sprintf("%s after %s", reason, time.Since(started).Round(time.Second)))
	}()

	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=gvframe")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	rc := http.NewResponseController(w)
	idle := time.Duration(lim.IdleTimeoutSeconds) * time.Second
	tick := time.NewTicker(time.Second / time.Duration(fps))
	defer tick.Stop()
	fails := 0
	for {
		b, err := p.getFrame(t.camera, height)
		if err != nil {
			if fails++; fails > 20 {
				reason = "camera not available"
				return
			}
		} else {
			fails = 0
			rc.SetWriteDeadline(time.Now().Add(idle)) // a viewer that stops reading is dropped
			if _, err := fmt.Fprintf(w, "--gvframe\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(b)); err != nil {
				return
			}
			if _, err := w.Write(b); err != nil {
				return
			}
			if _, err := io.WriteString(w, "\r\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// publicMux is what the public listeners serve. Nothing else is reachable on these ports.
func publicMux() http.Handler {
	p := getPub()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /public/v1/cameras", p.handleCameras)
	mux.HandleFunc("GET /public/v1/cameras/{id}/snapshot.jpg", p.handleSnapshot)
	mux.HandleFunc("POST /public/v1/cameras/{id}/stream-token", p.handleStreamToken)
	mux.HandleFunc("GET /public/v1/stream/mjpeg", p.handleMJPEG)
	mux.HandleFunc("POST /public/v1/events", p.handleIngest)
	mux.HandleFunc("GET /public/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	return withClient(securityHeaders(mux))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// handleIngest: another machine (your GPU PC) sends what it detected. Needs a key with can_ingest, and every
// camera named in the request must be inside the key's camera list. The whole request is stored or none of it.
func (p *publicServer) handleIngest(w http.ResponseWriter, r *http.Request) {
	k, ok := p.authenticate(w, r, "ingest")
	if !ok {
		return
	}
	evs, err := readIngestBody(w, r)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	for _, e := range evs {
		if !k.allows(e.Camera) {
			p.auditKey("denied", k, e.Camera, r, "camera not in this key's list (ingest)")
			jsonErr(w, http.StatusForbidden, "this key cannot send events for camera "+e.Camera, nil)
			return
		}
	}
	ready, err := prepareIngest(evs, "ingest:"+k.Prefix, time.Now())
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	n, d, err := storeIngest(ready)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "could not store the events", nil)
		return
	}
	p.auditKey("ingest", k, "", r, fmt.Sprintf("%d stored, %d repeats", n, d))
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"stored": n, "duplicates": d})
}
