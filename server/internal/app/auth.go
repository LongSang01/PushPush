package app

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"pushpush/internal/security"
)

type ctxKey int

const (
	ctxAPIKey ctxKey = iota
	ctxDevice
	ctxAdmin
	ctxClientIP
	ctxSessionHash
	ctxBasePath
	ctxHTTPS
)

type AdminSession struct {
	UserID    int64
	Username  string
	CSRF      string
	CreatedAt time.Time
	LastSeen  time.Time
}

type authManager struct {
	s           *Server
	mu          sync.Mutex
	sessions    map[string]*AdminSession // sha256(token) -> session
	pairCodes   map[string]pairingEntry  // sha256(code) -> pairing
	keyBuckets  map[int64]*keyBucket
	devBuckets  map[int64]*keyBucket
	totpPending map[string]string // sessionTokenHash -> secret (设置 2FA 临时用)
}

type pairingEntry struct {
	ExpiresAt time.Time
}

type keyBucket struct {
	mu       sync.Mutex
	tokens   float64
	max      float64
	rate     float64
	lastTime time.Time
	day      string
	dayCount int
}

func newAuthManager(s *Server) *authManager {
	return &authManager{
		s:           s,
		sessions:    make(map[string]*AdminSession),
		pairCodes:   make(map[string]pairingEntry),
		keyBuckets:  make(map[int64]*keyBucket),
		devBuckets:  make(map[int64]*keyBucket),
		totpPending: make(map[string]string),
	}
}

func (a *authManager) createSession(userID int64, username string) (token string, sess *AdminSession) {
	token = security.RandomHex(32)
	now := time.Now()
	sess = &AdminSession{
		UserID: userID, Username: username,
		CSRF:      security.RandomHex(16),
		CreatedAt: now, LastSeen: now,
	}
	h := security.HashSecret(token)
	a.mu.Lock()
	if len(a.sessions) >= 32 {
		// 淘汰最老的会话
		var oldestKey string
		var oldest time.Time
		first := true
		for k, v := range a.sessions {
			if first || v.LastSeen.Before(oldest) {
				oldest = v.LastSeen
				oldestKey = k
				first = false
			}
		}
		delete(a.sessions, oldestKey)
		delete(a.totpPending, oldestKey)
	}
	a.sessions[h] = sess
	a.mu.Unlock()
	return token, sess
}

func (a *authManager) getSession(r *http.Request) (*AdminSession, string, bool) {
	c, err := r.Cookie(adminCookieName(r))
	if err != nil || c.Value == "" {
		return nil, "", false
	}
	h := security.HashSecret(c.Value)
	a.mu.Lock()
	defer a.mu.Unlock()
	sess, ok := a.sessions[h]
	if !ok {
		return nil, "", false
	}
	cfg := a.s.getSettings()
	now := time.Now()
	if now.Sub(sess.LastSeen) > time.Duration(cfg.SessionIdleMinutes)*time.Minute ||
		now.Sub(sess.CreatedAt) > time.Duration(cfg.SessionMaxHours)*time.Hour {
		delete(a.sessions, h)
		delete(a.totpPending, h)
		return nil, "", false
	}
	sess.LastSeen = now
	return sess, h, true
}

// sessionActive 检查会话是否存在且未过期，不刷新 LastSeen。
func (a *authManager) sessionActive(h string) bool {
	if h == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	sess, ok := a.sessions[h]
	if !ok {
		return false
	}
	cfg := a.s.getSettings()
	now := time.Now()
	if now.Sub(sess.LastSeen) > time.Duration(cfg.SessionIdleMinutes)*time.Minute ||
		now.Sub(sess.CreatedAt) > time.Duration(cfg.SessionMaxHours)*time.Hour {
		delete(a.sessions, h)
		delete(a.totpPending, h)
		return false
	}
	return true
}

// removeOtherSessions 删除指定用户的其它会话（连同临时 TOTP 密钥），调用方不得持有 a.mu。
func (a *authManager) removeOtherSessions(userID int64, keepHash string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for h, ss := range a.sessions {
		if ss.UserID == userID && h != keepHash {
			delete(a.sessions, h)
			delete(a.totpPending, h)
		}
	}
}

func (a *authManager) deleteSession(h string) {
	a.mu.Lock()
	delete(a.sessions, h)
	delete(a.totpPending, h)
	a.mu.Unlock()
}

func (a *authManager) clearAllSessions() {
	a.mu.Lock()
	a.sessions = make(map[string]*AdminSession)
	a.totpPending = make(map[string]string)
	a.mu.Unlock()
}

func adminCookieName(r *http.Request) string {
	if isHTTPSRequest(r) {
		return "__Host-push_admin"
	}
	return "push_admin"
}

func setAdminCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName(r),
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) computeIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		return s.cfg.IsTrustedProxy(net.ParseIP(host))
	}
	return false
}

func isHTTPSRequest(r *http.Request) bool {
	if v, ok := r.Context().Value(ctxHTTPS).(bool); ok {
		return v
	}
	return r.TLS != nil
}

func (a *authManager) newPairCode() string {
	code := security.RandomHex(12) // 24 hex 字符，一次性 5 分钟有效
	h := security.HashSecret(code)
	a.mu.Lock()
	now := time.Now()
	for k, v := range a.pairCodes {
		if now.After(v.ExpiresAt) {
			delete(a.pairCodes, k)
		}
	}
	for len(a.pairCodes) >= 10 {
		var oldestKey string
		var oldest time.Time
		first := true
		for k, v := range a.pairCodes {
			if first || v.ExpiresAt.Before(oldest) {
				oldest = v.ExpiresAt
				oldestKey = k
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(a.pairCodes, oldestKey)
	}
	a.pairCodes[h] = pairingEntry{ExpiresAt: now.Add(5 * time.Minute)}
	a.mu.Unlock()
	return code
}

func (a *authManager) consumePairCode(code string) bool {
	code = strings.TrimSpace(code)
	if code == "" {
		return false
	}
	h := security.HashSecret(code)
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.pairCodes[h]
	delete(a.pairCodes, h) // 每次尝试均消耗该配对码
	if !ok || time.Now().After(v.ExpiresAt) {
		return false
	}
	return true
}

func (a *authManager) allowKey(k *APIKeyRecord) bool {
	rate := k.RateLimit
	burst := k.Burst
	cfg := a.s.getSettings()
	if rate <= 0 {
		rate = cfg.RatePerSec
	}
	if burst <= 0 {
		burst = cfg.Burst
	}
	now := time.Now()
	day := now.Format("2006-01-02")
	a.mu.Lock()
	b, ok := a.keyBuckets[k.ID]
	if !ok {
		if len(a.keyBuckets) >= 1024 {
			a.keyBuckets = make(map[int64]*keyBucket)
		}
		b = &keyBucket{}
		a.keyBuckets[k.ID] = b
	}
	a.mu.Unlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rate != float64(rate) || b.max != float64(burst) {
		b.rate = float64(rate)
		b.max = float64(burst)
		b.tokens = float64(burst)
		b.lastTime = now
	}
	b.tokens += now.Sub(b.lastTime).Seconds() * float64(rate)
	if b.tokens > b.max {
		b.tokens = b.max
	}
	b.lastTime = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--

	if k.DailyLimit > 0 || cfg.DailyLimit > 0 {
		if b.day != day {
			b.day = day
			b.dayCount = 0
		}
		limit := k.DailyLimit
		if limit <= 0 {
			limit = cfg.DailyLimit
		}
		if limit > 0 {
			if b.dayCount >= limit {
				return false
			}
			b.dayCount++
		}
	}
	return true
}

// ---- 中间件与鉴权 ----

func (s *Server) withBaseMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hsts := s.getSettings().HSTSEnabled
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasPrefix(r.URL.Path, "/admin") {
			s.adminSecurityHeaders(w, r)
		} else {
			w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		}
		httpsFlag := s.computeIsHTTPS(r)
		if httpsFlag && hsts {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		ip := security.ClientIP(r, s.cfg)
		ctx := context.WithValue(r.Context(), ctxClientIP, ip)
		ctx = context.WithValue(ctx, ctxHTTPS, httpsFlag)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func reqIP(r *http.Request) string {
	v, _ := r.Context().Value(ctxClientIP).(string)
	if v == "" {
		return "unknown"
	}
	return v
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (s *Server) requireAPIKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := bearerToken(r)
		if tok == "" || !strings.HasPrefix(tok, "sk_live_") || len(tok) < 16 {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "缺少有效的发送 API Key")
			return
		}
		prefix := tok[:15]
		var k APIKeyRecord
		var enabled int
		err := s.st.DB.QueryRow(`SELECT id,prefix,secret_hash,label,enabled,rate_limit,burst,daily_limit,ip_allowlist FROM api_keys WHERE prefix=?`, prefix).
			Scan(&k.ID, &k.Prefix, &k.SecretHash, &k.Label, &enabled, &k.RateLimit, &k.Burst, &k.DailyLimit, &k.IPAllowlist)
		if err != nil || enabled != 1 || !security.HashEqual(security.HashSecret(tok), k.SecretHash) {
			if !s.ipAuthLimit.Allow(reqIP(r), 15, time.Minute, time.Minute) {
				writeErr(w, http.StatusTooManyRequests, "rate_limited", "认证失败次数过多，请稍后再试")
				return
			}
			s.ipAuthLimit.RecordFail(reqIP(r), 15, time.Minute, time.Minute)
			writeErr(w, http.StatusUnauthorized, "unauthorized", "无效的 API Key")
			return
		}
		if !security.IPAllowed(k.IPAllowlist, reqIP(r)) {
			writeErr(w, http.StatusForbidden, "ip_forbidden", "来源 IP 不在该 Key 的白名单内")
			return
		}
		if !s.auth.allowKey(&k) {
			w.Header().Set("Retry-After", "1")
			writeErr(w, http.StatusTooManyRequests, "rate_limited", "发送频率超出该 Key 的限额")
			return
		}
		rows, err := s.st.DB.Query(`SELECT group_id FROM api_key_groups WHERE api_key_id=? ORDER BY group_id`, k.ID)
		if err == nil {
			for rows.Next() {
				var gid int64
				if rows.Scan(&gid) == nil {
					k.GroupIDs = append(k.GroupIDs, gid)
				}
			}
			rows.Close()
		}
		if len(k.GroupIDs) == 0 {
			writeErr(w, http.StatusForbidden, "key_group_missing", "该 API Key 未绑定任何有效分组，请先在后台配置")
			return
		}
		s.touchKeyUsed(k.ID)
		ctx := context.WithValue(r.Context(), ctxAPIKey, &k)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) authenticateDeviceToken(r *http.Request) (*DeviceRecord, error) {
	tok := bearerToken(r)
	if tok == "" || !strings.HasPrefix(tok, "dt_") || len(tok) < 12 {
		return nil, errNotFound
	}
	prefix := tok[:11]
	var d DeviceRecord
	var enabled int
	err := s.st.DB.QueryRow(`SELECT id,name,group_id,token_hash,enabled,last_ack_seq FROM devices WHERE token_prefix=?`, prefix).
		Scan(&d.ID, &d.Name, &d.GroupID, &d.TokenHash, &enabled, &d.LastAckSeq)
	if err != nil || enabled != 1 || !security.HashEqual(security.HashSecret(tok), d.TokenHash) {
		return nil, errNotFound
	}
	return &d, nil
}

// allowDevice 设备级令牌桶（10 次/秒，突发 40），约束 sync/ack/WS 握手的单位时间 DB 负载。
func (a *authManager) allowDevice(deviceID int64) bool {
	const rate = 10.0
	const burst = 40.0
	now := time.Now()
	a.mu.Lock()
	b, ok := a.devBuckets[deviceID]
	if !ok {
		if len(a.devBuckets) >= 4096 {
			a.devBuckets = make(map[int64]*keyBucket)
		}
		b = &keyBucket{}
		a.devBuckets[deviceID] = b
	}
	a.mu.Unlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rate != rate || b.max != burst {
		b.rate = rate
		b.max = burst
		b.tokens = burst
		b.lastTime = now
	}
	b.tokens += now.Sub(b.lastTime).Seconds() * rate
	if b.tokens > burst {
		b.tokens = burst
	}
	b.lastTime = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (s *Server) requireDevice(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d, err := s.authenticateDeviceToken(r)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "无效或已解绑的设备凭证")
			return
		}
		if !s.auth.allowDevice(d.ID) {
			w.Header().Set("Retry-After", "1")
			writeErr(w, http.StatusTooManyRequests, "rate_limited", "设备请求过于频繁，请稍后重试")
			return
		}
		ctx := context.WithValue(r.Context(), ctxDevice, d)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// adminOriginCheck 对管理端写请求校验同源（Sec-Fetch-Site 与 Origin/Referer）。
func (s *Server) adminOriginCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.adminSecurityHeaders(w, r)
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
			writeErr(w, http.StatusForbidden, "csrf", "跨站请求被拒绝")
			return
		}
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin == "null" {
			writeErr(w, http.StatusForbidden, "csrf", "跨站请求被拒绝")
			return
		}
		source := origin
		if source == "" {
			source = strings.TrimSpace(r.Header.Get("Referer"))
		}
		if source != "" {
			u, err := url.Parse(source)
			if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
				writeErr(w, http.StatusForbidden, "csrf", "跨站请求被拒绝（Origin/Referer 与当前站点不一致）")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.adminSecurityHeaders(w, r)
		sess, sessHash, ok := s.auth.getSession(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "not_logged_in", "请先登录管理后台")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if r.Header.Get("X-CSRF-Token") == "" || r.Header.Get("X-CSRF-Token") != sess.CSRF {
				writeErr(w, http.StatusForbidden, "csrf", "CSRF 校验失败，请刷新页面后重试")
				return
			}
		}
		ctx := context.WithValue(r.Context(), ctxAdmin, sess)
		r = r.WithContext(ctx)
		ctx = context.WithValue(r.Context(), ctxSessionHash, sessHash)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) adminSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
}

// consumeTOTPStep 原子消费 TOTP 时间步，同一验证码（或更早时间步）只能成功使用一次。
func (s *Server) consumeTOTPStep(userID, step int64) bool {
	s.st.WriteMu.Lock()
	defer s.st.WriteMu.Unlock()
	res, err := s.st.DB.Exec(`UPDATE admin_users SET last_totp_step=? WHERE id=? AND last_totp_step < ?`, step, userID, step)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func (s *Server) touchKeyUsed(id int64) {
	now := time.Now().UnixMilli()
	s.keyTouchMu.Lock()
	if s.keyTouchPending == nil {
		s.keyTouchPending = make(map[int64]int64)
	}
	s.keyTouchPending[id] = now
	s.keyTouchMu.Unlock()
}
