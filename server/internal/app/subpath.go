package app

import (
	"context"
	"net"
	"net/http"
	"strings"

	"pushpush/internal/config"
)

// basePathMiddleware 支持子路径部署：
// - 配置了 base_path（如 /push）时，同时接受 /push/v1/... 与 /v1/...（后者便于 Nginx proxy_pass 带尾斜杠剥离前缀）；
// - 未配置 base_path 时，若来自可信代理的 X-Forwarded-Prefix 有效，也会识别为外部挂载前缀；
// - 内部路由与处理函数统一只看到以 / 开头的内部路径。
func (s *Server) basePathMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		external := s.cfg.BasePath
		if external == "" {
			external = s.trustedForwardedPrefix(r)
		}

		origPath := r.URL.Path
		p := origPath
		if external != "" && (p == external || strings.HasPrefix(p, external+"/")) {
			p = strings.TrimPrefix(p, external)
			if p == "" {
				http.Redirect(w, r, external+"/admin/", http.StatusFound)
				return
			}
		}
		// 无尾斜杠访问 /admin 时跳到 /admin/，保证相对静态资源（./assets/...）解析正确
		if p == "/admin" {
			loc := external + p + "/"
			if r.URL.RawQuery != "" {
				loc += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, loc, http.StatusFound)
			return
		}
		if p == "/" {
			http.Redirect(w, r, external+"/admin/", http.StatusFound)
			return
		}

		u2 := *r.URL
		u2.Path = p
		u2.RawPath = ""
		r2 := r.WithContext(context.WithValue(r.Context(), ctxBasePath, external))
		r2.URL = &u2
		next.ServeHTTP(w, r2)
	})
}

func (s *Server) trustedForwardedPrefix(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	if !s.cfg.IsTrustedProxy(net.ParseIP(host)) {
		return ""
	}
	raw := r.Header.Get("X-Forwarded-Prefix")
	if raw == "" || strings.Contains(raw, ",") {
		return ""
	}
	p, err := config.NormalizeBasePath(raw)
	if err != nil {
		return ""
	}
	return p
}
