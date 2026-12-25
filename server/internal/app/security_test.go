package app

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pushpush/internal/security"
)

func TestClientIPTrustAndDirectTLS(t *testing.T) {
	// 生成自签证书测试独立 SSL
	dir := t.TempDir()
	certFile, keyFile := writeSelfSignedCert(t, dir)

	cfg := &Config{Listen: "127.0.0.1:0", TLSCert: certFile, TLSKey: keyFile, DataDir: dir, TrustedProxies: []string{"127.0.0.1"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, err := NewServer(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := srv.buildHTTPServer()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { _ = srv.listenAndServe(httpSrv, ln) }()

	// 加载自签 CA 信任
	pool := x509.NewCertPool()
	pemBytes, _ := os.ReadFile(certFile)
	pool.AppendCertsFromPEM(pemBytes)
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Get("https://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatalf("直连 HTTPS 访问失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("HTTPS /healthz 状态异常: %d", resp.StatusCode)
	}
	if resp.Header.Get("Strict-Transport-Security") == "" {
		t.Fatal("HTTPS 响应应携带 HSTS 头")
	}

	// 直连 TLS 模式下，伪造的 X-Real-IP / X-Forwarded-For 必须被忽略
	req, _ := http.NewRequest("GET", "https://"+ln.Addr().String()+"/admin/api/setup/status", nil)
	req.Header.Set("X-Real-IP", "1.2.3.4")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	resp2, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()

	fakeReq := httptest.NewRequest("GET", "http://localhost/healthz", nil)
	fakeReq.RemoteAddr = "8.8.8.8:1234"
	fakeReq.Header.Set("X-Real-IP", "1.2.3.4")
	if got := security.ClientIP(fakeReq, cfg); got != "8.8.8.8" {
		t.Fatalf("直连 TLS 模式不应信任 X-Real-IP，期望 8.8.8.8 实际 %s", got)
	}

	// Nginx 模式（非 TLS）下可信代理传来的 X-Real-IP 才被信任
	cfg2 := &Config{Listen: "127.0.0.1:8080", DataDir: t.TempDir(), TrustedProxies: []string{"127.0.0.1", "::1"}}
	_ = cfg2.Validate()
	if got := security.ClientIP(fakeReq, cfg2); got != "8.8.8.8" {
		t.Fatalf("非可信代理传来的 X-Real-IP 不应被信任: %s", got)
	}
	fakeReq.RemoteAddr = "127.0.0.1:5555"
	if got := security.ClientIP(fakeReq, cfg2); got != "1.2.3.4" {
		t.Fatalf("可信 Nginx 传来的 X-Real-IP 应被信任，实际 %s", got)
	}
}

func writeSelfSignedCert(t *testing.T, dir string) (string, string) {
	t.Helper()
	priv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certFile := filepath.Join(dir, "tls-cert.crt")
	keyFile := filepath.Join(dir, "tls-secret.bin")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(priv)
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func TestSecurityHardening(t *testing.T) {
	cfg := &Config{Listen: "127.0.0.1:0", DataDir: t.TempDir(), TrustedProxies: []string{"127.0.0.1"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, err := NewServer(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(srv.buildHTTPServer().Handler)
	defer httpSrv.Close()

	// 1. 非 application/json Content-Type 的表单式 JSON 提交必须被 415 拒绝
	resp, err := http.Post(httpSrv.URL+"/admin/api/login", "text/plain", strings.NewReader(`{"username":"admin","password":"whatever12345"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain 提交 JSON 应返回 415，实际 %d", resp.StatusCode)
	}
	// application/json; charset=utf-8 参数形式应正常放行解析
	reqCT, _ := http.NewRequest("POST", httpSrv.URL+"/admin/api/login", strings.NewReader(`{"username":"admin","password":"wrongpass12345"}`))
	reqCT.Header.Set("Content-Type", "application/json; charset=utf-8")
	respCT, err := http.DefaultClient.Do(reqCT)
	if err != nil {
		t.Fatal(err)
	}
	_ = respCT.Body.Close()
	if respCT.StatusCode != http.StatusUnauthorized {
		t.Fatalf("application/json; charset=utf-8 应正常解析到鉴权阶段返回 401，实际 %d", respCT.StatusCode)
	}

	// 2. 不可信对端伪造 X-Forwarded-Proto 必须被忽略；可信代理则采信
	for _, tc := range []struct {
		remote string
		want   bool
	}{{"8.8.8.8:12345", false}, {"127.0.0.1:12345", true}} {
		fake := httptest.NewRequest("GET", "http://localhost/admin/api/session", nil)
		fake.RemoteAddr = tc.remote
		fake.Header.Set("X-Forwarded-Proto", "https")
		gotHTTPS := false
		h := srv.withBaseMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHTTPS = isHTTPSRequest(r)
		}))
		h.ServeHTTP(httptest.NewRecorder(), fake)
		if gotHTTPS != tc.want {
			t.Fatalf("RemoteAddr=%s XFP=https 期望 isHTTPS=%v，实际 %v", tc.remote, tc.want, gotHTTPS)
		}
	}

	// 3. PublicURL 主机名前缀欺骗应被拒绝
	if err := srv.updateSettings(AppSettings{PublicURL: "http://127.0.0.1.evil.com", RetentionDays: 14, RatePerSec: 5, Burst: 20, PopupPerMin: 30, PingIntervalSec: 300, SessionIdleMinutes: 30, SessionMaxHours: 12}); err == nil {
		t.Fatal("127.0.0.1.evil.com 不应被当作回环地址允许 http://")
	}

	// 4. base_path 字符白名单与连续斜杠校验
	for _, bad := range []string{"//push", "/pu sh", "/push%0a", "/push\tfoo"} {
		if _, err := normalizeBasePath(bad); err == nil {
			t.Fatalf("非法 base_path %q 应被拒绝", bad)
		}
	}
	if p, err := normalizeBasePath("/team/push-2"); err != nil || p != "/team/push-2" {
		t.Fatalf("合法多级子路径被拒绝: %q %v", p, err)
	}

	// 5. 并发使用同一个初始化码只能创建一个管理员
	code, err := srv.InitSetupCodeIfNeeded()
	if err != nil {
		t.Fatal(err)
	}
	type res struct{ status int }
	resCh := make(chan res, 6)
	for i := 0; i < 6; i++ {
		i := i
		go func() {
			body := strings.NewReader(`{"setup_code":"` + code + `","username":"admin` + itoa(int64(i+1)) + `","password":"supersecret12345"}`)
			r, err := http.Post(httpSrv.URL+"/admin/api/setup", "application/json", body)
			if err != nil {
				resCh <- res{0}
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			r.Body.Close()
			resCh <- res{r.StatusCode}
		}()
	}
	createdCount := 0
	for i := 0; i < 6; i++ {
		r := <-resCh
		if r.status == http.StatusCreated {
			createdCount++
		} else if r.status != http.StatusForbidden {
			t.Fatalf("并发初始化出现非预期状态码: %d", r.status)
		}
	}
	var adminCnt int
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM admin_users`).Scan(&adminCnt)
	if createdCount != 1 || adminCnt != 1 {
		t.Fatalf("并发初始化应只成功 1 次，实际成功 %d 次，库内管理员 %d 个", createdCount, adminCnt)
	}
}

func TestAdminOriginAndLoginCSRF(t *testing.T) {
	srv, st := newFixTestServer(t)
	ph, err := security.HashPassword("origin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO admin_users(username,password_hash,created_at) VALUES('origin-admin',?,1)`, ph); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()

	loginBody := `{"username":"origin-admin","password":"origin-password-123"}`
	doPost := func(path, body string, hdrs map[string]string, cookies []*http.Cookie) (*http.Response, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var data map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&data)
		return resp, data
	}

	// 1. 跨站登录（正确密码也不能写入会话 Cookie），且不应消耗登录失败限流次数
	crossSiteCases := []map[string]string{
		{"Origin": "https://evil.example"},
		{"Origin": "http://localhost:9999"}, // 主机名或端口不一致
		{"Origin": "null"},
		{"Sec-Fetch-Site": "cross-site"},         // 无 Origin 但 Fetch Metadata 标记跨站
		{"Referer": "https://evil.example/page"}, // 无 Origin 时回退检查 Referer
	}
	for i, hdrs := range crossSiteCases {
		resp, data := doPost("/admin/api/login", loginBody, hdrs, nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("用例 %d (%v) 期望 403，实际 %d", i, hdrs, resp.StatusCode)
		}
		errObj, _ := data["error"].(map[string]any)
		if errObj["code"] != "csrf" {
			t.Fatalf("用例 %d 错误码应为 csrf，实际 %v", i, data)
		}
		for _, c := range resp.Cookies() {
			if strings.Contains(c.Name, "push_admin") && c.Value != "" {
				t.Fatalf("跨站登录不应下发会话 Cookie: %+v", c)
			}
		}
	}

	// 2. 同源登录成功（带 Origin + Sec-Fetch-Site: same-origin）
	host := strings.TrimPrefix(ts.URL, "http://")
	resp, data := doPost("/admin/api/login", loginBody, map[string]string{
		"Origin":         "http://" + host,
		"Sec-Fetch-Site": "same-origin",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("同源登录期望 200，实际 %d (%v)", resp.StatusCode, data)
	}
	csrf, _ := data["csrf_token"].(string)
	if csrf == "" {
		t.Fatal("同源登录未返回 csrf_token")
	}
	var sessCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if strings.Contains(c.Name, "push_admin") {
			sessCookie = c
		}
	}
	if sessCookie == nil {
		t.Fatal("同源登录未下发会话 Cookie")
	}

	// 3. 已登录接口即使 CSRF Token 正确，跨站 Origin 仍拒绝；同源放行
	resp, _ = doPost("/admin/api/keys", `{"label":"evil"}`, map[string]string{
		"Origin":         "https://evil.example",
		"X-CSRF-Token":   csrf,
		"Sec-Fetch-Site": "cross-site",
	}, []*http.Cookie{sessCookie})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("已登录接口跨站 Origin 期望 403，实际 %d", resp.StatusCode)
	}
	resp, _ = doPost("/admin/api/keys", `{"label":"same-origin-ok","group_ids":[`+itoa(srvDefaultGroupID(t, srv))+`]}`, map[string]string{
		"Origin":         "http://" + host,
		"X-CSRF-Token":   csrf,
		"Sec-Fetch-Site": "same-origin",
	}, []*http.Cookie{sessCookie})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("已登录接口同源期望 201，实际 %d", resp.StatusCode)
	}

	// 4. 非浏览器客户端（不带 Origin/Referer/Sec-Fetch-Site）仍可正常调用登录接口
	resp, _ = doPost("/admin/api/login", loginBody, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("无来源头的客户端登录期望 200，实际 %d", resp.StatusCode)
	}
}
