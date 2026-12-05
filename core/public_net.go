package main

// public_net.go - who is REALLY calling the public API, and over what.
//
// By default the caller is whoever is on the other end of the TCP connection, and X-Forwarded-For /
// X-Forwarded-Proto are ignored (the caller controls those headers). If the owner puts a reverse proxy
// (Caddy, nginx, a cloud tunnel) in front, the proxy's own address is the TCP peer, so without more
// information every internet caller would look like "the proxy on the LAN". The owner therefore lists the
// proxy's address in trusted_proxies; ONLY for connections from those addresses do we read the headers,
// and we take the first address from the right that is not itself a trusted proxy (so a caller cannot
// forge the left-hand part of X-Forwarded-For).

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
)

type clientInfo struct {
	IP     string // the real caller
	Origin string // "lan" or "internet"
	HTTPS  bool   // the caller's own connection was encrypted (directly, or at a trusted proxy)
}

type clientCtxKey struct{}

// parseNets accepts single addresses ("192.168.1.5") and ranges ("10.0.0.0/8").
func parseNets(list []string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, fmt.Errorf("empty address in list")
		}
		if !strings.Contains(s, "/") {
			ip := net.ParseIP(s)
			if ip == nil {
				return nil, fmt.Errorf("%q is not an IP address or range", s)
			}
			if ip4 := ip.To4(); ip4 != nil {
				out = append(out, &net.IPNet{IP: ip4, Mask: net.CIDRMask(32, 32)})
			} else {
				out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)})
			}
			continue
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return nil, fmt.Errorf("%q is not an IP address or range", s)
		}
		out = append(out, n)
	}
	return out, nil
}

func inNets(ip string, nets []*net.IPNet) bool {
	a := net.ParseIP(ip)
	if a == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(a) {
			return true
		}
	}
	return false
}

func computeClient(r *http.Request, trusted []*net.IPNet) clientInfo {
	peer := peerIP(r)
	ci := clientInfo{IP: peer, HTTPS: r.TLS != nil}
	if len(trusted) > 0 && inNets(peer, trusted) {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(strings.Join(xff, ","), ",")
			for i := len(parts) - 1; i >= 0; i-- {
				c := strings.TrimSpace(parts[i])
				if net.ParseIP(c) == nil {
					break // garbage: stop and keep the proxy as the caller (never guess a LAN address)
				}
				ci.IP = c
				if !inNets(c, trusted) {
					break
				}
			}
		}
		if p := r.Header.Values("X-Forwarded-Proto"); len(p) > 0 {
			last := strings.TrimSpace(p[len(p)-1])
			ci.HTTPS = ci.HTTPS || strings.EqualFold(last, "https")
		}
	}
	if isLANAddr(ci.IP) {
		ci.Origin = "lan"
	} else {
		ci.Origin = "internet"
	}
	return ci
}

func peerIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

// withClient works out the caller once per request and keeps it in the request context.
func withClient(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nets, _ := parseNets(loadPublicSettings().TrustedProxies)
		ci := computeClient(r, nets)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientCtxKey{}, ci)))
	})
}

// ciOf returns the caller. Outside withClient (never on the public ports) it falls back to the TCP peer.
func ciOf(r *http.Request) clientInfo {
	if ci, ok := r.Context().Value(clientCtxKey{}).(clientInfo); ok {
		return ci
	}
	return computeClient(r, nil)
}
