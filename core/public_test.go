package main

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type pubEnv struct {
	admin  *httptest.Server // the loopback control API (with the owner's token)
	public *httptest.Server // the public API as an outside app sees it
}

// setupPublic: temp state, two cameras (cam1_ch1, cam2_ch1), a fake Frigate that serves a JPEG, and both servers.
func setupPublic(t *testing.T) *pubEnv {
	t.Helper()
	admin, _ := setup(t)
	pubSrv = newPublicServer()
	pubSrvOnce.Do(func() {})
	t.Cleanup(func() { pubL.stop() })

	frigate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/latest.jpg") {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("JPEGDATA"))
			return
		}
		w.Write([]byte("FRIGATE-SECRET-CONFIG"))
	}))
	t.Cleanup(frigate.Close)
	old := frigateBaseURL
	frigateBaseURL = frigate.URL
	t.Cleanup(func() { frigateBaseURL = old })

	err := saveVisionDevices([]VisionDevice{
		{ID: "cam1", Nickname: "Gate", IP: "10.0.0.5", Port: 554, Username: "admin", Password: "SECRETPW"},
		{ID: "cam2", Nickname: "Store", IP: "10.0.0.6", Port: 554, Username: "admin", Password: "SECRETPW2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pub := httptest.NewServer(publicMux())
	t.Cleanup(pub.Close)
	return &pubEnv{admin: admin, public: pub}
}

func (e *pubEnv) adminCall(t *testing.T, method, path, body string) map[string]interface{} {
	t.Helper()
	_, m := call(t, e.admin, method, path, body, true)
	return m
}

// newKey creates a key through the admin API and returns its secret and id.
func (e *pubEnv) newKey(t *testing.T, body string) (secret, id string) {
	t.Helper()
	m := e.adminCall(t, "POST", "/v1/public/keys", body)
	if m["status"] != "ok" {
		t.Fatalf("create key: %v", m)
	}
	return m["secret"].(string), m["key"].(map[string]interface{})["id"].(string)
}

func (e *pubEnv) get(t *testing.T, secret, path string) (int, string, http.Header) {
	t.Helper()
	return e.do(t, "GET", secret, path)
}

func (e *pubEnv) do(t *testing.T, method, secret, path string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, e.public.URL+path, nil)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// streamToken asks for a stream link and returns its URL (empty + status if refused).
func (e *pubEnv) streamToken(t *testing.T, secret, cam string) (string, int) {
	t.Helper()
	code, body, _ := e.do(t, "POST", secret, "/public/v1/cameras/"+cam+"/stream-token")
	if code != 200 {
		return "", code
	}
	var m map[string]interface{}
	json.Unmarshal([]byte(body), &m)
	return m["url"].(string), code
}

type liveStream struct {
	resp *http.Response
	mr   *multipart.Reader
}

// openStream opens a live link. If the server refuses, resp.StatusCode says why.
func (e *pubEnv) openStream(t *testing.T, url string) *liveStream {
	t.Helper()
	resp, err := http.Get(e.public.URL + url)
	if err != nil {
		t.Fatal(err)
	}
	ls := &liveStream{resp: resp}
	if resp.StatusCode == 200 {
		ls.mr = multipart.NewReader(resp.Body, "gvframe")
	}
	t.Cleanup(func() { resp.Body.Close() })
	return ls
}

func (l *liveStream) frame(t *testing.T) string {
	t.Helper()
	part, err := l.mr.NextPart()
	if err != nil {
		t.Fatalf("no frame: %v", err)
	}
	if ct := part.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("frame type %q", ct)
	}
	b, _ := io.ReadAll(part)
	return string(b)
}

// closed reports whether the server ended the stream (EOF) within a second.
func (l *liveStream) closed() bool {
	done := make(chan bool, 1)
	go func() {
		_, err := io.Copy(io.Discard, l.resp.Body)
		done <- err == nil || err == io.EOF || strings.Contains(err.Error(), "EOF")
	}()
	select {
	case v := <-done:
		return v
	case <-time.After(2 * time.Second):
		return false
	}
}

func waitSessions(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if len(getPub().listSessions()) == n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected %d open streams, have %d", n, len(getPub().listSessions()))
}

// ─── keys ───

func TestPublicKeySecretShownOnceAndNotStored(t *testing.T) {
	e := setupPublic(t)
	secret, id := e.newKey(t, `{"name":"Dash","all_cameras":true}`)
	if !strings.HasPrefix(secret, "gvk_"+id+"_") {
		t.Fatalf("odd key format %q", secret)
	}
	raw, _ := os.ReadFile(publicFile())
	if strings.Contains(string(raw), secret[len("gvk_"+id+"_"):]) {
		t.Fatal("the secret must not be stored, only its hash")
	}
	if fi, _ := os.Stat(publicFile()); fi.Mode().Perm() != 0600 {
		t.Fatalf("key file mode %v", fi.Mode().Perm())
	}
	list := e.adminCall(t, "GET", "/v1/public/keys", "")
	if strings.Contains(toJSON(list), "hash") || strings.Contains(toJSON(list), "secret") {
		t.Fatalf("listing leaks key material: %v", list)
	}
	// the control API still needs the owner's token
	if c, _ := call(t, e.admin, "GET", "/v1/public/keys", "", false); c != 401 {
		t.Fatalf("keys API without owner token: %d", c)
	}
}

func toJSON(v interface{}) string { b, _ := json.Marshal(v); return string(b) }

func TestPublicKeyValidation(t *testing.T) {
	e := setupPublic(t)
	for _, body := range []string{
		`{"name":"","all_cameras":true}`,
		`{"name":"x"}`,                                  // no cameras
		`{"name":"x","cameras":["nope"]}`,               // unknown camera
		`{"name":"x","all_cameras":true,"from":"mars"}`, // bad from
		`{"name":"x","cameras":["../etc"]}`,
	} {
		if m := e.adminCall(t, "POST", "/v1/public/keys", body); m["status"] != "error" {
			t.Fatalf("%s should be refused: %v", body, m)
		}
	}
}

// ─── authentication and scopes ───

func TestPublicAuthAndCameraScope(t *testing.T) {
	e := setupPublic(t)
	secret, _ := e.newKey(t, `{"name":"Gate only","cameras":["cam1_ch1"]}`)

	if c, _, _ := e.get(t, "", "/public/v1/cameras"); c != 401 {
		t.Fatalf("no key: %d", c)
	}
	if c, _, _ := e.get(t, "gvk_deadbeef_"+strings.Repeat("a", 48), "/public/v1/cameras"); c != 401 {
		t.Fatalf("wrong key: %d", c)
	}
	c, body, _ := e.get(t, secret, "/public/v1/cameras")
	if c != 200 || !strings.Contains(body, "cam1_ch1") || strings.Contains(body, "cam2_ch1") {
		t.Fatalf("cameras: %d %s", c, body)
	}
	for _, leak := range []string{"10.0.0.5", "SECRETPW", "admin"} {
		if strings.Contains(body, leak) {
			t.Fatalf("camera list leaks %q: %s", leak, body)
		}
	}
	if c, b, _ := e.get(t, secret, "/public/v1/cameras/cam1_ch1/snapshot.jpg"); c != 200 || b != "JPEGDATA" {
		t.Fatalf("snapshot: %d %q", c, b)
	}
	// another camera, and a camera that does not exist, look exactly the same
	c2, b2, _ := e.get(t, secret, "/public/v1/cameras/cam2_ch1/snapshot.jpg")
	c3, b3, _ := e.get(t, secret, "/public/v1/cameras/nope/snapshot.jpg")
	if c2 != 404 || c3 != 404 || b2 != b3 {
		t.Fatalf("scope: %d %q vs %d %q", c2, b2, c3, b3)
	}
	// only the public routes exist on this port
	for _, p := range []string{"/v1/devices", "/v1/public/keys", "/frigate/api/config", "/"} {
		if c, _, _ := e.get(t, secret, p); c != 404 {
			t.Fatalf("%s reachable on the public port: %d", p, c)
		}
	}
}

func TestPublicPermissions(t *testing.T) {
	e := setupPublic(t)
	snapOnly, _ := e.newKey(t, `{"name":"snap","all_cameras":true,"can_live":false}`)
	liveOnly, _ := e.newKey(t, `{"name":"live","all_cameras":true,"can_snapshot":false}`)
	if c, _, _ := e.get(t, snapOnly, "/public/v1/cameras/cam1_ch1/snapshot.jpg"); c != 200 {
		t.Fatalf("snapshot with snapshot key: %d", c)
	}
	if _, c := e.streamToken(t, snapOnly, "cam1_ch1"); c != 403 {
		t.Fatalf("stream token with snapshot-only key: %d", c)
	}
	if c, _, _ := e.get(t, liveOnly, "/public/v1/cameras/cam1_ch1/snapshot.jpg"); c != 403 {
		t.Fatalf("snapshot with live-only key: %d", c)
	}
	if _, c := e.streamToken(t, liveOnly, "cam1_ch1"); c != 200 {
		t.Fatalf("stream token with live key: %d", c)
	}
}

func TestPublicExpiredAndRevokedKeys(t *testing.T) {
	e := setupPublic(t)
	secret, id := e.newKey(t, `{"name":"temp","all_cameras":true,"expires_in_days":1}`)
	if c, _, _ := e.get(t, secret, "/public/v1/cameras"); c != 200 {
		t.Fatalf("fresh key: %d", c)
	}
	// age it past its expiry
	publicMu.Lock()
	st := loadPublicStateLocked()
	st.Keys[0].ExpiresAt = time.Now().Add(-time.Minute).Unix()
	savePublicStateLocked(st)
	publicMu.Unlock()
	if c, _, _ := e.get(t, secret, "/public/v1/cameras"); c != 401 {
		t.Fatalf("expired key: %d", c)
	}

	s2, id2 := e.newKey(t, `{"name":"gone","all_cameras":true}`)
	if m := e.adminCall(t, "DELETE", "/v1/public/keys/"+id2, ""); m["status"] != "ok" {
		t.Fatal(m)
	}
	if c, _, _ := e.get(t, s2, "/public/v1/cameras"); c != 401 {
		t.Fatalf("revoked key: %d", c)
	}
	if m := e.adminCall(t, "DELETE", "/v1/public/keys/"+id+"?purge=1", ""); m["status"] != "error" {
		t.Fatalf("purge of a live key must be refused: %v", m)
	}
}

func TestPublicLockoutAfterRepeatedFailures(t *testing.T) {
	e := setupPublic(t)
	secret, _ := e.newKey(t, `{"name":"ok","all_cameras":true}`)
	for i := 0; i < failMax; i++ {
		e.get(t, "gvk_deadbeef_"+strings.Repeat("b", 48), "/public/v1/cameras")
	}
	c, _, h := e.get(t, secret, "/public/v1/cameras") // even the right key is refused for a while
	if c != 429 || h.Get("Retry-After") == "" {
		t.Fatalf("after %d failures: %d", failMax, c)
	}
}

func TestPublicSnapshotRateLimit(t *testing.T) {
	e := setupPublic(t)
	e.adminCall(t, "POST", "/v1/public/settings", `{"limits":{"snapshot_rate_per_min":3}}`)
	secret, _ := e.newKey(t, `{"name":"fast","all_cameras":true}`)
	var codes []int
	for i := 0; i < 5; i++ {
		c, _, _ := e.get(t, secret, "/public/v1/cameras/cam1_ch1/snapshot.jpg")
		codes = append(codes, c)
	}
	if codes[2] != 200 || codes[3] != 429 || codes[4] != 429 {
		t.Fatalf("codes %v", codes)
	}
}

// ─── where the caller is ───

func TestPublicInternetRules(t *testing.T) {
	e := setupPublic(t)
	lanKey, _ := e.newKey(t, `{"name":"lan","all_cameras":true}`)
	anyKey, _ := e.newKey(t, `{"name":"any","all_cameras":true,"from":"any"}`)
	h := publicMux()

	from := func(secret string, tlsOn bool) int {
		req := httptest.NewRequest("GET", "/public/v1/cameras", nil)
		req.RemoteAddr = "8.8.8.8:5555"
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("X-Forwarded-For", "192.168.1.9") // must be ignored
		if tlsOn {
			req.TLS = &tls.ConnectionState{}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := from(anyKey, true); c != 403 {
		t.Fatalf("internet is off by default: %d", c)
	}
	e.adminCall(t, "POST", "/v1/public/settings", `{"internet_enabled":true}`)
	if c := from(lanKey, true); c != 403 {
		t.Fatalf("a LAN-only key from the internet: %d", c)
	}
	if c := from(anyKey, false); c != 403 {
		t.Fatalf("internet over plain HTTP: %d", c)
	}
	if c := from(anyKey, true); c != 200 {
		t.Fatalf("allowed internet call: %d", c)
	}
	// and from the LAN, the LAN-only key is fine
	if c, _, _ := e.get(t, lanKey, "/public/v1/cameras"); c != 200 {
		t.Fatalf("LAN call: %d", c)
	}
}

// ─── live video ───

func TestPublicLiveStreamFlow(t *testing.T) {
	e := setupPublic(t)
	secret, _ := e.newKey(t, `{"name":"viewer","all_cameras":true}`)
	url, c := e.streamToken(t, secret, "cam1_ch1")
	if c != 200 || !strings.Contains(url, "token=") {
		t.Fatalf("token: %d %q", c, url)
	}
	s := e.openStream(t, url)
	if s.resp.StatusCode != 200 {
		t.Fatalf("stream: %d", s.resp.StatusCode)
	}
	if ct := s.resp.Header.Get("Content-Type"); !strings.Contains(ct, "multipart/x-mixed-replace") {
		t.Fatalf("content type %q", ct)
	}
	if f := s.frame(t); f != "JPEGDATA" {
		t.Fatalf("frame %q", f)
	}
	s.frame(t) // keeps coming
	waitSessions(t, 1)
	// the link works once
	if r := e.openStream(t, url); r.resp.StatusCode != 401 {
		t.Fatalf("token reuse: %d", r.resp.StatusCode)
	}
	// the link carries no key and a wrong link is refused
	if r := e.openStream(t, "/public/v1/stream/mjpeg?token=nonsense"); r.resp.StatusCode != 401 {
		t.Fatalf("bad token: %d", r.resp.StatusCode)
	}
	s.resp.Body.Close()
	waitSessions(t, 0)
}

func TestPublicStreamTokenExpires(t *testing.T) {
	e := setupPublic(t)
	secret, _ := e.newKey(t, `{"name":"v","all_cameras":true}`)
	url, _ := e.streamToken(t, secret, "cam1_ch1")
	p := getPub()
	p.mu.Lock()
	for k, v := range p.tokens {
		v.expires = time.Now().Add(-time.Second)
		p.tokens[k] = v
	}
	p.mu.Unlock()
	if r := e.openStream(t, url); r.resp.StatusCode != 401 {
		t.Fatalf("expired token: %d", r.resp.StatusCode)
	}
}

func TestPublicViewerLimits(t *testing.T) {
	e := setupPublic(t)
	e.adminCall(t, "POST", "/v1/public/settings", `{"limits":{"max_viewers_per_key":1,"max_viewers_per_camera":2,"max_viewers_total":3}}`)
	a, _ := e.newKey(t, `{"name":"a","all_cameras":true}`)
	b, _ := e.newKey(t, `{"name":"b","all_cameras":true}`)
	c, _ := e.newKey(t, `{"name":"c","all_cameras":true}`)
	d, _ := e.newKey(t, `{"name":"d","all_cameras":true}`)

	open := func(secret, cam string) *liveStream {
		url, code := e.streamToken(t, secret, cam)
		if code != 200 {
			t.Fatalf("token for %s: %d", cam, code)
		}
		s := e.openStream(t, url)
		if s.resp.StatusCode != 200 {
			t.Fatalf("open: %d", s.resp.StatusCode)
		}
		s.frame(t)
		return s
	}
	s1 := open(a, "cam1_ch1")
	// per key: key a is at its limit of 1
	if _, code := e.streamToken(t, a, "cam2_ch1"); code != 429 {
		t.Fatalf("per-key limit: %d", code)
	}
	open(b, "cam1_ch1")
	// per camera: cam1 has 2 viewers now
	if _, code := e.streamToken(t, c, "cam1_ch1"); code != 429 {
		t.Fatalf("per-camera limit: %d", code)
	}
	open(c, "cam2_ch1")
	// total: 3 open
	if _, code := e.streamToken(t, d, "cam2_ch1"); code != 429 {
		t.Fatalf("total limit: %d", code)
	}
	// freeing one makes room again
	s1.resp.Body.Close()
	waitSessions(t, 2)
	if _, code := e.streamToken(t, d, "cam2_ch1"); code != 200 {
		t.Fatalf("after a viewer left: %d", code)
	}
}

func TestPublicKeyOwnViewerLimitOverrides(t *testing.T) {
	e := setupPublic(t)
	secret, _ := e.newKey(t, `{"name":"two","all_cameras":true,"max_viewers":2}`)
	for i := 0; i < 2; i++ {
		url, code := e.streamToken(t, secret, "cam1_ch1")
		if code != 200 {
			t.Fatalf("viewer %d: %d", i, code)
		}
		e.openStream(t, url).frame(t)
	}
	if _, code := e.streamToken(t, secret, "cam1_ch1"); code != 429 {
		t.Fatalf("third viewer: %d", code)
	}
}

func TestPublicDropOldestWhenFull(t *testing.T) {
	e := setupPublic(t)
	e.adminCall(t, "POST", "/v1/public/settings", `{"limits":{"max_viewers_per_key":1,"when_full":"drop_oldest"}}`)
	secret, _ := e.newKey(t, `{"name":"a","all_cameras":true}`)
	u1, _ := e.streamToken(t, secret, "cam1_ch1")
	s1 := e.openStream(t, u1)
	s1.frame(t)
	u2, code := e.streamToken(t, secret, "cam1_ch1")
	if code != 200 {
		t.Fatalf("second token: %d", code)
	}
	s2 := e.openStream(t, u2)
	if s2.resp.StatusCode != 200 {
		t.Fatalf("second stream: %d", s2.resp.StatusCode)
	}
	s2.frame(t)
	if !s1.closed() {
		t.Fatal("the oldest viewer should have been dropped")
	}
	waitSessions(t, 1)
}

func TestPublicRevokeAndKickEndStreams(t *testing.T) {
	e := setupPublic(t)
	secret, id := e.newKey(t, `{"name":"a","all_cameras":true}`)
	u, _ := e.streamToken(t, secret, "cam1_ch1")
	s := e.openStream(t, u)
	s.frame(t)
	waitSessions(t, 1)

	m := e.adminCall(t, "GET", "/v1/public/sessions", "")
	list := m["sessions"].([]interface{})
	if len(list) != 1 || list[0].(map[string]interface{})["key_name"] != "a" || list[0].(map[string]interface{})["camera"] != "cam1_ch1" {
		t.Fatalf("sessions: %v", m)
	}
	sid := list[0].(map[string]interface{})["id"].(string)
	if k := e.adminCall(t, "POST", "/v1/public/sessions/"+sid+"/kick", ""); k["status"] != "ok" {
		t.Fatal(k)
	}
	if !s.closed() {
		t.Fatal("kicked viewer still streaming")
	}

	u, _ = e.streamToken(t, secret, "cam1_ch1")
	s = e.openStream(t, u)
	s.frame(t)
	waitSessions(t, 1)
	if r := e.adminCall(t, "DELETE", "/v1/public/keys/"+id, ""); r["streams_ended"].(float64) != 1 {
		t.Fatalf("revoke: %v", r)
	}
	if !s.closed() {
		t.Fatal("stream of a revoked key kept running")
	}
}

func TestPublicNarrowingKeyEndsOpenStream(t *testing.T) {
	e := setupPublic(t)
	secret, id := e.newKey(t, `{"name":"a","all_cameras":true}`)
	u, _ := e.streamToken(t, secret, "cam2_ch1")
	s := e.openStream(t, u)
	s.frame(t)
	waitSessions(t, 1)
	if r := e.adminCall(t, "POST", "/v1/public/keys/"+id, `{"all_cameras":false,"cameras":["cam1_ch1"]}`); r["status"] != "ok" {
		t.Fatal(r)
	}
	if !s.closed() {
		t.Fatal("stream of a camera the key lost kept running")
	}
}

func TestPublicSessionTimeLimit(t *testing.T) {
	e := setupPublic(t)
	secret, _ := e.newKey(t, `{"name":"a","all_cameras":true}`)
	u, _ := e.streamToken(t, secret, "cam1_ch1")
	// shorten the limit to ~1 second for the test (the setting is in minutes, so use the key expiry)
	publicMu.Lock()
	st := loadPublicStateLocked()
	st.Keys[0].ExpiresAt = time.Now().Add(1200*time.Millisecond).Unix() + 1
	savePublicStateLocked(st)
	publicMu.Unlock()
	s := e.openStream(t, u)
	s.frame(t)
	done := make(chan bool, 1)
	go func() { io.Copy(io.Discard, s.resp.Body); done <- true }()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("a stream must end when its key expires")
	}
}

// ─── audit ───

func TestPublicAuditLog(t *testing.T) {
	e := setupPublic(t)
	secret, id := e.newKey(t, `{"name":"Auditor","all_cameras":true}`)
	e.get(t, secret, "/public/v1/cameras")
	e.get(t, secret, "/public/v1/cameras/cam1_ch1/snapshot.jpg")
	e.get(t, "gvk_deadbeef_"+strings.Repeat("c", 48), "/public/v1/cameras")
	m := e.adminCall(t, "GET", "/v1/public/audit?key="+id, "")
	body := toJSON(m)
	for _, want := range []string{"cameras_list", "snapshot", "Auditor", "cam1_ch1"} {
		if !strings.Contains(body, want) {
			t.Fatalf("audit lacks %q: %s", want, body)
		}
	}
	all := toJSON(e.adminCall(t, "GET", "/v1/public/audit", ""))
	if !strings.Contains(all, "key_denied") {
		t.Fatalf("failed attempts must be logged: %s", all)
	}
	if strings.Contains(all, secret) {
		t.Fatal("a secret reached the audit log")
	}
}

// ─── the real HTTP and HTTPS doors ───

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestPublicDoorsHTTPAndHTTPS(t *testing.T) {
	e := setupPublic(t)
	hp, sp := freePort(t), freePort(t)
	body := `{"http_enabled":true,"http_port":` + strconv.Itoa(hp) + `,"https_enabled":true,"https_port":` + strconv.Itoa(sp) + `,"https_names":["gavety-box.local","192.168.1.77"]}`
	m := e.adminCall(t, "POST", "/v1/public/settings", body)
	if m["status"] != "ok" || m["http_listening"] != true || m["https_listening"] != true {
		t.Fatalf("settings: %v", m)
	}
	fp, _ := m["cert_sha256"].(string)
	if len(fp) != 64 {
		t.Fatalf("cert fingerprint %q", fp)
	}
	secret, _ := e.newKey(t, `{"name":"k","all_cameras":true}`)

	insecure := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, Timeout: 5 * time.Second}
	for _, base := range []string{"http://127.0.0.1:" + strconv.Itoa(hp), "https://127.0.0.1:" + strconv.Itoa(sp)} {
		req, _ := http.NewRequest("GET", base+"/public/v1/cameras", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := insecure.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), "cam1_ch1") {
			t.Fatalf("%s: %d %s", base, resp.StatusCode, b)
		}
		// the control API is NOT on these doors
		r2, err := insecure.Get(base + "/v1/devices")
		if err != nil {
			t.Fatal(err)
		}
		r2.Body.Close()
		if r2.StatusCode != 404 {
			t.Fatalf("%s/v1/devices on the public door: %d", base, r2.StatusCode)
		}
	}
	// the certificate covers the names the owner gave
	cert, err := ensureCert([]string{"gavety-box.local", "192.168.1.77"})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.Dial("tcp", "127.0.0.1:"+strconv.Itoa(sp), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	leaf := conn.ConnectionState().PeerCertificates[0]
	conn.Close()
	if leaf.VerifyHostname("gavety-box.local") != nil || leaf.VerifyHostname("192.168.1.77") != nil || leaf.VerifyHostname("localhost") != nil {
		t.Fatal("certificate misses a requested name")
	}
	_ = cert

	// turning HTTP off closes just that door
	m = e.adminCall(t, "POST", "/v1/public/settings", `{"http_enabled":false,"https_enabled":true,"http_port":`+strconv.Itoa(hp)+`,"https_port":`+strconv.Itoa(sp)+`}`)
	if m["http_listening"] != false || m["https_listening"] != true {
		t.Fatalf("after closing HTTP: %v", m)
	}
	if _, err := insecure.Get("http://127.0.0.1:" + strconv.Itoa(hp) + "/public/healthz"); err == nil {
		t.Fatal("HTTP door should be closed")
	}
}

func TestPublicSettingsValidation(t *testing.T) {
	e := setupPublic(t)
	for _, body := range []string{
		`{"http_port":80}`,                     // privileged
		`{"http_port":5160}`,                   // the control API's port
		`{"http_port":6000,"https_port":6000}`, // same port twice
		`{"limits":{"when_full":"explode"}}`,   // bad value
		`{"limits":{"mjpeg_max_fps":99}}`,      // too high
		`{"https_names":["bad name with space"]}`,
	} {
		if m := e.adminCall(t, "POST", "/v1/public/settings", body); m["status"] != "error" {
			t.Fatalf("%s should be refused: %v", body, m)
		}
	}
}

func TestPublicDefaultsAreOffAndSafe(t *testing.T) {
	e := setupPublic(t)
	m := e.adminCall(t, "GET", "/v1/public/settings", "")
	s := m["settings"].(map[string]interface{})
	if s["http_enabled"] != false || s["https_enabled"] != false || s["internet_enabled"] != false {
		t.Fatalf("everything must be off by default: %v", s)
	}
	l := s["limits"].(map[string]interface{})
	if l["max_viewers_per_key"].(float64) != 2 || l["max_viewers_total"].(float64) != 10 || l["when_full"] != "reject" {
		t.Fatalf("default limits: %v", l)
	}
	_ = bufio.NewReader // keep the import for future stream tests
}

func TestPublicSettingsPartialUpdateKeepsTheRest(t *testing.T) {
	e := setupPublic(t)
	hp := freePort(t)
	e.adminCall(t, "POST", "/v1/public/settings", `{"http_enabled":true,"http_port":`+strconv.Itoa(hp)+`}`)
	m := e.adminCall(t, "POST", "/v1/public/settings", `{"limits":{"max_viewers_total":20}}`)
	s := m["settings"].(map[string]interface{})
	if s["http_enabled"] != true || m["http_listening"] != true {
		t.Fatalf("a limits-only change closed the door: %v", m)
	}
	if s["limits"].(map[string]interface{})["max_viewers_total"].(float64) != 20 || s["limits"].(map[string]interface{})["max_viewers_per_key"].(float64) != 2 {
		t.Fatalf("limits: %v", s["limits"])
	}
}

func TestCtlClient(t *testing.T) {
	e := setupPublic(t)
	addr := strings.TrimPrefix(e.admin.URL, "http://")
	run := func(stdin string, args ...string) (int, string, string) {
		var out, errb strings.Builder
		code := runCtl(args, strings.NewReader(stdin), &out, &errb, addr, testToken)
		return code, out.String(), errb.String()
	}
	if c, out, _ := run("", "GET", "/v1/public/settings"); c != 0 || !strings.Contains(out, `"http_enabled": false`) {
		t.Fatalf("GET: %d %s", c, out)
	}
	// body from stdin (no shell quoting involved)
	if c, out, _ := run(`{"name":"via ctl","all_cameras":true}`, "post", "/v1/public/keys", "-"); c != 0 || !strings.Contains(out, "gvk_") {
		t.Fatalf("POST stdin: %d %s", c, out)
	}
	// body as an argument
	if c, out, _ := run("", "POST", "/v1/public/keys", `{"name":"arg","all_cameras":true}`); c != 0 || !strings.Contains(out, "gvk_") {
		t.Fatalf("POST arg: %d %s", c, out)
	}
	if c, _, _ := run("", "GET", "/v1/nothing-here"); c != 1 {
		t.Fatalf("404 must exit 1, got %d", c)
	}
	if c, _, _ := run("", "GET"); c != 2 {
		t.Fatalf("usage must exit 2, got %d", c)
	}
	var out, errb strings.Builder
	if c := runCtl([]string{"GET", "/healthz"}, nil, &out, &errb, addr, ""); c != 2 || !strings.Contains(errb.String(), "TOKEN") {
		t.Fatalf("no token: %d %s", c, errb.String())
	}
	if c := runCtl([]string{"GET", "/v1/devices"}, nil, &out, &errb, addr, "wrong-token-0123456789"); c != 1 {
		t.Fatalf("wrong token must fail: %d", c)
	}
}
