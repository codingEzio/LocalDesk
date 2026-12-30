package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T, up http.Handler, share bool, links *[]link) http.Handler {
	t.Helper()
	server := httptest.NewServer(up)
	t.Cleanup(server.Close)
	s := settings{FrontendPort: 4100, BackendPort: server.Listener.Addr().(*net.TCPAddr).Port, ShareCatalogOnLan: share, LanInterfaces: []string{"wifi"}}
	h, err := gateway(s, "test-only", http.NotFoundHandler(), http.NotFoundHandler(), func() ([]link, error) { return *links, nil })
	must(t, err)
	return h
}

func TestPolicy(t *testing.T) {
	links := []link{{"wifi", netip.MustParsePrefix("192.0.2.1/24")}, {"wifi", netip.MustParsePrefix("fd12::1/64")}}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-For") != "" {
			t.Error("untrusted peer header")
		}
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(204)
	})
	h := fixture(t, upstream, true, &links)
	check := func(want int, peer, host, method, path, origin string) {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = net.JoinHostPort(peer, "12345")
		r.Host = host + ":4100"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		r.Header.Set("Authorization", "Bearer forged")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s %s %s: %d, want %d", peer, method, path, w.Code, want)
		}
	}
	for _, path := range []string{"/api/state", "/api/workbench"} {
		check(204, "192.0.2.4", "192.0.2.1", "GET", path, "")
		check(204, "fd12::2", "[fd12::1]", "GET", path, "")
		check(403, "192.0.3.4", "192.0.2.1", "GET", path, "")
		check(403, "192.0.2.4", "localhost", "GET", path, "")
		check(403, "192.0.2.4", "192.0.2.1", "POST", path, "http://192.0.2.1:4100")
	}
	for _, path := range []string{"/api", "/api/jobs", "/api/skills", "/api/chats", "/api/%73tate", "/health", "/metrics"} {
		check(403, "192.0.2.4", "192.0.2.1", "GET", path, "")
	}
	check(403, "127.0.0.1", "foreign.test", "GET", "/api/jobs", "")
	check(403, "127.0.0.1", "localhost", "GET", "/api/jobs", "https://localhost:4100")
	check(403, "127.0.0.1", "localhost", "POST", "/api/jobs", "")
	check(401, "::ffff:127.0.0.1", "localhost", "GET", "/api/jobs", "")
	links = append(links, link{"bridge", netip.MustParsePrefix("192.0.2.2/24")})
	check(403, "192.0.2.4", "192.0.2.1", "GET", "/api/state", "")
	links = links[:2]
	h = fixture(t, upstream, false, &links)
	check(403, "192.0.2.4", "192.0.2.1", "GET", "/api/state", "")
}

func TestStreamingAndConcurrency(t *testing.T) {
	var links []link
	done := make(chan struct{})
	h := fixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-only" {
			t.Error("local capability missing")
		}
		if r.URL.Path == "/api/events" {
			defer close(done)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: ready\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if r.URL.RawQuery != "q=a%20b" || r.Method != "POST" {
			t.Error("original request lost")
		}
		w.WriteHeader(201)
		io.Copy(w, r.Body)
	}), false, &links)
	front := httptest.NewServer(h)
	defer front.Close()
	client := front.Client()
	client.Timeout = 8 * time.Second
	call := func(method, path string) (*http.Response, error) {
		req, _ := http.NewRequest(method, front.URL+path, strings.NewReader("content"))
		req.Host = "localhost:4100"
		req.Header.Set("Origin", "http://localhost:4100")
		req.Header.Set("Authorization", "Bearer ignored")
		return client.Do(req)
	}
	stream, err := call("GET", "/api/events")
	must(t, err)
	defer stream.Body.Close()
	line, err := bufio.NewReader(stream.Body).ReadString('\n')
	must(t, err)
	if line != "data: ready\n" {
		t.Fatal("unflushed event")
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			res, err := call("POST", "/api/echo?q=a%20b")
			if err != nil {
				t.Error(err)
				return
			}
			defer res.Body.Close()
			b, err := io.ReadAll(res.Body)
			if err != nil || string(b) != "content" || res.StatusCode != 201 || res.Header.Get("Cache-Control") != "no-store" {
				t.Error("unexpected proxy response")
			}
		})
	}
	wg.Wait()
	stream.Body.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("backend stream survived cancellation")
	}
}

func TestStaticFiles(t *testing.T) {
	root := t.TempDir()
	must(t, os.Mkdir(filepath.Join(root, "assets"), 0700))
	data := strings.Repeat("page ", 500)
	for _, name := range []string{"index.html", "assets/test-abcdefgh.js", ".secret"} {
		must(t, os.WriteFile(filepath.Join(root, name), []byte(data), 0600))
	}
	must(t, os.Symlink("../outside", filepath.Join(root, "escape")))
	s, err := openSite(root)
	must(t, err)
	defer s.root.Close()
	get := func(method, path, encoding, tag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Accept", "text/html")
		r.Header.Set("Accept-Encoding", encoding)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d want %d", path, w.Code, want)
		}
		return w
	}
	w := get("GET", "/", "gzip", "", 200)
	z, err := gzip.NewReader(w.Body)
	must(t, err)
	defer z.Close()
	b, err := io.ReadAll(z)
	must(t, err)
	if string(b) != data {
		t.Fatal("gzip")
	}
	get("GET", "/", "gzip", w.Header().Get("ETag"), 304)
	if get("GET", "/view", "gzip;q=0, *;q=1", "", 200).Body.String() != data {
		t.Fatal("fallback")
	}
	head := get("HEAD", "/assets/test-abcdefgh.js", "", "", 200)
	if head.Body.Len() != 0 || !strings.Contains(head.Header().Get("Cache-Control"), "immutable") {
		t.Fatal("HEAD")
	}
	get("POST", "/", "", "", 405)
	for _, path := range []string{"/assets/missing", "/fonts/missing", "/ocr/missing", "/escape", "/.secret", "/%2e%2e/other", "/bad%5cname"} {
		get("GET", path, "", "", 404)
	}
}
