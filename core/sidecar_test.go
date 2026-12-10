package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// sidecarSetup turns sidecar mode on against a fake Frigate (HTTP) and a fake ffprobe, and makes
// "docker" a script that FAILS so any accidental docker call is caught.
func sidecarSetup(t *testing.T) (srv *httptest.Server, restarts *int32, probes *string) {
	t.Helper()
	dir := t.TempDir()
	stateDir = filepath.Join(dir, "state")
	hddRoot = filepath.Join(dir, "hdd")
	applySettle = 0

	// docker must never be called in sidecar mode
	bad := filepath.Join(dir, "docker")
	os.WriteFile(bad, []byte("#!/bin/sh\necho DOCKER-WAS-CALLED >&2\nexit 99\n"), 0755)
	dockerBin = bad

	// fake ffprobe: logs its arguments, answers with a 1920x1080 stream unless the url says "bad"
	logf := filepath.Join(dir, "ffprobe.log")
	fp := filepath.Join(dir, "ffprobe")
	os.WriteFile(fp, []byte("#!/bin/sh\necho \"$@\" >> "+logf+"\ncase \"$*\" in\n *bad.example*) echo 'Connection refused'; exit 1 ;;\nesac\necho '  Stream #0:0: Video: h264 (High), yuv420p, 1920x1080, 25 fps'\n"), 0755)
	ffprobeBin = fp

	var n int32
	restarts = &n
	fr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/version":
			w.Write([]byte("0.17.0"))
		case "/api/restart":
			atomic.AddInt32(&n, 1)
			w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fr.Close)

	oldURL, oldWait, oldUp := frigateBaseURL, sidecarRestartWait, sidecarUpTimeout
	frigateBaseURL, sidecarRestartWait, sidecarUpTimeout = fr.URL, 0, 5*time.Second
	oldSide, oldCfg, oldMedia, oldRTSP := frigateSidecar, frigateConfigOverride, frigateMediaOverride, frigateRTSP
	t.Cleanup(func() {
		frigateBaseURL, sidecarRestartWait, sidecarUpTimeout = oldURL, oldWait, oldUp
		frigateSidecar, frigateConfigOverride, frigateMediaOverride, frigateRTSP = oldSide, oldCfg, oldMedia, oldRTSP
	})
	t.Setenv("GAVETY_FRIGATE_MODE", "sidecar")
	t.Setenv("GAVETY_FRIGATE_CONFIG", filepath.Join(dir, "config", "config.yml"))
	t.Setenv("GAVETY_FRIGATE_MEDIA", filepath.Join(dir, "media"))
	t.Setenv("GAVETY_FRIGATE_RTSP", "frigate:8554")
	initSidecar()

	srv = httptest.NewServer(newMux(testToken))
	t.Cleanup(srv.Close)
	s := logf
	probes = &s
	return
}

func TestSidecar_PlaceholderConfigWritten(t *testing.T) {
	sidecarSetup(t)
	b, err := os.ReadFile(configFile())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "dummy_camera") || !strings.Contains(string(b), "enabled: false") {
		t.Fatalf("placeholder config missing:\n%s", b)
	}
	if !strings.HasSuffix(configFile(), filepath.Join("config", "config.yml")) {
		t.Fatalf("config must go to the shared volume path, got %s", configFile())
	}
}

func TestSidecar_ApplyUsesFrigateApiAndFfprobeNotDocker(t *testing.T) {
	srv, restarts, probes := sidecarSetup(t)
	call(t, srv, "POST", "/v1/devices", `{"id":"cam1","nickname":"Gate","ip":"10.0.0.5","username":"admin","password":"p"}`, true)
	_, m := call(t, srv, "POST", "/v1/apply", "", true)
	if m["status"] != "ok" {
		t.Fatalf("apply: %v", m)
	}
	cfg, _ := os.ReadFile(configFile())
	s := string(cfg)
	if !strings.Contains(s, "width: 1920") || !strings.Contains(s, "height: 1080") || !strings.Contains(s, "cam1_ch1_sub") {
		t.Fatalf("final config must carry the DETECTED 1920x1080:\n%s", s)
	}
	if strings.Contains(s, "dummy_camera") {
		t.Fatalf("placeholder must be replaced:\n%s", s)
	}
	if n := atomic.LoadInt32(restarts); n != 2 {
		t.Fatalf("Frigate must be restarted twice (two-pass) through its API, got %d", n)
	}
	p, _ := os.ReadFile(*probes)
	if !strings.Contains(string(p), "rtsp://frigate:8554/cam1_ch1_sub") {
		t.Fatalf("resolution must be probed on Frigate's restream, got:\n%s", p)
	}
}

func TestSidecar_TestConnectionAndInfo(t *testing.T) {
	srv, _, _ := sidecarSetup(t)
	_, m := call(t, srv, "POST", "/v1/devices/test", `{"ip":"10.0.0.9","username":"a","password":"b"}`, true)
	if m["status"] != "ok" {
		t.Fatalf("good camera: %v", m)
	}
	_, m = call(t, srv, "POST", "/v1/devices/test", `{"ip":"bad.example","username":"a","password":"b"}`, true)
	if m["status"] != "error" || !strings.Contains(m["message"].(string), "could not connect") {
		t.Fatalf("bad camera: %v", m)
	}
	_, m = call(t, srv, "GET", "/v1/info", "", true)
	if !strings.Contains(m["frigate_container"].(string), "running") {
		t.Fatalf("info must report the sidecar Frigate as running: %v", m)
	}
}

func TestSidecar_FrigateDown(t *testing.T) {
	srv, _, _ := sidecarSetup(t)
	frigateBaseURL = "http://127.0.0.1:1" // nothing listens
	sidecarUpTimeout = 1500 * time.Millisecond
	call(t, srv, "POST", "/v1/devices", `{"id":"cam1","nickname":"Gate","ip":"10.0.0.5","username":"admin","password":"p"}`, true)
	_, m := call(t, srv, "POST", "/v1/apply", "", true)
	if m["status"] != "error" || !strings.Contains(m["message"].(string), "frigate") && !strings.Contains(strings.ToLower(m["message"].(string)), "frigate") {
		t.Fatalf("must explain that the Frigate service is not answering: %v", m)
	}
}

func TestSidecar_ErrorHidesPasswordAndBanner(t *testing.T) {
	srv, _, _ := sidecarSetup(t)
	// a fake ffprobe that behaves like the real one on a wrong password: long banner, then the URL with the password
	dir := t.TempDir()
	fp := filepath.Join(dir, "ffprobe")
	os.WriteFile(fp, []byte("#!/bin/sh\nfor i in 1 2 3 4 5 6 7 8; do echo \"  libavutil 58. 29.100 / 58. 29.100\"; done\necho \"rtsp://admin:SECRET123@192.168.29.164:554/x: Server returned 401 Unauthorized\"\nexit 1\n"), 0755)
	ffprobeBin = fp
	_, m := call(t, srv, "POST", "/v1/devices/test", `{"ip":"10.0.0.9","username":"admin","password":"SECRET123"}`, true)
	msg, _ := m["message"].(string)
	if m["status"] != "error" || strings.Contains(msg, "SECRET123") || len(msg) > 300 || !strings.Contains(msg, "401 Unauthorized") {
		t.Fatalf("error must name the reason, and hide the password and stay short: %q", msg)
	}
}
