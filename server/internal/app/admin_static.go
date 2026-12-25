package app

import (
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"

	webfs "pushpush/web"
)

// ---- 管理端静态文件（内嵌 dist，防目录穿越与目录列表） ----

func (s *Server) handleAdminStatic(w http.ResponseWriter, r *http.Request) {
	s.adminSecurityHeaders(w, r)
	sub := webfs.DistFS()

	p := strings.TrimPrefix(r.URL.Path, "/admin")
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		p = "index.html"
	}
	// 防路径穿越：清理后拒绝包含 .. 的路径
	cleaned := path.Clean("/" + p)[1:]
	if cleaned == "" || strings.Contains(cleaned, "..") {
		cleaned = "index.html"
	}
	f, err := sub.Open(cleaned)
	if err != nil {
		if strings.HasPrefix(cleaned, "assets/") {
			writeErr(w, http.StatusNotFound, "not_found", "静态资源不存在")
			return
		}
		cleaned = "index.html"
	} else {
		fi, statErr := f.Stat()
		f.Close()
		if statErr != nil || fi.IsDir() {
			if strings.HasPrefix(cleaned, "assets/") {
				writeErr(w, http.StatusNotFound, "not_found", "not found")
				return
			}
			cleaned = "index.html"
		}
	}

	if strings.HasPrefix(cleaned, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}

	// 预压缩的 .gz 文件优先（构建时生成，运行时零压缩开销）
	if gzData, gzErr := fs.ReadFile(sub, cleaned+".gz"); gzErr == nil && acceptsGzip(r) {
		ct := contentTypeFor(cleaned)
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Vary", "Accept-Encoding")
		_, _ = w.Write(gzData)
		return
	}
	http.ServeFileFS(w, r, sub, cleaned)
}

func acceptsGzip(r *http.Request) bool {
	wildcard := false
	for _, item := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		parts := strings.Split(item, ";")
		name := strings.ToLower(strings.TrimSpace(parts[0]))
		if name != "gzip" && name != "*" {
			continue
		}
		q := 1.0
		for _, param := range parts[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				v, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64)
				if err != nil || v <= 0 {
					q = 0
				} else {
					q = v
				}
			}
		}
		if name == "gzip" {
			return q > 0
		}
		if q > 0 {
			wildcard = true
		}
	}
	return wildcard
}

func contentTypeFor(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	}
	return "application/octet-stream"
}
