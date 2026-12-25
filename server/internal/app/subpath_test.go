package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSubPathDeployment(t *testing.T) {
	for _, bad := range []string{"/../x", "/a/../b", "/admin", "/v1"} {
		c := &Config{Listen: "127.0.0.1:0", DataDir: t.TempDir(), BasePath: bad}
		if err := c.Validate(); err == nil {
			t.Fatalf("非法 base_path %q 应被拒绝", bad)
		}
	}

	cfg := &Config{Listen: "127.0.0.1:0", DataDir: t.TempDir(), BasePath: "push/", TrustedProxies: []string{"127.0.0.1", "::1"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.BasePath != "/push" {
		t.Fatalf("base_path 规范化错误: %q", cfg.BasePath)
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
	code, err := srv.InitSetupCodeIfNeeded()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.RunBackground(ctx)

	httpSrv := httptest.NewServer(srv.buildHTTPServer().Handler)
	defer httpSrv.Close()

	// 重定向检查（不自动跟随）：裸 /admin 与裸子路径
	noRedirect := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for from, wantLoc := range map[string]string{
		"/push/admin": "/push/admin/",
		"/admin":      "/push/admin/",
		"/push":       "/push/admin/",
		"/":           "/push/admin/",
	} {
		resp, err := noRedirect.Get(httpSrv.URL + from)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != wantLoc {
			t.Fatalf("GET %s 期望 302 -> %s，实际 %d Location=%s", from, wantLoc, resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	// 子路径下页面 HTML 与相对静态资源可访问（同时验证 gzip 预压缩输出）
	getHTML := func(url string) string {
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s 状态 %d", url, resp.StatusCode)
		}
		return string(b)
	}
	html := getHTML(httpSrv.URL + "/push/admin/")
	if !strings.Contains(html, `src="./assets/`) {
		t.Fatalf("index.html 未使用相对资源路径: %s", html)
	}
	assetRel := strings.Split(strings.Split(html, `src="./`)[1], `"`)[0]
	jsReq, _ := http.NewRequest("GET", httpSrv.URL+"/push/admin/"+assetRel, nil)
	jsResp, err := noRedirect.Do(jsReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = jsResp.Body.Close()
	if jsResp.StatusCode != http.StatusOK || !strings.Contains(jsResp.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("子路径静态 JS 获取失败: %d %v", jsResp.StatusCode, jsResp.Header)
	}

	// 通过子路径完成初始化、创建 Key、生成配对码（二维码中的 server 必须带子路径）
	admin := newTestClient(t, httpSrv.URL)
	admin.mustOK("POST", "/push/admin/api/setup", map[string]any{
		"setup_code": code, "username": "admin", "password": "supersecret12345",
	}, http.StatusCreated)
	admin.csrf = admin.mustOK("GET", "/push/admin/api/session", nil, http.StatusOK)["csrf_token"].(string)

	gid := defaultGroupFromList(t, admin, "/push")
	keyResp := admin.mustOK("POST", "/push/admin/api/keys", map[string]any{"label": "sub-key", "group_ids": []int64{gid}}, http.StatusCreated)
	apiKey := keyResp["token"].(string)
	pairResp := admin.mustOK("POST", "/push/admin/api/devices/pairing", map[string]any{}, http.StatusCreated)
	if pairResp["server"] != httpSrv.URL+"/push" {
		t.Fatalf("配对返回 server 未包含子路径: %v", pairResp["server"])
	}
	var qrMap map[string]string
	_ = json.Unmarshal([]byte(pairResp["qr_payload"].(string)), &qrMap)
	if qrMap["server"] != httpSrv.URL+"/push" {
		t.Fatalf("二维码 server 未包含子路径: %v", qrMap)
	}
	pairCode := pairResp["code"].(string)

	// 手机通过子路径配对
	devResp := newTestClient(t, httpSrv.URL).mustOK("POST", "/push/v1/pair", map[string]any{
		"code": pairCode, "device_name": "SubPixel",
	}, http.StatusCreated)
	devToken := devResp["device_token"].(string)

	// 子路径 WSS 实时连接
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/push/v1/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer " + devToken}})
	if err != nil {
		t.Fatalf("子路径 WSS 连接失败: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("读取子路径 hello 失败: %v", err)
	}

	// 带前缀发送 -> WSS 实时送达 -> 子路径 ACK -> 管理端统计可见
	sender := newTestClient(t, httpSrv.URL)
	// JSON 字段 idempotency_key 与请求头 Idempotency-Key 均应支持幂等去重
	jKeyBody := map[string]any{"title": "idem", "body": "first", "idempotency_key": "json-idem-1"}
	_, b1 := sender.do("POST", "/push/v1/send", jKeyBody, map[string]string{"Authorization": "Bearer " + apiKey})
	rDup, b2 := sender.do("POST", "/push/v1/send", jKeyBody, map[string]string{"Authorization": "Bearer " + apiKey})
	if rDup.StatusCode != http.StatusOK || b2["duplicate"] != true || b1["id"] != b2["id"] {
		t.Fatalf("JSON idempotency_key 未正确去重: %v vs %v", b1, b2)
	}
	if r, out := sender.do("POST", "/push/v1/send", map[string]any{"title": "sub", "body": "hello sub"}, map[string]string{"Authorization": "Bearer " + apiKey}); r.StatusCode != http.StatusAccepted {
		t.Fatalf("子路径发送失败: %d %v", r.StatusCode, out)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msgRaw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("子路径 WSS 未收到实时消息: %v", err)
	}
	var msgFrame map[string]any
	_ = json.Unmarshal(msgRaw, &msgFrame)
	seq := int64(msgFrame["seq"].(float64))

	ackClient := newTestClient(t, httpSrv.URL)
	if r, out := ackClient.do("POST", "/push/v1/ack", map[string]any{
		"items": []map[string]any{{"seq": seq, "flags": 3, "via": 1}},
	}, map[string]string{"Authorization": "Bearer " + devToken}); r.StatusCode != http.StatusOK {
		t.Fatalf("子路径 ACK 失败: %d %v", r.StatusCode, out)
	}

	detail := admin.mustOK("GET", "/push/admin/api/messages/"+itoa(seq), nil, http.StatusOK)
	d0 := detail["devices"].([]any)[0].(map[string]any)
	if int(d0["flags"].(float64))&3 != 3 {
		t.Fatalf("子路径 ACK 未生效: %v", d0)
	}

	// 模拟 Nginx proxy_pass 尾斜杠剥离前缀后转发到后端的请求（后端收到不带前缀路径）也能正常处理
	if r, _ := sender.do("POST", "/v1/send", map[string]any{"title": "stripped", "body": "via strip"}, map[string]string{"Authorization": "Bearer " + apiKey}); r.StatusCode != http.StatusAccepted {
		t.Fatalf("剥离前缀直连后端发送失败: %d", r.StatusCode)
	}
	// 未配置 base_path 时，可信代理的 X-Forwarded-Prefix 生效，不可信来源伪造则被忽略
	s2 := &Server{cfg: &Config{Listen: "127.0.0.1:0", DataDir: t.TempDir(), TrustedProxies: []string{"127.0.0.1"}}}
	_ = s2.cfg.Validate()
	for _, tc := range []struct {
		remote, xfp, want string
	}{
		{"127.0.0.1:5555", "/edge", "/edge"},
		{"8.8.8.8:5555", "/edge", ""},
		{"127.0.0.1:5555", "/../bad", ""},
	} {
		req := httptest.NewRequest("GET", "/admin/api/session", nil)
		req.RemoteAddr = tc.remote
		req.Header.Set("X-Forwarded-Prefix", tc.xfp)
		got := ""
		h := s2.basePathMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = s2.externalPrefix(r)
			w.WriteHeader(http.StatusNoContent)
		}))
		h.ServeHTTP(httptest.NewRecorder(), req)
		if got != tc.want {
			t.Fatalf("RemoteAddr=%s XFP=%s 期望前缀 %q，实际 %q", tc.remote, tc.xfp, tc.want, got)
		}
	}
}
