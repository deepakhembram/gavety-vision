package main

// public_store.go - settings and API keys for the PUBLIC API (the one outside apps use to read
// camera snapshots and live video).
//
// The public API is separate from the loopback control API (api.go):
//   - it listens on its own ports, off by default, and only ever serves read-only camera access;
//   - every caller needs an API key made by the owner;
//   - a key is shown ONCE when created. Only a SHA-256 hash is stored, so a stolen state folder
//     does not give anyone a working key.
//
// Everything lives in one file, vision_public.json, written atomically with mode 0600.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

func publicFile() string { return filepath.Join(stateDir, "vision_public.json") }

// PublicLimits are the viewer limits. A "viewer" is one open live stream; snapshots are not
// viewers but are rate limited. 0 means "use the default".
type PublicLimits struct {
	MaxPerKey          int    `json:"max_viewers_per_key"`
	MaxPerCamera       int    `json:"max_viewers_per_camera"`
	MaxTotal           int    `json:"max_viewers_total"`
	MaxSessionMinutes  int    `json:"max_session_minutes"`
	IdleTimeoutSeconds int    `json:"idle_timeout_seconds"` // a viewer that stops reading this long is dropped
	SnapshotRatePerMin int    `json:"snapshot_rate_per_min"`
	MJPEGMaxFPS        int    `json:"mjpeg_max_fps"`
	WhenFull           string `json:"when_full"` // "reject" (default) or "drop_oldest"
}

// InternetLimits apply on top of PublicLimits to callers from outside the LAN. Defaults are strict
// because home/office upload bandwidth is small and these callers are the least known.
type InternetLimits struct {
	MaxTotal  int `json:"max_viewers_total"`
	MaxPerKey int `json:"max_viewers_per_key"`
	MaxFPS    int `json:"mjpeg_max_fps"`
}

type PublicSettings struct {
	HTTPEnabled     bool           `json:"http_enabled"`
	HTTPPort        int            `json:"http_port"`
	HTTPSEnabled    bool           `json:"https_enabled"`
	HTTPSPort       int            `json:"https_port"`
	HTTPSNames      []string       `json:"https_names"`      // extra names/IPs put in the self-signed certificate (the box's LAN IP, host name)
	InternetEnabled bool           `json:"internet_enabled"` // let keys marked "any" in from outside the LAN, over HTTPS only
	Limits          PublicLimits   `json:"limits"`
	Internet        InternetLimits `json:"internet_limits"`
	// Reverse proxy (Caddy, nginx, a tunnel) in front: only these addresses/ranges are believed when they
	// send X-Forwarded-For / X-Forwarded-Proto. Empty = nobody is trusted (headers are ignored).
	TrustedProxies []string `json:"trusted_proxies"`
	// Your own certificate (for example from Let's Encrypt) for the HTTPS door, instead of the self-signed
	// one. Paths are inside the container/host the core runs on. Renewed files are picked up automatically.
	TLSCertFile string `json:"tls_cert_file"`
	TLSKeyFile  string `json:"tls_key_file"`
}

const (
	defaultHTTPPort  = 5180
	defaultHTTPSPort = 5181
)

// withDefaults fills every unset field. Limits are applied at use time too, so a half-empty
// settings file from an older version never turns a limit into "unlimited".
func (s PublicSettings) withDefaults() PublicSettings {
	if s.HTTPPort == 0 {
		s.HTTPPort = defaultHTTPPort
	}
	if s.HTTPSPort == 0 {
		s.HTTPSPort = defaultHTTPSPort
	}
	l := &s.Limits
	if l.MaxPerKey <= 0 {
		l.MaxPerKey = 2
	}
	if l.MaxPerCamera <= 0 {
		l.MaxPerCamera = 5
	}
	if l.MaxTotal <= 0 {
		l.MaxTotal = 10
	}
	if l.MaxSessionMinutes <= 0 {
		l.MaxSessionMinutes = 60
	}
	if l.IdleTimeoutSeconds <= 0 {
		l.IdleTimeoutSeconds = 15
	}
	if l.SnapshotRatePerMin <= 0 {
		l.SnapshotRatePerMin = 60
	}
	if l.MJPEGMaxFPS <= 0 {
		l.MJPEGMaxFPS = 5
	}
	if s.Internet.MaxTotal <= 0 {
		s.Internet.MaxTotal = 3
	}
	if s.Internet.MaxPerKey <= 0 {
		s.Internet.MaxPerKey = 1
	}
	if s.Internet.MaxFPS <= 0 {
		s.Internet.MaxFPS = 2
	}
	if l.WhenFull == "" {
		l.WhenFull = "reject" // an unknown value is caught by validate(); at use time anything but "drop_oldest" rejects
	}
	return s
}

func (s PublicSettings) validate() error {
	for _, p := range []int{s.HTTPPort, s.HTTPSPort} {
		if p < 1024 || p > 65535 {
			return fmt.Errorf("port %d is not allowed (use 1024-65535)", p)
		}
		if p == 5160 || p == 5150 || p == 5170 {
			return fmt.Errorf("port %d is used by Gavety Vision itself", p)
		}
	}
	if s.HTTPPort == s.HTTPSPort {
		return errors.New("HTTP and HTTPS need different ports")
	}
	if len(s.HTTPSNames) > 20 {
		return errors.New("too many certificate names (max 20)")
	}
	for _, n := range s.HTTPSNames {
		if n == "" || len(n) > 253 || strings.ContainsAny(n, " /\\\"'") {
			return fmt.Errorf("bad certificate name %q", n)
		}
	}
	if _, err := parseNets(s.TrustedProxies); err != nil {
		return fmt.Errorf("trusted_proxies: %v", err)
	}
	if len(s.TrustedProxies) > 50 {
		return errors.New("too many trusted_proxies (max 50)")
	}
	if (s.TLSCertFile == "") != (s.TLSKeyFile == "") {
		return errors.New("set both tls_cert_file and tls_key_file, or neither")
	}
	if s.TLSCertFile != "" {
		if _, err := tls.LoadX509KeyPair(s.TLSCertFile, s.TLSKeyFile); err != nil {
			return fmt.Errorf("certificate files cannot be used: %v", err)
		}
	}
	for _, v := range []int{s.Internet.MaxTotal, s.Internet.MaxPerKey, s.Internet.MaxFPS} {
		if v < 0 || v > 1000 {
			return errors.New("an internet limit is out of range")
		}
	}
	if s.Internet.MaxFPS > 30 {
		return errors.New("internet mjpeg_max_fps cannot be above 30")
	}
	l := s.Limits
	for _, v := range []int{l.MaxPerKey, l.MaxPerCamera, l.MaxTotal, l.MaxSessionMinutes, l.IdleTimeoutSeconds, l.SnapshotRatePerMin, l.MJPEGMaxFPS} {
		if v < 0 || v > 100000 {
			return errors.New("a limit is out of range")
		}
	}
	if l.MJPEGMaxFPS > 30 {
		return errors.New("mjpeg_max_fps cannot be above 30")
	}
	if l.WhenFull != "" && l.WhenFull != "reject" && l.WhenFull != "drop_oldest" {
		return errors.New(`when_full must be "reject" or "drop_oldest"`)
	}
	return nil
}

// PublicKey is one API key. Cameras limits what it can see; AllCameras means every camera, including
// ones added later.
type PublicKey struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Hash        string   `json:"hash,omitempty"` // hex SHA-256 of the secret; never sent to a caller
	Prefix      string   `json:"prefix"`         // what the owner sees to recognise the key, e.g. "gvk_ab12cd34"
	AllCameras  bool     `json:"all_cameras"`
	Cameras     []string `json:"cameras"`
	CanSnapshot bool     `json:"can_snapshot"`
	CanLive     bool     `json:"can_live"`
	CanIngest   bool     `json:"can_ingest"`  // may send events (counts, detections) from another machine; default off
	From        string   `json:"from"`        // "lan" (default) or "any" (also from the internet, over HTTPS)
	MaxViewers  int      `json:"max_viewers"` // 0 = use the global per-key limit
	AllowedIPs  []string `json:"allowed_ips"` // empty = any address; else the key only works from these (the calling app's server)
	ExpiresAt   int64    `json:"expires_at"`  // unix seconds, 0 = never
	CreatedAt   int64    `json:"created_at"`
	LastUsedAt  int64    `json:"last_used_at"`
	Revoked     bool     `json:"revoked"`
}

type publicState struct {
	Settings PublicSettings `json:"settings"`
	Keys     []PublicKey    `json:"keys"`
}

var publicMu sync.Mutex // guards the file and the keys' in-memory copy

func loadPublicStateLocked() publicState {
	var st publicState
	if b, err := os.ReadFile(publicFile()); err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

func savePublicStateLocked(st publicState) error {
	os.MkdirAll(stateDir, 0700)
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := publicFile() + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, publicFile())
}

func loadPublicSettings() PublicSettings {
	publicMu.Lock()
	defer publicMu.Unlock()
	return loadPublicStateLocked().Settings.withDefaults()
}

func savePublicSettings(s PublicSettings) error {
	if err := s.withDefaults().validate(); err != nil {
		return err
	}
	publicMu.Lock()
	defer publicMu.Unlock()
	st := loadPublicStateLocked()
	st.Settings = s
	return savePublicStateLocked(st)
}

// listPublicKeys returns the keys with the hash removed.
func listPublicKeys() []PublicKey {
	publicMu.Lock()
	defer publicMu.Unlock()
	keys := loadPublicStateLocked().Keys
	out := make([]PublicKey, len(keys))
	for i, k := range keys {
		k.Hash = ""
		out[i] = k
	}
	return out
}

func hashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Key format: gvk_<8 hex id>_<48 hex secret>. Both parts are hex, so splitting on "_" is safe.
const keyPrefix = "gvk_"

type NewKeyRequest struct {
	Name          string   `json:"name"`
	AllCameras    bool     `json:"all_cameras"`
	Cameras       []string `json:"cameras"`
	CanSnapshot   *bool    `json:"can_snapshot"` // default true
	CanLive       *bool    `json:"can_live"`     // default true
	CanIngest     *bool    `json:"can_ingest"`   // default false
	From          string   `json:"from"`
	MaxViewers    int      `json:"max_viewers"`
	ExpiresInDays int      `json:"expires_in_days"` // 0 = never
	AllowedIPs    []string `json:"allowed_ips"`
}

func (r *NewKeyRequest) normalize() error {
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" || len(r.Name) > 80 {
		return errors.New("a key needs a name (up to 80 characters)")
	}
	if r.From == "" {
		r.From = "lan"
	}
	if r.From != "lan" && r.From != "any" {
		return errors.New(`"from" must be "lan" or "any"`)
	}
	if !r.AllCameras && len(r.Cameras) == 0 {
		return errors.New("choose at least one camera, or set all_cameras")
	}
	for _, c := range r.Cameras {
		if !deviceIDRe.MatchString(c) {
			return fmt.Errorf("bad camera id %q", c)
		}
	}
	if r.MaxViewers < 0 || r.MaxViewers > 1000 || r.ExpiresInDays < 0 || r.ExpiresInDays > 3650 {
		return errors.New("max_viewers or expires_in_days is out of range")
	}
	if len(r.AllowedIPs) > 50 {
		return errors.New("too many allowed_ips (max 50)")
	}
	if _, err := parseNets(r.AllowedIPs); err != nil {
		return fmt.Errorf("allowed_ips: %v", err)
	}
	return nil
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// createPublicKey stores a new key and returns it WITH its secret. This is the only time the secret exists.
func createPublicKey(req NewKeyRequest) (PublicKey, string, error) {
	if err := req.normalize(); err != nil {
		return PublicKey{}, "", err
	}
	publicMu.Lock()
	defer publicMu.Unlock()
	st := loadPublicStateLocked()
	if len(st.Keys) >= 500 {
		return PublicKey{}, "", errors.New("too many keys (max 500); delete old revoked ones")
	}
	id := randHex(4)
	secret := randHex(24)
	k := PublicKey{
		ID: id, Name: req.Name, Hash: hashSecret(secret), Prefix: keyPrefix + id,
		AllCameras: req.AllCameras, Cameras: req.Cameras,
		CanSnapshot: boolOr(req.CanSnapshot, true), CanLive: boolOr(req.CanLive, true), CanIngest: boolOr(req.CanIngest, false),
		From: req.From, MaxViewers: req.MaxViewers, AllowedIPs: req.AllowedIPs, CreatedAt: time.Now().Unix(),
	}
	if req.ExpiresInDays > 0 {
		k.ExpiresAt = time.Now().Add(time.Duration(req.ExpiresInDays) * 24 * time.Hour).Unix()
	}
	st.Keys = append(st.Keys, k)
	if err := savePublicStateLocked(st); err != nil {
		return PublicKey{}, "", err
	}
	k.Hash = ""
	return k, keyPrefix + id + "_" + secret, nil
}

// UpdateKeyRequest changes a key. Only the fields that are present change; the secret never changes.
type UpdateKeyRequest struct {
	Name          *string   `json:"name"`
	AllCameras    *bool     `json:"all_cameras"`
	Cameras       *[]string `json:"cameras"`
	CanSnapshot   *bool     `json:"can_snapshot"`
	CanLive       *bool     `json:"can_live"`
	CanIngest     *bool     `json:"can_ingest"`
	From          *string   `json:"from"`
	MaxViewers    *int      `json:"max_viewers"`
	ExpiresInDays *int      `json:"expires_in_days"` // 0 = never expires
	AllowedIPs    *[]string `json:"allowed_ips"`
}

func updatePublicKey(id string, u UpdateKeyRequest) (PublicKey, error) {
	publicMu.Lock()
	defer publicMu.Unlock()
	st := loadPublicStateLocked()
	for i := range st.Keys {
		k := &st.Keys[i]
		if k.ID != id {
			continue
		}
		if k.Revoked {
			return PublicKey{}, errors.New("this key is revoked; create a new one")
		}
		if u.Name != nil {
			n := strings.TrimSpace(*u.Name)
			if n == "" || len(n) > 80 {
				return PublicKey{}, errors.New("a key needs a name (up to 80 characters)")
			}
			k.Name = n
		}
		if u.AllCameras != nil {
			k.AllCameras = *u.AllCameras
		}
		if u.Cameras != nil {
			for _, c := range *u.Cameras {
				if !deviceIDRe.MatchString(c) {
					return PublicKey{}, fmt.Errorf("bad camera id %q", c)
				}
			}
			k.Cameras = *u.Cameras
		}
		if !k.AllCameras && len(k.Cameras) == 0 {
			return PublicKey{}, errors.New("choose at least one camera, or set all_cameras")
		}
		if u.CanSnapshot != nil {
			k.CanSnapshot = *u.CanSnapshot
		}
		if u.CanLive != nil {
			k.CanLive = *u.CanLive
		}
		if u.CanIngest != nil {
			k.CanIngest = *u.CanIngest
		}
		if u.From != nil {
			if *u.From != "lan" && *u.From != "any" {
				return PublicKey{}, errors.New(`"from" must be "lan" or "any"`)
			}
			k.From = *u.From
		}
		if u.MaxViewers != nil {
			if *u.MaxViewers < 0 || *u.MaxViewers > 1000 {
				return PublicKey{}, errors.New("max_viewers is out of range")
			}
			k.MaxViewers = *u.MaxViewers
		}
		if u.AllowedIPs != nil {
			if len(*u.AllowedIPs) > 50 {
				return PublicKey{}, errors.New("too many allowed_ips (max 50)")
			}
			if _, err := parseNets(*u.AllowedIPs); err != nil {
				return PublicKey{}, fmt.Errorf("allowed_ips: %v", err)
			}
			k.AllowedIPs = *u.AllowedIPs
		}
		if u.ExpiresInDays != nil {
			if *u.ExpiresInDays < 0 || *u.ExpiresInDays > 3650 {
				return PublicKey{}, errors.New("expires_in_days is out of range")
			}
			if *u.ExpiresInDays == 0 {
				k.ExpiresAt = 0
			} else {
				k.ExpiresAt = time.Now().Add(time.Duration(*u.ExpiresInDays) * 24 * time.Hour).Unix()
			}
		}
		if err := savePublicStateLocked(st); err != nil {
			return PublicKey{}, err
		}
		out := *k
		out.Hash = ""
		return out, nil
	}
	return PublicKey{}, errors.New("key not found")
}

// revokePublicKey marks the key revoked (it stays in the list so the log still makes sense).
func revokePublicKey(id string) error {
	publicMu.Lock()
	defer publicMu.Unlock()
	st := loadPublicStateLocked()
	for i := range st.Keys {
		if st.Keys[i].ID == id {
			st.Keys[i].Revoked = true
			return savePublicStateLocked(st)
		}
	}
	return errors.New("key not found")
}

// purgePublicKey removes a REVOKED key from the list for good.
func purgePublicKey(id string) error {
	publicMu.Lock()
	defer publicMu.Unlock()
	st := loadPublicStateLocked()
	for i := range st.Keys {
		if st.Keys[i].ID == id {
			if !st.Keys[i].Revoked {
				return errors.New("revoke the key first")
			}
			st.Keys = append(st.Keys[:i], st.Keys[i+1:]...)
			return savePublicStateLocked(st)
		}
	}
	return errors.New("key not found")
}

var errBadKey = errors.New("invalid key")

// dummyHash is compared against when the key id is unknown, so a wrong id and a wrong secret
// take about the same time.
var dummyHash = hashSecret("no-such-key")

// verifyPublicKey checks a raw "gvk_<id>_<secret>" and returns the key. The reason for any failure is
// deliberately not told to the caller (the audit log has it).
func verifyPublicKey(raw string) (PublicKey, string, error) {
	rest := strings.TrimPrefix(raw, keyPrefix)
	if rest == raw {
		return PublicKey{}, "malformed", errBadKey
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 2 || len(parts[0]) != 8 || len(parts[1]) != 48 {
		return PublicKey{}, "malformed", errBadKey
	}
	id, secret := parts[0], parts[1]
	publicMu.Lock()
	keys := loadPublicStateLocked().Keys
	publicMu.Unlock()
	want := dummyHash
	var found *PublicKey
	for i := range keys {
		if keys[i].ID == id {
			found = &keys[i]
			want = keys[i].Hash
			break
		}
	}
	ok := subtle.ConstantTimeCompare([]byte(hashSecret(secret)), []byte(want)) == 1
	if found == nil || !ok {
		return PublicKey{}, "wrong key", errBadKey
	}
	if found.Revoked {
		return PublicKey{}, "revoked", errBadKey
	}
	if found.ExpiresAt > 0 && time.Now().Unix() >= found.ExpiresAt {
		return PublicKey{}, "expired", errBadKey
	}
	return *found, "", nil
}

// getPublicKey returns a key by id if it is still valid (not revoked or expired).
func getPublicKey(id string) (PublicKey, bool) {
	publicMu.Lock()
	defer publicMu.Unlock()
	for _, k := range loadPublicStateLocked().Keys {
		if k.ID == id {
			if k.Revoked || (k.ExpiresAt > 0 && time.Now().Unix() >= k.ExpiresAt) {
				return PublicKey{}, false
			}
			return k, true
		}
	}
	return PublicKey{}, false
}

// touchPublicKey records "last used". Called at most about once a minute per key.
func touchPublicKey(id string) {
	publicMu.Lock()
	defer publicMu.Unlock()
	st := loadPublicStateLocked()
	for i := range st.Keys {
		if st.Keys[i].ID == id {
			st.Keys[i].LastUsedAt = time.Now().Unix()
			savePublicStateLocked(st)
			return
		}
	}
}

func (k PublicKey) allows(cam string) bool {
	if k.AllCameras {
		return true
	}
	for _, c := range k.Cameras {
		if c == cam {
			return true
		}
	}
	return false
}
