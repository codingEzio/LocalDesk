// LocalDesk's managed web entry point. Build from the checkout root with
// just web-build. This process never opens the API database.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const id = "localdesk-web"

var started = time.Now()

func ms(t time.Time) float64 { return float64(time.Since(t)) / float64(time.Millisecond) }

type monitor struct {
	sync.Mutex
	samples        [512]float64
	next, total    int
	startup        float64
	data, revision string
	site           *site
}

func (m *monitor) measure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		m.Lock()
		m.total++
		m.Unlock()
		defer func() {
			m.Lock()
			m.samples[m.next%len(m.samples)] = ms(start)
			m.next++
			m.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

func (m *monitor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/health" {
		dir, err := os.Stat(m.data)
		ok := err == nil && dir.IsDir() && m.site.ready()
		if !ok {
			w.WriteHeader(503)
		}
		json.NewEncoder(w).Encode(map[string]any{"id": id, "ok": ok, "db_ok": ok, "version": "2", "revision": m.revision, "pid": os.Getpid(), "uptime_s": time.Since(started).Seconds()})
		return
	}
	m.Lock()
	total := m.total
	times := slices.Clone(m.samples[:min(m.next, len(m.samples))])
	m.Unlock()
	slices.Sort(times)
	q := func(p int) float64 {
		if len(times) == 0 {
			return 0
		}
		return times[(len(times)*p-1)/100]
	}
	var usage syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
	rss := usage.Maxrss
	if runtime.GOOS != "darwin" {
		rss *= 1024
	}
	json.NewEncoder(w).Encode(map[string]any{"startup_ms": m.startup, "rss_bytes": rss, "rss_kind": "peak", "req_total": total, "p50_ms": q(50), "p95_ms": q(95), "db_bytes": 0})
}

func event(file, evt string, elapsed float64) error {
	if info, err := os.Lstat(file); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("invalid log target")
		}
		if info.Size() >= 2<<20 {
			if err := os.Rename(file, file+".1"); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(map[string]any{"ts": time.Now().UTC().Format(time.RFC3339Nano), "id": id, "evt": evt, "lvl": "info", "err": nil, "ms": elapsed})
}

func loadSettings(config string, verify bool) (settings, string, string, error) {
	var s settings
	var revision string
	buf, err := os.ReadFile(filepath.Join(config, "config.toml"))
	if err != nil {
		return s, "", "", err
	}
	schema := false
	for _, line := range strings.Split(string(buf), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch strings.TrimSpace(k) {
		case "schema":
			if schema || strings.TrimSpace(v) != "1" {
				return s, "", "", errors.New("invalid schema")
			}
			schema = true
		case "revision":
			if err := json.Unmarshal([]byte(v), &revision); err != nil {
				return s, "", "", err
			}
		}
	}
	if !schema {
		return s, "", "", errors.New("missing schema")
	}
	if verify && revision == "" {
		revision = "abi2-fixture"
	}
	if revision == "" {
		return s, "", "", errors.New("missing revision")
	}
	files := []string{"config/settings.json"}
	if !verify {
		files = append(files, filepath.Join(config, "settings.json"))
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			return s, "", "", err
		}
		if err = json.Unmarshal(b, &s); err != nil {
			return s, "", "", err
		}
	}
	seen := map[string]bool{}
	valid := regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	for _, name := range s.LanInterfaces {
		if !valid.MatchString(name) || seen[name] || len(seen) >= 32 {
			return s, "", "", errors.New("invalid interface selection")
		}
		seen[name] = true
	}
	if verify {
		// A probe must never acquire a live capability or contact a real API.
		s.FrontendHost = "127.0.0.1"
		s.probe = true
		return s, "fixture", revision, nil
	}
	b, err := os.ReadFile(filepath.Join(config, "capability"))
	if err != nil {
		return s, "", "", err
	}
	return s, strings.TrimSpace(string(b)), revision, nil
}

func run() error {
	if os.Getenv("ZP_ID") != id || os.Getenv("ZP_HOST") == "" {
		return errors.New("invalid web unit")
	}
	for _, key := range []string{"ZP_CONFIG_DIR", "ZP_DATA_DIR", "ZP_CACHE_DIR", "ZP_LOG_DIR"} {
		if !filepath.IsAbs(os.Getenv(key)) {
			return fmt.Errorf("missing %s", key)
		}
	}
	port, err := strconv.Atoi(os.Getenv("ZP_PORT"))
	if err != nil || port < 1 || port > 65535 {
		return errors.New("invalid web port")
	}
	verify := os.Getenv("ZP_VERIFY") == "1"
	s, key, revision, err := loadSettings(os.Getenv("ZP_CONFIG_DIR"), verify)
	if err != nil {
		return err
	}
	if !verify && s.FrontendPort != port {
		return errors.New("frontend port mismatch")
	}
	if s.FrontendHost == "" {
		return errors.New("missing bind host")
	}
	s.FrontendPort = port
	site, err := openSite("frontend/dist")
	if err != nil {
		return err
	}
	defer site.root.Close()
	m := &monitor{site: site, data: os.Getenv("ZP_DATA_DIR"), revision: revision}
	handler, err := gateway(s, key, site, m, interfaces)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	server := &http.Server{Handler: m.measure(handler), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 64 << 10}
	listener, err := net.Listen("tcp", net.JoinHostPort(s.FrontendHost, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer listener.Close()
	log := filepath.Join(os.Getenv("ZP_LOG_DIR"), id+".jsonl")
	m.startup = ms(started)
	if err = event(log, "ready", m.startup); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t := time.Now()
		limit, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := server.Shutdown(limit); err != nil {
			server.Close()
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return event(log, "shutdown", ms(t))
	}
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
