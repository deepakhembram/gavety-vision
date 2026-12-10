package main

// sidecar.go - "sidecar mode": Frigate runs as a SECOND SERVICE in the same compose file instead of
// being started through the host's Docker socket. Needed where the socket is not allowed (for example
// Gavety's deploy-from-git, which refuses apps that mount it) and handy on any compose host.
//
// Turn it on with GAVETY_FRIGATE_MODE=sidecar. Then:
//   - the config is written to GAVETY_FRIGATE_CONFIG (a volume shared with the Frigate service)
//   - Frigate is reloaded with its own HTTP API (POST /api/restart), not "docker run"
//   - camera pictures are measured / tested with ffprobe inside THIS container (the image's "sidecar" target has it)
//   - Frigate's media volume is mounted here too (GAVETY_FRIGATE_MEDIA), for the storage limits
// Without GAVETY_FRIGATE_MODE nothing here is used and the Docker path behaves exactly as before.

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// rtspCredsRe finds "rtsp://user:password@" so the password never reaches the screen or the log.
var rtspCredsRe = regexp.MustCompile(`(rtsp://)[^/@\s]*@`)

func hideCreds(s string) string { return rtspCredsRe.ReplaceAllString(s, "${1}***@") }

// lastLines keeps the end of ffprobe's output: the reason is there, the banner is not worth showing.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

var (
	frigateSidecar        bool             // GAVETY_FRIGATE_MODE=sidecar
	frigateConfigOverride string           // GAVETY_FRIGATE_CONFIG, e.g. /config/config.yml
	frigateMediaOverride  string           // GAVETY_FRIGATE_MEDIA, e.g. /media/frigate
	frigateRTSP           = "frigate:8554" // GAVETY_FRIGATE_RTSP: Frigate's go2rtc restream as seen from here
	ffprobeBin            = "ffprobe"      // tests substitute a fake
	sidecarHTTP           = &http.Client{Timeout: 15 * time.Second}
	sidecarRestartWait    = 3 * time.Second // let the old Frigate go away before polling
	sidecarUpTimeout      = 120 * time.Second
)

// placeholderFrigateConfig is Frigate's documented minimum: one disabled dummy camera. It lets the
// Frigate service start before any real camera has been added.
const placeholderFrigateConfig = `mqtt:
  enabled: false

cameras:
  dummy_camera:
    enabled: false
    ffmpeg:
      inputs:
        - path: rtsp://127.0.0.1:554/rtsp
          roles:
            - detect

version: 0.17-0
`

// initSidecar reads the settings and writes the placeholder config if there is none yet.
func initSidecar() {
	frigateSidecar = os.Getenv("GAVETY_FRIGATE_MODE") == "sidecar"
	if !frigateSidecar {
		return
	}
	frigateConfigOverride = os.Getenv("GAVETY_FRIGATE_CONFIG")
	frigateMediaOverride = os.Getenv("GAVETY_FRIGATE_MEDIA")
	frigateRTSP = env("GAVETY_FRIGATE_RTSP", frigateRTSP)
	if _, err := exec.LookPath(ffprobeBin); err != nil {
		log.Printf("sidecar: WARNING ffprobe not found (%v): camera tests will fail", err)
	}
	log.Printf("sidecar mode ON: frigate=%s rtsp=%s config=%s media=%s", frigateBaseURL, frigateRTSP, configFile(), visionStoragePath())
	if p := configFile(); p != "" {
		if _, err := os.Stat(p); err != nil {
			os.MkdirAll(filepath.Dir(p), 0755)
			os.WriteFile(p, []byte(placeholderFrigateConfig), 0644)
		}
	}
}

// ffprobeRun runs ffprobe here and returns its combined output.
func ffprobeRun(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobeBin, append([]string{"-hide_banner"}, args...)...)
	cmd.WaitDelay = 2 * time.Second // never wait on a stuck pipe after the kill
	start := time.Now()
	raw, err := cmd.CombinedOutput()
	out := hideCreds(string(raw))
	log.Printf("sidecar: ffprobe finished in %s (err=%v) %s", time.Since(start).Round(time.Millisecond), err, lastLines(out, 3))
	return out, err
}

// sidecarDetectResolution is detectCameraResolution for sidecar mode: probe Frigate's restream.
func sidecarDetectResolution(streamName string) (camDimensions, error) {
	out, err := ffprobeRun(60*time.Second,
		"-rtsp_transport", "tcp", "-analyzeduration", "15000000", "-probesize", "10000000",
		fmt.Sprintf("rtsp://%s/%s", frigateRTSP, streamName))
	if dims, perr := parseFFprobeResolution(out); perr == nil {
		return dims, nil // ffprobe can exit non-zero even when it printed the stream info
	}
	if err != nil {
		return camDimensions{}, fmt.Errorf("ffprobe failed for %s: %v - %s", streamName, err, out)
	}
	return camDimensions{}, fmt.Errorf("could not find video resolution in ffprobe output")
}

// sidecarTestConnection is testDeviceConnection for sidecar mode.
func sidecarTestConnection(dev VisionDevice) error {
	log.Printf("sidecar: testing camera %s:%d", dev.IP, dev.Port)
	// Short probe on purpose: this runs behind proxies that give up after about 30 s.
	out, err := ffprobeRun(20*time.Second,
		"-timeout", "8000000", "-rtsp_transport", "tcp",
		"-analyzeduration", "5000000", "-probesize", "2000000",
		buildStreamURL(dev, 1, false))
	if _, perr := parseFFprobeResolution(out); perr == nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not connect: %v - %s", err, lastLines(out, 3))
	}
	return fmt.Errorf("connected, but no video stream found - check the port and stream path: %s", lastLines(out, 3))
}

func sidecarFrigateUp() bool {
	resp, err := sidecarHTTP.Get(strings.TrimRight(frigateBaseURL, "/") + "/api/version")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == 200
}

// sidecarReloadFrigate makes the Frigate service re-read the config file: restart it through its API,
// then wait until it answers again.
func sidecarReloadFrigate() error {
	os.MkdirAll(visionStoragePath(), 0755)
	req, _ := http.NewRequest("POST", strings.TrimRight(frigateBaseURL, "/")+"/api/restart", nil)
	log.Printf("sidecar: asking Frigate to restart (%s)", frigateBaseURL)
	resp, err := sidecarHTTP.Do(req)
	if err != nil {
		// Not up yet (it may still be starting with the placeholder config): that is fine, it reads
		// the new file when it starts. We still wait for it below.
		if !sidecarWaitUp() {
			return fmt.Errorf("the Frigate service is not answering at %s: is the 'frigate' service running? (%v)", frigateBaseURL, err)
		}
		return nil
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("Frigate refused the restart (HTTP %d)", resp.StatusCode)
	}
	time.Sleep(sidecarRestartWait)
	if !sidecarWaitUp() {
		return fmt.Errorf("Frigate did not come back within %s after the restart; check its logs (a camera address or password may be wrong)", sidecarUpTimeout)
	}
	return nil
}

func sidecarWaitUp() bool {
	deadline := time.Now().Add(sidecarUpTimeout)
	for time.Now().Before(deadline) {
		if sidecarFrigateUp() {
			return true
		}
		time.Sleep(time.Second)
	}
	return false
}
