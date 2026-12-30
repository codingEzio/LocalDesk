package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var types = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8", ".json": "application/json; charset=utf-8",
	".txt": "text/plain; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png",
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".ico": "image/x-icon",
	".woff": "font/woff", ".woff2": "font/woff2", ".wasm": "application/wasm", ".gz": "application/gzip",
}
var hashed = regexp.MustCompile(`^assets/.*-[A-Za-z0-9_-]{8,}\.[^./]+$`)

type asset struct {
	raw, compressed []byte
	tag             string
}
type site struct {
	root *os.Root
	warm map[string]asset
}

func openSite(dir string) (*site, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	s := &site{root: root, warm: map[string]asset{}}
	if !s.ready() {
		root.Close()
		return nil, errors.New("missing web index")
	}
	// Pin small build assets across rebuilds. Stream fonts and large files
	// through the same rooted directory without allocating their full size.
	budget := 4 << 20
	visited := 0
	var buf bytes.Buffer
	z, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		visited++
		if visited > 4096 || budget <= 0 {
			return fs.SkipAll
		}
		if d.IsDir() {
			if name != "." && (strings.HasPrefix(d.Name(), ".") || strings.Count(name, "/") > 16) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		switch path.Ext(name) {
		case ".html", ".css", ".js", ".svg", ".json":
		default:
			return nil
		}
		stat, err := d.Info()
		if err != nil {
			return err
		}
		if stat.Size() > 1<<20 || stat.Size()*2 > int64(budget) {
			return nil
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, stat.Size()+1))
		if err != nil {
			return err
		}
		if int64(len(data)) != stat.Size() {
			return errors.New("build changed during start")
		}
		item := asset{raw: data, tag: fmt.Sprintf("%x", sha256.Sum256(data))}
		buf.Reset()
		z.Reset(&buf)
		if _, err = z.Write(data); err != nil {
			return err
		}
		if err = z.Close(); err != nil {
			return err
		}
		if buf.Len() < len(data) {
			item.compressed = bytes.Clone(buf.Bytes())
		}
		budget -= len(data) + len(item.compressed)
		s.warm[name] = item
		return nil
	})
	if err != nil {
		root.Close()
		return nil, err
	}
	return s, nil
}

func (s *site) ready() bool {
	f, err := s.root.Stat("index.html")
	return err == nil && f.Mode().IsRegular()
}

func acceptsGzip(header string) bool {
	wildcard := false
	for _, part := range strings.Split(strings.ToLower(header), ",") {
		fields := strings.Split(part, ";")
		enabled := true
		for _, f := range fields[1:] {
			if q, ok := strings.CutPrefix(strings.TrimSpace(f), "q="); ok {
				value, err := strconv.ParseFloat(q, 64)
				enabled = err == nil && value > 0 && value <= 1
			}
		}
		switch strings.TrimSpace(fields[0]) {
		case "gzip":
			return enabled
		case "*":
			wildcard = enabled
		}
	}
	return wildcard
}

func (s *site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	if r.Method != "GET" && r.Method != "HEAD" {
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", 405)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") {
		http.NotFound(w, r)
		return
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			http.NotFound(w, r)
			return
		}
	}
	var body io.Reader
	var size int64
	var etag string
	for {
		if item, ok := s.warm[name]; ok {
			data, tag := item.raw, item.tag
			if item.compressed != nil {
				h.Set("Vary", "Accept-Encoding")
				if acceptsGzip(r.Header.Get("Accept-Encoding")) {
					h.Set("Content-Encoding", "gzip")
					data = item.compressed
					tag += "-gzip"
				}
			}
			size = int64(len(data))
			body = bytes.NewReader(data)
			etag = strconv.Quote(tag)
			break
		}
		file, err := s.root.Open(name)
		if err != nil {
			first, _, _ := strings.Cut(name, "/")
			if errors.Is(err, fs.ErrNotExist) && name != "index.html" && first != "assets" && first != "fonts" && first != "ocr" && strings.Contains(r.Header.Get("Accept"), "text/html") {
				name = "index.html"
				continue
			}
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		fi, err := file.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		body = file
		size = fi.Size()
		etag = fmt.Sprintf(`W/"%d-%d"`, fi.ModTime().UnixMilli(), size)
		break
	}
	mime := types[path.Ext(name)]
	if mime == "" {
		mime = "application/octet-stream"
	}
	h.Set("Content-Type", mime)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("ETag", etag)
	h.Set("Cache-Control", "no-cache")
	if hashed.MatchString(name) {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	for _, v := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		v = strings.TrimSpace(v)
		if v == "*" || v == etag {
			w.WriteHeader(304)
			return
		}
	}
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method == "GET" {
		io.Copy(w, body)
	}
}
