package server

import (
	"mime"
	"net"
	"net/http"
	"strings"
)

// loopbackOnly refuses requests whose Host is not a loopback name. A page
// on an attacker's domain that rebinds DNS to 127.0.0.1 is same-origin with
// itself, so Origin checks alone can't stop it; its Host header can.
func loopbackOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden host"})
			return
		}
		next(w, r)
	}
}

// sameOriginJSON guards mutations against cross-site requests. A
// state-changing POST must not be possible from another origin
// through the user's browser. Each check stands on its own:
//   - Sec-Fetch-Site, when sent, must be same-origin or none.
//   - Origin, when sent, must equal this request's own origin: the scheme
//     it actually arrived on (the dashboard serves plain HTTP on loopback)
//     plus its Host. The Vite dev proxy forwards Host and Origin unchanged.
//   - Content-Type must be application/json, so a cross-origin request
//     can't be a CORS "simple request".
//
// Browsers always send Origin on POST; only non-browser clients (curl)
// omit both headers.
func sameOriginJSON(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != requestOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
			return
		}
		ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if ct != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
			return
		}
		next(w, r)
	}
}

// requestOrigin is scheme://Host for the connection this request came in
// on. X-Forwarded-Proto is deliberately ignored: the dashboard is not
// meant to sit behind a proxy, and a client could set it.
func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// loopbackHost reports whether a Host header names this machine's loopback.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
