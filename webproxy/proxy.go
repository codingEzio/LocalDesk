package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type settings struct {
	probe                     bool
	FrontendHost              string
	FrontendPort, BackendPort int
	ShareCatalogOnLan         bool
	LanInterfaces             []string
}

type link struct {
	name   string
	prefix netip.Prefix
}

func interfaces() ([]link, error) {
	devices, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var list []link
	for _, device := range devices {
		if device.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := device.Addrs()
		if err != nil {
			return nil, err
		}
		for _, addr := range addrs {
			p, err := netip.ParsePrefix(addr.String())
			if err != nil {
				return nil, err
			}
			list = append(list, link{device.Name, p})
		}
	}
	return list, nil
}

func lanAddress(a netip.Addr) bool {
	return a.IsGlobalUnicast() && a.Zone() == "" && (!a.Is4() || a.As4()[0] != 0)
}

// The socket does not tell us which interface received a packet. Fail closed
// when an unselected network could also account for the peer.
func shared(peer, target netip.Addr, links []link, selected map[string]bool) bool {
	if !lanAddress(peer) || !lanAddress(target) || peer.BitLen() != target.BitLen() {
		return false
	}
	match := false
	for _, l := range links {
		ip := l.prefix.Addr()
		if !l.prefix.IsValid() {
			return false
		}
		if ip.BitLen() != peer.BitLen() || !lanAddress(ip) {
			continue
		}
		if l.prefix.Bits() == 0 {
			return false
		}
		if !l.prefix.Contains(peer) {
			continue
		}
		if !selected[l.name] {
			return false
		}
		if ip == target {
			match = true
		}
	}
	return match
}

func trusted(host, port string, links []link) (netip.Addr, bool) {
	name, p, err := net.SplitHostPort(host)
	if err != nil || p != port {
		return netip.Addr{}, false
	}
	if strings.EqualFold(name, "localhost") {
		return netip.Addr{}, true
	}
	addr, err := netip.ParseAddr(name)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	if addr.Unmap() == netip.MustParseAddr("127.0.0.1") || addr == netip.IPv6Loopback() {
		return addr, true
	}
	for _, l := range links {
		if addr == l.prefix.Addr() {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

func validOrigin(value, port string, links []link) bool {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return false
	}
	_, ok := trusted(u.Host, port, links)
	return ok
}

func reject(w http.ResponseWriter, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func peerIP(r *http.Request) netip.Addr {
	a, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || a.Addr().Zone() != "" {
		return netip.Addr{}
	}
	return a.Addr().Unmap()
}

func gateway(s settings, token string, assets http.Handler, control http.Handler, networks func() ([]link, error)) (http.Handler, error) {
	if token == "" || strings.ContainsAny(token, "\r\n") || s.BackendPort < 1 || s.BackendPort > 65535 || s.BackendPort == s.FrontendPort {
		return nil, errors.New("invalid API configuration")
	}
	port := strconv.Itoa(s.FrontendPort)
	selected := map[string]bool{}
	for _, name := range s.LanInterfaces {
		selected[name] = true
	}
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(s.BackendPort))}
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext, MaxIdleConnsPerHost: 16, IdleConnTimeout: 60 * time.Second, DisableCompression: true}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(target)
			p.Out.Header.Del("Authorization")
			p.Out.Header.Del("X-Real-IP")
			if peerIP(p.In).IsLoopback() {
				p.Out.Header.Set("Authorization", "Bearer "+token)
			}
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Set("Cache-Control", "no-store")
			r.Header.Del("X-Frame-Options")
			r.Header.Del("Referrer-Policy")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Backend unavailable", http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		peer := peerIP(r)
		local := peer.IsLoopback()
		origins := r.Header.Values("Origin")
		// Loopback requests naming localhost do not need an interface enumeration.
		var links []link
		host, ok := trusted(r.Host, port, nil)
		if !local || !ok || (len(origins) == 1 && !validOrigin(origins[0], port, nil)) {
			if current, err := networks(); err == nil {
				links = current
			}
			host, ok = trusted(r.Host, port, links)
		}
		if !ok || r.URL.IsAbs() || r.Method == "CONNECT" {
			reject(w, "Unknown host")
			return
		}
		if len(origins) > 1 || len(origins) == 1 && !validOrigin(origins[0], port, links) {
			reject(w, "Local origin required")
			return
		}
		path := r.URL.Path
		if path == "/health" || path == "/metrics" {
			if !local || r.Method != "GET" {
				reject(w, "Local access required")
				return
			}
			control.ServeHTTP(w, r)
			return
		}
		if path == "/api" || strings.HasPrefix(path, "/api/") {
			read := r.Method == "GET" && (path == "/api/state" || path == "/api/workbench") && r.URL.EscapedPath() == path
			if !local && !(s.ShareCatalogOnLan && read && shared(peer, host, links, selected)) {
				reject(w, "Open localhost on the LocalDesk host to access local data")
				return
			}
			if r.Method != "GET" && r.Method != "HEAD" && len(origins) == 0 {
				reject(w, "Local origin required")
				return
			}
			if s.probe {
				http.Error(w, "Backend unavailable", 502)
				return
			}
			proxy.ServeHTTP(w, r)
			return
		}
		assets.ServeHTTP(w, r)
	}), nil
}
