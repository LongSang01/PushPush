package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type testClient struct {
	t       *testing.T
	baseURL string
	http    *http.Client
	cookies map[string]string
	csrf    string
}

func newTestClient(t *testing.T, baseURL string) *testClient {
	return &testClient{
		t: t, baseURL: baseURL,
		http:    &http.Client{Timeout: 5 * time.Second},
		cookies: map[string]string{},
	}
}

func (c *testClient) do(method, path string, body any, extraHdr map[string]string) (*http.Response, map[string]any) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.baseURL+path, rdr)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range c.cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	for k, v := range extraHdr {
		req.Header.Set(k, v)
	}
	if method != http.MethodGet && c.csrf != "" && strings.Contains(path, "/admin/api/") {
		if _, ok := extraHdr["X-CSRF-Token"]; !ok {
			req.Header.Set("X-CSRF-Token", c.csrf)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("请求 %s %s 失败: %v", method, path, err)
	}
	defer resp.Body.Close()
	for _, ck := range resp.Cookies() {
		if ck.MaxAge < 0 {
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck.Value
		}
	}
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp, out
}

func (c *testClient) mustOK(method, path string, body any, wantStatus int) map[string]any {
	resp, out := c.do(method, path, body, nil)
	if resp.StatusCode != wantStatus {
		c.t.Fatalf("%s %s 期望状态 %d，实际 %d，响应: %v", method, path, wantStatus, resp.StatusCode, out)
	}
	return out
}

func TestEndToEndPushAndStats(t *testing.T) {
	cfg := &Config{Listen: "127.0.0.1:0", DataDir: t.TempDir(), TrustedProxies: []string{"127.0.0.1", "::1"}}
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
	code, err := srv.InitSetupCodeIfNeeded()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.RunBackground(ctx)

	httpSrv := httptest.NewServer(srv.withBaseMiddleware(srv.routes()))
	defer httpSrv.Close()

	admin := newTestClient(t, httpSrv.URL)

	// 1. 初始化向导：错误初始化码被拒绝，正确初始化码成功
	admin.mustOK("POST", "/admin/api/setup", map[string]any{
		"setup_code": "wrong", "username": "admin", "password": "supersecret12345",
	}, http.StatusForbidden)
	admin.mustOK("POST", "/admin/api/setup", map[string]any{
		"setup_code": code, "username": "admin", "password": "supersecret12345",
	}, http.StatusCreated)
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "initial_setup_code")); !os.IsNotExist(err) {
		t.Fatal("初始化完成后 initial_setup_code 文件应被删除")
	}

	// 2. 未带 CSRF 的管理写操作必须被拦截
	admin.csrf = ""
	resp, _ := admin.do("POST", "/admin/api/keys", map[string]any{"label": "test"}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("缺少 CSRF 头应返回 403，实际 %d", resp.StatusCode)
	}
	admin.csrf = admin.mustOK("GET", "/admin/api/session", nil, http.StatusOK)["csrf_token"].(string)

	// 3. 创建发送 API Key 与配对码
	gid := defaultGroupFromList(t, admin, "")
	keyResp := admin.mustOK("POST", "/admin/api/keys", map[string]any{"label": "ci-key", "group_ids": []int64{gid}}, http.StatusCreated)
	apiKey := keyResp["token"].(string)
	pairResp := admin.mustOK("POST", "/admin/api/devices/pairing", nil, http.StatusCreated)
	pairCode := pairResp["code"].(string)

	// 4. 手机配对换取设备 Token（配对码只能用一次）
	pairCaller := newTestClient(t, httpSrv.URL)
	devResp := pairCaller.mustOK("POST", "/v1/pair", map[string]any{"code": pairCode, "device_name": "Pixel"}, http.StatusCreated)
	devToken := devResp["device_token"].(string)
	pairCaller.mustOK("POST", "/v1/pair", map[string]any{"code": pairCode, "device_name": "Pixel2"}, http.StatusUnauthorized)

	// 权限隔离：设备 Token 不能发消息，API Key 不能拉取消息
	devCaller := newTestClient(t, httpSrv.URL)
	r, _ := devCaller.do("POST", "/v1/send", map[string]any{"body": "x"}, map[string]string{"Authorization": "Bearer " + devToken})
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("设备 Token 发送消息应被拒绝(401)，实际 %d", r.StatusCode)
	}
	r, _ = devCaller.do("GET", "/v1/sync", nil, map[string]string{"Authorization": "Bearer " + apiKey})
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("API Key 拉取消息应被拒绝(401)，实际 %d", r.StatusCode)
	}

	// 5. 建立 WSS 连接，收到 hello 帧
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/v1/ws"
	wsHdr := http.Header{"Authorization": []string{"Bearer " + devToken}}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
	if err != nil {
		t.Fatalf("WSS 连接失败: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("读取 hello 失败: %v", err)
	}
	var hello map[string]any
	_ = json.Unmarshal(raw, &hello)
	if hello["type"] != "hello" || hello["ping_interval_sec"].(float64) != 300 {
		t.Fatalf("hello 帧内容不符合预期: %v", hello)
	}

	// 6. 发送消息（测试幂等键），验证只入库一次且 WSS 秒级到达
	sendHdr := map[string]string{"Authorization": "Bearer " + apiKey, "Idempotency-Key": "build-001"}
	sender := newTestClient(t, httpSrv.URL)
	r1, body1 := sender.do("POST", "/v1/send", map[string]any{
		"title": "部署完成", "body": "v1.0 上线", "priority": 4, "tag": "deploy", "click_url": "https://example.com/1",
	}, sendHdr)
	if r1.StatusCode != http.StatusAccepted {
		t.Fatalf("发送失败: %d %v", r1.StatusCode, body1)
	}
	r2, body2 := sender.do("POST", "/v1/send", map[string]any{
		"title": "部署完成", "body": "v1.0 上线",
	}, sendHdr)
	if r2.StatusCode != http.StatusOK || body2["duplicate"] != true || body2["seq"] != body1["seq"] {
		t.Fatalf("幂等重发应返回 duplicate=true 且 seq 相同: %d %v vs %v", r2.StatusCode, body2, body1)
	}
	// javascript: 链接必须被拒绝
	rBad, _ := sender.do("POST", "/v1/send", map[string]any{"body": "hi", "click_url": "javascript:alert(1)"}, sendHdr)
	if rBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("非 https 链接应返回 400，实际 %d", rBad.StatusCode)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, rawMsg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("未在 2 秒内收到 WSS 实时消息: %v", err)
	}
	var pushMsg map[string]any
	_ = json.Unmarshal(rawMsg, &pushMsg)
	if pushMsg["type"] != "msg" || pushMsg["body"] != "v1.0 上线" {
		t.Fatalf("收到消息内容不符: %v", pushMsg)
	}
	seq := int64(pushMsg["seq"].(float64))

	// 7. 通过 WSS 回 ACK（到达+展示 flags=3），立即查询统计（不等 2 秒落盘）应已可见
	ackFrame, _ := json.Marshal(map[string]any{"type": "ack", "seq": seq, "flags": 3, "via": 1})
	if err := conn.WriteMessage(websocket.TextMessage, ackFrame); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	found := false
	for time.Now().Before(deadline) {
		detail := admin.mustOK("GET", "/admin/api/messages/"+itoa(seq), nil, http.StatusOK)
		devices := detail["devices"].([]any)
		if len(devices) == 1 {
			d0 := devices[0].(map[string]any)
			if int(d0["flags"].(float64))&3 == 3 && d0["arrived_at"].(float64) > 0 {
				found = true
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !found {
		t.Fatal("ACK 后统计未实时可见（内存增量合并失效）")
	}

	// 验证落盘后数据仍正确（flags 位合并与幂等）
	srv.stats.FlushNow()
	detail := admin.mustOK("GET", "/admin/api/messages/"+itoa(seq), nil, http.StatusOK)
	d0 := detail["devices"].([]any)[0].(map[string]any)
	if int(d0["flags"].(float64)) != 3 {
		t.Fatalf("落盘后 flags 应为 3，实际 %v", d0["flags"])
	}

	// 点击与滑掉走 HTTP 补 ACK（via=2），再验证点击统计更新且不覆盖首次时间
	_, _ = devCaller.do("POST", "/v1/ack", map[string]any{
		"items": []map[string]any{{"seq": seq, "flags": 4, "via": 1}},
	}, map[string]string{"Authorization": "Bearer " + devToken})
	detail = admin.mustOK("GET", "/admin/api/messages/"+itoa(seq), nil, http.StatusOK)
	d0 = detail["devices"].([]any)[0].(map[string]any)
	if int(d0["flags"].(float64)) != 7 || d0["clicked_at"].(float64) == 0 {
		t.Fatalf("点击统计未正确合并: %v", d0)
	}

	// 管理设置修改心跳后热生效
	settingsBody := admin.mustOK("GET", "/admin/api/settings", nil, http.StatusOK)["settings"].(map[string]any)
	settingsBody["ping_interval_sec"] = float64(240)
	settingsBody["popup_per_min"] = float64(25)
	admin.mustOK("POST", "/admin/api/settings/save", settingsBody, http.StatusOK)
	cfgFrame, _ := json.Marshal(map[string]any{"ping_interval_sec": 240})
	_ = cfgFrame
	// 应收到 config 广播
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, cfgRaw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("未收到 config 热更新帧: %v", err)
	}
	var cfgMsg map[string]any
	_ = json.Unmarshal(cfgRaw, &cfgMsg)
	if cfgMsg["type"] != "config" || cfgMsg["ping_interval_sec"].(float64) != 240 {
		t.Fatalf("config 帧内容不符: %v", cfgMsg)
	}

	// 吊销 Key 后立即不能发送
	keys := admin.mustOK("GET", "/admin/api/keys", nil, http.StatusOK)["items"].([]any)
	keyID := keys[0].(map[string]any)["id"].(float64)
	admin.mustOK("POST", "/admin/api/keys/"+itoa(int64(keyID))+"/delete", nil, http.StatusOK)
	rRevoke, _ := sender.do("POST", "/v1/send", map[string]any{"body": "x"}, map[string]string{"Authorization": "Bearer " + apiKey})
	if rRevoke.StatusCode != http.StatusUnauthorized {
		t.Fatalf("吊销 Key 后应返回 401，实际 %d", rRevoke.StatusCode)
	}
}

func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}

func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "pushpush-test-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("TMPDIR", tmpDir)
	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}
