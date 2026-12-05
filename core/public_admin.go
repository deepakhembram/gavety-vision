package main

// public_admin.go - how the OWNER manages the public API. These are part of the loopback control API
// (bearer GAVETY_CORE_TOKEN, same as /v1/devices), never reachable from the public ports.
//
//   GET    /v1/public/settings            settings, certificate fingerprint, whether the doors are open
//   POST   /v1/public/settings            change settings (opens/closes the doors at once)
//   GET    /v1/public/keys                list keys (no secrets)
//   POST   /v1/public/keys                create a key; the secret is in this one reply and nowhere else
//   POST   /v1/public/keys/{id}           change a key (cameras, limits, expiry, ...)
//   DELETE /v1/public/keys/{id}           revoke the key and end its open streams; ?purge=1 removes a revoked key
//   GET    /v1/public/sessions            who is watching right now
//   POST   /v1/public/sessions/{id}/kick  disconnect one viewer
//   GET    /v1/public/audit               what happened (?limit=&key=&camera=)

import (
	"encoding/json"
	"fmt"
	"net/http"
)

func registerPublicAdmin(mux *http.ServeMux, a func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /v1/public/settings", a(apiPublicGetSettings))
	mux.HandleFunc("POST /v1/public/settings", a(apiPublicSaveSettings))
	mux.HandleFunc("GET /v1/public/keys", a(apiPublicListKeys))
	mux.HandleFunc("POST /v1/public/keys", a(apiPublicCreateKey))
	mux.HandleFunc("POST /v1/public/keys/{id}", a(apiPublicUpdateKey))
	mux.HandleFunc("DELETE /v1/public/keys/{id}", a(apiPublicRevokeKey))
	mux.HandleFunc("GET /v1/public/sessions", a(apiPublicSessions))
	mux.HandleFunc("POST /v1/public/sessions/{id}/kick", a(apiPublicKick))
	mux.HandleFunc("GET /v1/public/audit", a(apiPublicAudit))
}

func apiPublicGetSettings(w http.ResponseWriter, r *http.Request) {
	st := pubL.status()
	st["status"] = "ok"
	cur := loadPublicSettings()
	st["settings"] = cur
	st["cert_sha256"] = certFingerprint(cur)
	st["warnings"] = publicWarnings(cur)
	st["cameras"] = allCameras()
	writeJSON(w, st)
}

func apiPublicSaveSettings(w http.ResponseWriter, r *http.Request) {
	// Start from what is saved: fields the caller leaves out keep their value (so sending only a new
	// limit can never switch the doors off by accident).
	s := loadPublicSettings()
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&s); err != nil {
		writeJSON(w, errBody("invalid request"))
		return
	}
	s = s.withDefaults()
	if err := s.validate(); err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	if err := savePublicSettings(s); err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	pubL.apply(s)
	if !s.InternetEnabled { // turning the internet off ends the streams that came from it
		getPub().kickMatching("internet access turned off", func(ss *pubSession) bool { return ss.From == "internet" })
	}
	st := pubL.status()
	st["status"] = "ok"
	cur := loadPublicSettings()
	st["settings"] = cur
	st["cert_sha256"] = certFingerprint(cur)
	st["warnings"] = publicWarnings(cur)
	writeJSON(w, st)
}

func apiPublicListKeys(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"status": "ok", "keys": listPublicKeys()})
}

func apiPublicCreateKey(w http.ResponseWriter, r *http.Request) {
	var req NewKeyRequest
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, errBody("invalid request"))
		return
	}
	if err := checkCamerasExist(req.Cameras); err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	k, secret, err := createPublicKey(req)
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	getPub().audit(auditRec{Event: "key_created", KeyID: k.ID, KeyName: k.Name})
	writeJSON(w, map[string]interface{}{
		"status": "ok", "key": k, "secret": secret,
		"message": "Copy the secret now. It is shown only once and cannot be recovered.",
	})
}

func checkCamerasExist(ids []string) error {
	for _, id := range ids {
		if !cameraKnown(id) {
			return fmt.Errorf("unknown camera %q", id)
		}
	}
	return nil
}

func apiPublicUpdateKey(w http.ResponseWriter, r *http.Request) {
	var u UpdateKeyRequest
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&u); err != nil {
		writeJSON(w, errBody("invalid request"))
		return
	}
	if u.Cameras != nil {
		if err := checkCamerasExist(*u.Cameras); err != nil {
			writeJSON(w, errBody(err.Error()))
			return
		}
	}
	id := r.PathValue("id")
	k, err := updatePublicKey(id, u)
	if err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	// Streams that are open must not outlive a narrower scope.
	getPub().kickMatching("key settings changed", func(s *pubSession) bool {
		return s.KeyID == id && (!k.CanLive || !k.allows(s.Camera) || (k.From == "lan" && s.From != "lan"))
	})
	getPub().audit(auditRec{Event: "key_updated", KeyID: k.ID, KeyName: k.Name})
	writeJSON(w, map[string]interface{}{"status": "ok", "key": k})
}

func apiPublicRevokeKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if r.URL.Query().Get("purge") == "1" {
		if err := purgePublicKey(id); err != nil {
			writeJSON(w, errBody(err.Error()))
			return
		}
		getPub().audit(auditRec{Event: "key_purged", KeyID: id})
		writeJSON(w, map[string]interface{}{"status": "ok"})
		return
	}
	if err := revokePublicKey(id); err != nil {
		writeJSON(w, errBody(err.Error()))
		return
	}
	n := getPub().kickMatching("key revoked", func(s *pubSession) bool { return s.KeyID == id })
	getPub().audit(auditRec{Event: "key_revoked", KeyID: id, Detail: fmt.Sprintf("%d open streams ended", n)})
	writeJSON(w, map[string]interface{}{"status": "ok", "streams_ended": n})
}

func apiPublicSessions(w http.ResponseWriter, r *http.Request) {
	lim := loadPublicSettings().Limits
	ss := getPub().listSessions()
	byCam := map[string]int{}
	byKey := map[string]int{}
	for _, s := range ss {
		byCam[s.Camera]++
		byKey[s.KeyID]++
	}
	writeJSON(w, map[string]interface{}{
		"status": "ok", "sessions": ss, "total": len(ss), "max_total": lim.MaxTotal,
		"per_camera": byCam, "per_key": byKey,
	})
}

func apiPublicKick(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n := getPub().kickMatching("disconnected by the owner", func(s *pubSession) bool { return s.ID == id })
	if n == 0 {
		writeJSON(w, errBody("no such viewer"))
		return
	}
	getPub().audit(auditRec{Event: "kicked", Detail: "session " + id})
	writeJSON(w, map[string]interface{}{"status": "ok"})
}

func apiPublicAudit(w http.ResponseWriter, r *http.Request) {
	limit := 100
	fmt.Sscanf(r.URL.Query().Get("limit"), "%d", &limit)
	if limit < 1 || limit > 1000 {
		limit = 100
	}
	recs := readPublicAudit(limit, r.URL.Query().Get("key"), r.URL.Query().Get("camera"))
	if recs == nil {
		recs = []auditRec{}
	}
	writeJSON(w, map[string]interface{}{"status": "ok", "events": recs})
}
