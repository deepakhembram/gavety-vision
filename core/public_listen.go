package main

// public_listen.go - starts and stops the public API's own listeners (HTTP and HTTPS) from the saved
// settings, and makes the self-signed certificate for HTTPS.
//
// Both doors are off until the owner turns them on. They serve ONLY publicMux(), never the control API.
// Changing the settings re-applies them without restarting the core.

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
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type pubDoor struct {
	srv  *http.Server
	port int
	sig  string // what the door was started with; a change restarts it
}

type pubListeners struct {
	mu       sync.Mutex
	http     *pubDoor
	https    *pubDoor
	httpErr  string
	httpsErr string
}

var pubL = &pubListeners{}

func certFile() string { return filepath.Join(stateDir, "vision_public_cert.pem") }
func keyFile() string  { return filepath.Join(stateDir, "vision_public_key.pem") }

func localIPs() []net.IP {
	var out []net.IP
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLinkLocalUnicast() {
			out = append(out, ipn.IP)
		}
	}
	return out
}

// certNames: what the certificate must cover = localhost + this machine's addresses + the owner's extra names.
func certNames(extra []string) (dns []string, ips []net.IP) {
	dns = []string{"localhost"}
	if h, err := os.Hostname(); err == nil && h != "" {
		dns = append(dns, h)
	}
	ips = append([]net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}, localIPs()...)
	for _, n := range extra {
		if ip := net.ParseIP(n); ip != nil {
			ips = append(ips, ip)
		} else {
			dns = append(dns, n)
		}
	}
	return
}

func covers(cert *x509.Certificate, dns []string, ips []net.IP) bool {
	for _, n := range dns {
		if cert.VerifyHostname(n) != nil {
			return false
		}
	}
	for _, ip := range ips {
		if cert.VerifyHostname(ip.String()) != nil {
			return false
		}
	}
	return true
}

// ensureCert loads the saved certificate, or makes a new self-signed one when it is missing, close to
// expiry, or does not cover this machine's current addresses / the owner's extra names.
func ensureCert(extra []string) (tls.Certificate, error) {
	dns, ips := certNames(extra)
	if c, err := tls.LoadX509KeyPair(certFile(), keyFile()); err == nil {
		if leaf, err := x509.ParseCertificate(c.Certificate[0]); err == nil &&
			time.Until(leaf.NotAfter) > 30*24*time.Hour && covers(leaf, dns, ips) {
			return c, nil
		}
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 100))
	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "Gavety Vision", Organization: []string{"Gavety"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(5 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dns,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	os.MkdirAll(stateDir, 0700)
	if err := os.WriteFile(certFile(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyFile(), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		return tls.Certificate{}, err
	}
	return tls.LoadX509KeyPair(certFile(), keyFile())
}

// certLoader serves the owner's own certificate files and reloads them when they change on disk
// (Let's Encrypt renews about every 60 days), so no restart is needed.
type certLoader struct {
	certPath, keyPath string
	mu                sync.Mutex
	cert              *tls.Certificate
	certMod, keyMod   time.Time
}

func (c *certLoader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cs, err1 := os.Stat(c.certPath)
	ks, err2 := os.Stat(c.keyPath)
	if c.cert != nil && err1 == nil && err2 == nil && cs.ModTime().Equal(c.certMod) && ks.ModTime().Equal(c.keyMod) {
		return c.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(c.certPath, c.keyPath)
	if err != nil {
		if c.cert != nil {
			return c.cert, nil // a half-written renewal must not take the door down: keep serving the old one
		}
		return nil, err
	}
	c.cert = &cert
	if err1 == nil && err2 == nil {
		c.certMod, c.keyMod = cs.ModTime(), ks.ModTime()
	}
	return c.cert, nil
}

// certFingerprint is what an app can pin instead of trusting any certificate: the owner's own
// certificate if one is configured, otherwise the self-signed one.
func certFingerprint(s PublicSettings) string {
	cp, kp := certFile(), keyFile()
	if s.TLSCertFile != "" {
		cp, kp = s.TLSCertFile, s.TLSKeyFile
	}
	c, err := tls.LoadX509KeyPair(cp, kp)
	if err != nil || len(c.Certificate) == 0 {
		return ""
	}
	h := sha256.Sum256(c.Certificate[0])
	return hex.EncodeToString(h[:])
}

// publicWarnings: settings that are legal but probably not what the owner wants.
func publicWarnings(s PublicSettings) []string {
	var w []string
	if s.InternetEnabled {
		if !s.HTTPSEnabled && len(s.TrustedProxies) == 0 {
			w = append(w, "Internet access is on, but nothing can serve it: turn on the HTTPS door, or put a reverse proxy in front and list it in trusted_proxies.")
		}
		if s.HTTPSEnabled && s.TLSCertFile == "" && len(s.TrustedProxies) == 0 {
			w = append(w, "Internet callers will get a self-signed certificate. Apps must pin the fingerprint; for browsers use your own certificate (tls_cert_file) or a reverse proxy.")
		}
	}
	nets, _ := parseNets(s.TrustedProxies)
	for _, n := range nets {
		if !isLANAddr(n.IP.String()) {
			w = append(w, "trusted_proxies includes "+n.String()+", which is not a private address. Anyone in that range can forge their address; list only your own proxy.")
		}
	}
	return w
}

func newPublicServerHTTP(port int) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf("0.0.0.0:%d", port),
		Handler:           publicMux(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// no WriteTimeout: live streams run for minutes; each frame sets its own write deadline
	}
}

// apply makes the running listeners match the settings. Safe to call at any time.
func (l *pubListeners) apply(s PublicSettings) {
	s = s.withDefaults()
	l.mu.Lock()
	defer l.mu.Unlock()

	// HTTP
	if l.http != nil && (!s.HTTPEnabled || l.http.port != s.HTTPPort) {
		l.http.srv.Close()
		l.http = nil
		log.Printf("public API: HTTP door closed")
	}
	if s.HTTPEnabled && l.http == nil {
		l.httpErr = ""
		ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", s.HTTPPort))
		if err != nil {
			l.httpErr = err.Error()
			log.Printf("❌ public API HTTP port %d: %v", s.HTTPPort, err)
		} else {
			srv := newPublicServerHTTP(s.HTTPPort)
			l.http = &pubDoor{srv: srv, port: s.HTTPPort}
			go srv.Serve(ln)
			log.Printf("🌐 public API (HTTP) on :%d", s.HTTPPort)
		}
	}

	// HTTPS
	sig := fmt.Sprintf("%d|%s|%s|%v", s.HTTPSPort, s.TLSCertFile, s.TLSKeyFile, s.HTTPSNames)
	if l.https != nil && (!s.HTTPSEnabled || l.https.sig != sig) {
		l.https.srv.Close()
		l.https = nil
		log.Printf("public API: HTTPS door closed")
	}
	if s.HTTPSEnabled && l.https == nil {
		l.httpsErr = ""
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		var err error
		if s.TLSCertFile != "" {
			loader := &certLoader{certPath: s.TLSCertFile, keyPath: s.TLSKeyFile}
			if _, err = loader.get(nil); err == nil {
				tlsCfg.GetCertificate = loader.get
			}
		} else {
			var cert tls.Certificate
			if cert, err = ensureCert(s.HTTPSNames); err == nil {
				tlsCfg.Certificates = []tls.Certificate{cert}
			}
		}
		if err != nil {
			l.httpsErr = "certificate: " + err.Error()
			log.Printf("❌ public API certificate: %v", err)
		} else if ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", s.HTTPSPort)); err != nil {
			l.httpsErr = err.Error()
			log.Printf("❌ public API HTTPS port %d: %v", s.HTTPSPort, err)
		} else {
			srv := newPublicServerHTTP(s.HTTPSPort)
			srv.TLSConfig = tlsCfg
			l.https = &pubDoor{srv: srv, port: s.HTTPSPort, sig: sig}
			go srv.ServeTLS(ln, "", "")
			log.Printf("🔒 public API (HTTPS) on :%d", s.HTTPSPort)
		}
	}
	// When no door is open any more there is nothing to watch: end every live stream.
	if l.http == nil && l.https == nil {
		getPub().kickMatching("public API turned off", func(*pubSession) bool { return true })
	}
}

func (l *pubListeners) status() map[string]interface{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return map[string]interface{}{
		"http_listening": l.http != nil, "http_error": l.httpErr,
		"https_listening": l.https != nil, "https_error": l.httpsErr,
	}
}

func (l *pubListeners) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.http != nil {
		l.http.srv.Close()
		l.http = nil
	}
	if l.https != nil {
		l.https.srv.Close()
		l.https = nil
	}
}

// startPublicAPI opens whatever doors the saved settings ask for. Called once at boot.
func startPublicAPI() { pubL.apply(loadPublicSettings()) }
