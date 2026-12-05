package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// callFrom runs one public-API request as if it came from remote (TCP peer), with optional headers.
func callFrom(t *testing.T, remote, secret, path string, tlsOn bool, hdr map[string]string) int {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.RemoteAddr = remote + ":5555"
	req.Header.Set("Authorization", "Bearer "+secret)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if tlsOn {
		req.TLS = &tls.ConnectionState{}
	}
	rec := httptest.NewRecorder()
	publicMux().ServeHTTP(rec, req)
	return rec.Code
}

func TestTrustedProxyHeaders(t *testing.T) {
	e := setupPublic(t)
	lanKey, _ := e.newKey(t, `{"name":"lan","all_cameras":true}`)
	anyKey, _ := e.newKey(t, `{"name":"any","all_cameras":true,"from":"any"}`)
	e.adminCall(t, "POST", "/v1/public/settings", `{"internet_enabled":true}`)
	const p = "/public/v1/cameras"

	// No trusted proxy: a proxy on the LAN makes every caller look local, and forged headers do nothing.
	if c := callFrom(t, "10.0.0.2", lanKey, p, false, map[string]string{"X-Forwarded-For": "203.0.113.5", "X-Forwarded-Proto": "https"}); c != 200 {
		t.Fatalf("untrusted headers must be ignored (peer is LAN): %d", c)
	}
	if c := callFrom(t, "203.0.113.5", anyKey, p, false, map[string]string{"X-Forwarded-Proto": "https"}); c != 403 {
		t.Fatalf("a forged X-Forwarded-Proto from an untrusted peer: %d", c)
	}

	if m := e.adminCall(t, "POST", "/v1/public/settings", `{"trusted_proxies":["10.0.0.2"]}`); m["status"] != "ok" {
		t.Fatal(m)
	}
	// Internet caller through the proxy: lan-only key refused, "any" key accepted (proxy says https).
	h := map[string]string{"X-Forwarded-For": "203.0.113.5", "X-Forwarded-Proto": "https"}
	if c := callFrom(t, "10.0.0.2", lanKey, p, false, h); c != 403 {
		t.Fatalf("LAN-only key via proxy from the internet: %d", c)
	}
	if c := callFrom(t, "10.0.0.2", anyKey, p, false, h); c != 200 {
		t.Fatalf("any key via proxy over https: %d", c)
	}
	// Proxy says the caller's connection was plain http: refused.
	if c := callFrom(t, "10.0.0.2", anyKey, p, false, map[string]string{"X-Forwarded-For": "203.0.113.5", "X-Forwarded-Proto": "http"}); c != 403 {
		t.Fatalf("internet over http via proxy: %d", c)
	}
	// A LAN user through the same proxy is a LAN user.
	if c := callFrom(t, "10.0.0.2", lanKey, p, false, map[string]string{"X-Forwarded-For": "192.168.1.9", "X-Forwarded-Proto": "http"}); c != 200 {
		t.Fatalf("LAN user via proxy: %d", c)
	}
	// The caller adds a fake LAN address on the left; the proxy appends the real one on the right.
	if c := callFrom(t, "10.0.0.2", lanKey, p, false, map[string]string{"X-Forwarded-For": "192.168.1.9, 203.0.113.5", "X-Forwarded-Proto": "https"}); c != 403 {
		t.Fatalf("forged left-hand X-Forwarded-For must not make an internet caller local: %d", c)
	}
	// A peer that is NOT the proxy still cannot use the headers.
	if c := callFrom(t, "203.0.113.77", anyKey, p, false, h); c != 403 {
		t.Fatalf("headers from a non-proxy peer: %d", c)
	}
}

func TestComputeClientGarbageHeader(t *testing.T) {
	nets, _ := parseNets([]string{"10.0.0.2"})
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.2:1"
	req.Header.Set("X-Forwarded-For", "not-an-ip")
	ci := computeClient(req, nets)
	if ci.IP != "10.0.0.2" {
		t.Fatalf("garbage header changed the caller to %q", ci.IP)
	}
	req.Header.Set("X-Forwarded-For", "203.0.113.5, not-an-ip")
	if ci := computeClient(req, nets); ci.IP != "10.0.0.2" {
		t.Fatalf("garbage at the right end: %q", ci.IP)
	}
	// every entry is a trusted proxy: the leftmost trusted one is as far as we can see
	nets2, _ := parseNets([]string{"10.0.0.0/8"})
	req.Header.Set("X-Forwarded-For", "10.0.0.7, 10.0.0.8")
	if ci := computeClient(req, nets2); ci.IP != "10.0.0.7" || ci.Origin != "lan" {
		t.Fatalf("all-proxy chain: %+v", ci)
	}
}

func TestParseNets(t *testing.T) {
	for _, bad := range []string{"", "banana", "10.0.0.0/99", "1.2.3"} {
		if _, err := parseNets([]string{bad}); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
	n, err := parseNets([]string{"10.0.0.5", "192.168.0.0/16", "::1", "fd00::/8"})
	if err != nil || len(n) != 4 {
		t.Fatal(n, err)
	}
	if !inNets("10.0.0.5", n) || !inNets("192.168.9.9", n) || inNets("10.0.0.6", n) || !inNets("::1", n) {
		t.Fatal("inNets")
	}
}

func TestKeyAllowedIPs(t *testing.T) {
	e := setupPublic(t)
	secret, id := e.newKey(t, `{"name":"pinned","all_cameras":true,"allowed_ips":["192.168.50.0/24"]}`)
	// the test client is 127.0.0.1: not in the list
	if c, _, _ := e.get(t, secret, "/public/v1/cameras"); c != 403 {
		t.Fatalf("outside the allow-list: %d", c)
	}
	if m := e.adminCall(t, "POST", "/v1/public/keys/"+id, `{"allowed_ips":["127.0.0.1"]}`); m["status"] != "ok" {
		t.Fatal(m)
	}
	if c, _, _ := e.get(t, secret, "/public/v1/cameras"); c != 200 {
		t.Fatalf("inside the allow-list: %d", c)
	}
	if m := e.adminCall(t, "POST", "/v1/public/keys/"+id, `{"allowed_ips":["nonsense"]}`); m["status"] != "error" {
		t.Fatalf("bad allow-list accepted: %v", m)
	}
	if m := e.adminCall(t, "POST", "/v1/public/keys", `{"name":"x","all_cameras":true,"allowed_ips":["1.2.3.4/40"]}`); m["status"] != "error" {
		t.Fatalf("bad allow-list at creation accepted: %v", m)
	}
	// an empty list lifts the restriction
	if m := e.adminCall(t, "POST", "/v1/public/keys/"+id, `{"allowed_ips":[]}`); m["status"] != "ok" {
		t.Fatal(m)
	}
}

// internetServer serves the public API as if every caller were 203.0.113.9 over HTTPS.
func internetServer(t *testing.T) *httptest.Server {
	t.Helper()
	h := publicMux()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "203.0.113.9:4000"
		r.TLS = &tls.ConnectionState{}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func netToken(t *testing.T, base, secret, cam string) (string, int) {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/public/v1/cameras/"+cam+"/stream-token", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", resp.StatusCode
	}
	s := string(b)
	i := strings.Index(s, "/public/v1/stream")
	return s[i : i+strings.Index(s[i:], `"`)], 200
}

func TestInternetViewerLimitsAreStricter(t *testing.T) {
	e := setupPublic(t)
	e.adminCall(t, "POST", "/v1/public/settings", `{"internet_enabled":true,"internet_limits":{"max_viewers_total":1,"max_viewers_per_key":1}}`)
	k1, _ := e.newKey(t, `{"name":"net1","all_cameras":true,"from":"any"}`)
	k2, _ := e.newKey(t, `{"name":"net2","all_cameras":true,"from":"any"}`)
	lan, _ := e.newKey(t, `{"name":"lan","all_cameras":true}`)
	inet := internetServer(t)

	url, c := netToken(t, inet.URL, k1, "cam1_ch1")
	if c != 200 {
		t.Fatalf("internet token: %d", c)
	}
	resp, err := http.Get(inet.URL + url)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("internet stream: %v %v", err, resp)
	}
	t.Cleanup(func() { resp.Body.Close() })
	waitSessions(t, 1)
	if getPub().listSessions()[0].From != "internet" {
		t.Fatal("the session should be marked as coming from the internet")
	}
	// the internet total (1) is used up: another internet key is refused, a LAN one is not
	if _, c := netToken(t, inet.URL, k2, "cam2_ch1"); c != 429 {
		t.Fatalf("second internet viewer: %d", c)
	}
	if _, c := e.streamToken(t, lan, "cam2_ch1"); c != 200 {
		t.Fatalf("LAN viewer must not be blocked by the internet limit: %d", c)
	}
	// turning the internet off ends the internet stream
	e.adminCall(t, "POST", "/v1/public/settings", `{"internet_enabled":false}`)
	waitSessions(t, 0)
}

func TestInternetLockoutIsStricter(t *testing.T) {
	e := setupPublic(t)
	secret, _ := e.newKey(t, `{"name":"k","all_cameras":true,"from":"any"}`)
	bad := "gvk_deadbeef_" + strings.Repeat("d", 48)
	for i := 0; i < failMaxNet; i++ {
		callFrom(t, "203.0.113.50", bad, "/public/v1/cameras", true, nil)
	}
	if c := callFrom(t, "203.0.113.50", secret, "/public/v1/cameras", true, nil); c != 429 {
		t.Fatalf("internet address after %d failures: %d", failMaxNet, c)
	}
	// a LAN address with the same number of failures is still fine (its limit is higher)
	for i := 0; i < failMaxNet; i++ {
		callFrom(t, "192.168.1.50", bad, "/public/v1/cameras", false, nil)
	}
	if c := callFrom(t, "192.168.1.50", secret, "/public/v1/cameras", false, nil); c != 200 {
		t.Fatalf("LAN address: %d", c)
	}
}

func TestInternetDefaultsAndValidation(t *testing.T) {
	e := setupPublic(t)
	m := e.adminCall(t, "GET", "/v1/public/settings", "")
	il := m["settings"].(map[string]interface{})["internet_limits"].(map[string]interface{})
	if il["max_viewers_total"].(float64) != 3 || il["max_viewers_per_key"].(float64) != 1 || il["mjpeg_max_fps"].(float64) != 2 {
		t.Fatalf("internet defaults: %v", il)
	}
	for _, body := range []string{
		`{"trusted_proxies":["bogus"]}`,
		`{"internet_limits":{"mjpeg_max_fps":99}}`,
		`{"tls_cert_file":"/nope.pem"}`,                            // only one of the pair
		`{"tls_cert_file":"/nope.pem","tls_key_file":"/nope.key"}`, // files that do not exist
	} {
		if r := e.adminCall(t, "POST", "/v1/public/settings", body); r["status"] != "error" {
			t.Fatalf("%s should be refused: %v", body, r)
		}
	}
}

func TestWarnings(t *testing.T) {
	e := setupPublic(t)
	m := e.adminCall(t, "POST", "/v1/public/settings", `{"internet_enabled":true}`)
	if w := toJSON(m["warnings"]); !strings.Contains(w, "nothing can serve it") {
		t.Fatalf("internet on with no door: %s", w)
	}
	hp := freePort(t)
	m = e.adminCall(t, "POST", "/v1/public/settings", `{"https_enabled":true,"https_port":`+strconv.Itoa(hp)+`}`)
	if w := toJSON(m["warnings"]); !strings.Contains(w, "self-signed") {
		t.Fatalf("self-signed on the internet: %s", w)
	}
	m = e.adminCall(t, "POST", "/v1/public/settings", `{"trusted_proxies":["0.0.0.0/0"]}`)
	if w := toJSON(m["warnings"]); !strings.Contains(w, "not a private address") {
		t.Fatalf("trusting the whole internet: %s", w)
	}
	m = e.adminCall(t, "POST", "/v1/public/settings", `{"trusted_proxies":["172.18.0.2"]}`)
	if w := toJSON(m["warnings"]); strings.Contains(w, "not a private") {
		t.Fatalf("a private proxy address must not warn: %s", w)
	}
}

// ─── the owner's own certificate ───

func writeTestCert(t *testing.T, dir, name string) (certPath, keyPath, fp string) {
	t.Helper()
	priv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<60))
	tpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		DNSNames: []string{name}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &priv.PublicKey, priv)
	kd, _ := x509.MarshalECPrivateKey(priv)
	certPath, keyPath = filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644)
	os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}), 0600)
	h := sha256.Sum256(der)
	return certPath, keyPath, hex.EncodeToString(h[:])
}

func servedFingerprint(t *testing.T, port int) string {
	t.Helper()
	conn, err := tls.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	h := sha256.Sum256(conn.ConnectionState().PeerCertificates[0].Raw)
	return hex.EncodeToString(h[:])
}

func TestOwnCertificateServedAndReloaded(t *testing.T) {
	e := setupPublic(t)
	dir := t.TempDir()
	cp, kp, fp1 := writeTestCert(t, dir, "first.example")
	sp := freePort(t)
	body := `{"https_enabled":true,"https_port":` + strconv.Itoa(sp) + `,"tls_cert_file":"` + cp + `","tls_key_file":"` + kp + `"}`
	m := e.adminCall(t, "POST", "/v1/public/settings", body)
	if m["status"] != "ok" || m["https_listening"] != true {
		t.Fatalf("settings: %v", m)
	}
	if m["cert_sha256"] != fp1 {
		t.Fatalf("reported fingerprint %v, want %s", m["cert_sha256"], fp1)
	}
	if got := servedFingerprint(t, sp); got != fp1 {
		t.Fatalf("served %s, want the owner's certificate %s", got, fp1)
	}
	// a renewal: the files change on disk, no restart needed
	time.Sleep(20 * time.Millisecond)
	_, _, fp2 := writeTestCert(t, dir, "first.example") // overwrites first.example.crt/.key
	future := time.Now().Add(2 * time.Second)
	os.Chtimes(cp, future, future)
	os.Chtimes(kp, future, future)
	if got := servedFingerprint(t, sp); got != fp2 {
		t.Fatalf("after renewal served %s, want %s", got, fp2)
	}
	// a half-written renewal must not take the door down
	os.WriteFile(cp, []byte("garbage"), 0644)
	future = future.Add(2 * time.Second)
	os.Chtimes(cp, future, future)
	if got := servedFingerprint(t, sp); got != fp2 {
		t.Fatalf("broken renewal changed the served certificate to %s", got)
	}
}
