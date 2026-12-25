package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"pushpush/internal/security"
)

func newGroupAdminClient(t *testing.T, srv *Server, ts *httptest.Server) (*testClient, int64) {
	t.Helper()
	ph, err := security.HashPassword("group-admin-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	res, err := srv.st.DB.Exec(`INSERT INTO admin_users(username,password_hash,created_at) VALUES('grpadmin',?,1)`, ph)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := res.LastInsertId()
	c := newTestClient(t, ts.URL)
	c.mustOK("POST", "/admin/api/login", map[string]any{
		"username": "grpadmin", "password": "group-admin-pass-123",
	}, http.StatusOK)
	c.csrf = c.mustOK("GET", "/admin/api/session", nil, http.StatusOK)["csrf_token"].(string)
	return c, uid
}

func pairDeviceTo(t *testing.T, ts *httptest.Server, admin *testClient, name string) (int64, string) {
	t.Helper()
	pair := admin.mustOK("POST", "/admin/api/devices/pairing", map[string]any{}, http.StatusCreated)
	caller := newTestClient(t, ts.URL)
	res := caller.mustOK("POST", "/v1/pair", map[string]any{"code": pair["code"], "device_name": name}, http.StatusCreated)
	token := res["device_token"].(string)
	var id int64
	// 通过管理端列表按名称找到设备 ID
	list := admin.mustOK("GET", "/admin/api/devices", nil, http.StatusOK)
	for _, it := range list["items"].([]any) {
		m := it.(map[string]any)
		if m["name"] == name {
			id = int64(m["id"].(float64))
		}
	}
	if id == 0 {
		t.Fatalf("未找到设备 %s", name)
	}
	return id, token
}

func TestDeviceGroupEndToEndIsolation(t *testing.T) {
	srv, st := newFixTestServer(t)
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()
	admin, _ := newGroupAdminClient(t, srv, ts)

	defGID := defaultGroupFromList(t, admin, "")
	gA := admin.mustOK("POST", "/admin/api/groups", map[string]any{"name": "研发一组"}, http.StatusCreated)
	gB := admin.mustOK("POST", "/admin/api/groups", map[string]any{"name": "测试组"}, http.StatusCreated)
	gidA := int64(gA["id"].(float64))
	gidB := int64(gB["id"].(float64))

	// 重名与非法名称
	admin.mustOK("POST", "/admin/api/groups", map[string]any{"name": "研发一组"}, http.StatusConflict)
	admin.mustOK("POST", "/admin/api/groups", map[string]any{"name": "  "}, http.StatusBadRequest)
	// 默认分组不可删除
	admin.mustOK("POST", fmt.Sprintf("/admin/api/groups/%d/delete", defGID), map[string]any{}, http.StatusBadRequest)

	// 新配对设备进入默认分组
	d1, tok1 := pairDeviceTo(t, ts, admin, "dev-default")
	d2, tok2 := pairDeviceTo(t, ts, admin, "dev-A")
	d3, _ := pairDeviceTo(t, ts, admin, "dev-B")
	devs := admin.mustOK("GET", "/admin/api/devices", nil, http.StatusOK)["items"].([]any)
	for _, it := range devs {
		m := it.(map[string]any)
		if int64(m["id"].(float64)) == d1 && int64(m["group_id"].(float64)) != defGID {
			t.Fatalf("新设备未进入默认分组: %v", m)
		}
	}
	// 移动 d2 到 A 组、d3 到 B 组
	admin.mustOK("POST", fmt.Sprintf("/admin/api/devices/%d/update", d2), map[string]any{"name": "dev-A", "enabled": true, "group_id": gidA}, http.StatusOK)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/devices/%d/update", d3), map[string]any{"name": "dev-B", "enabled": true, "group_id": gidB}, http.StatusOK)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/devices/%d/update", d2), map[string]any{"name": "dev-A", "enabled": true, "group_id": 999999}, http.StatusBadRequest)
	inA := admin.mustOK("GET", fmt.Sprintf("/admin/api/devices?group_id=%d", gidA), nil, http.StatusOK)["items"].([]any)
	if len(inA) != 1 || int64(inA[0].(map[string]any)["id"].(float64)) != d2 {
		t.Fatalf("group_id 筛选异常: %v", inA)
	}

	// Key 必须绑定有效非空分组
	admin.mustOK("POST", "/admin/api/keys", map[string]any{"label": "no-grp"}, http.StatusBadRequest)
	admin.mustOK("POST", "/admin/api/keys", map[string]any{"label": "empty-grp", "group_ids": []int64{}}, http.StatusBadRequest)
	admin.mustOK("POST", "/admin/api/keys", map[string]any{"label": "bad-grp", "group_ids": []int64{88888}}, http.StatusBadRequest)
	kResp := admin.mustOK("POST", "/admin/api/keys", map[string]any{"label": "grp-key", "group_ids": []int64{gidA, gidA, gidB}}, http.StatusCreated)
	keyToken := kResp["token"].(string)
	keyID := int64(kResp["key"].(map[string]any)["id"].(float64))
	keyGroups := kResp["key"].(map[string]any)["group_ids"].([]any)
	if len(keyGroups) != 2 {
		t.Fatalf("创建 Key 分组去重失败: %v", keyGroups)
	}

	// 建立 d1(默认组) 与 d2(A组) 的 WS 连接
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/ws"
	dialWS := func(tok string) *websocket.Conn {
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer " + tok}})
		if err != nil {
			t.Fatalf("WS 连接失败: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, _, err := conn.ReadMessage(); err != nil { // hello
			t.Fatalf("读取 hello 失败: %v", err)
		}
		return conn
	}
	c1 := dialWS(tok1)
	c2 := dialWS(tok2)

	// 使用 Key 发送，尝试在 JSON 中伪造 group_ids 指向默认分组
	sender := newTestClient(t, ts.URL)
	sendRes, _ := sender.do("POST", "/v1/send", map[string]any{
		"title": "A/B 消息", "body": "hello AB", "group_ids": []int64{defGID},
	}, map[string]string{"Authorization": "Bearer " + keyToken})
	if sendRes.StatusCode != http.StatusAccepted {
		t.Fatalf("Key 发送失败: %d %v", sendRes.StatusCode, sendRes)
	}
	seq1 := int64(0)
	// 从消息列表拿到 seq
	var gotSeq int64
	_ = st.DB.QueryRow(`SELECT seq FROM messages WHERE title='A/B 消息'`).Scan(&gotSeq)
	seq1 = gotSeq
	var cntDef int
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM message_groups WHERE message_seq=? AND group_id=?`, seq1, defGID).Scan(&cntDef)
	if cntDef != 0 {
		t.Fatal("/v1/send 不应接受调用方传入的 group_ids，目标分组只能来自 Key")
	}

	// d2 实时收到 WS 推送；d1 收不到
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := c2.ReadMessage(); err != nil {
		t.Fatalf("A 组设备应实时收到推送: %v", err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	if _, _, err := c1.ReadMessage(); err == nil {
		t.Fatal("默认分组设备不应收到仅发给 A/B 组的 WS 推送")
	}

	// /v1/sync 隔离
	getSync := func(tok string) map[string]any {
		r := newTestClient(t, ts.URL)
		resp, out := r.do("GET", "/v1/sync?since=0", nil, map[string]string{"Authorization": "Bearer " + tok})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("sync 失败 %d %v", resp.StatusCode, out)
		}
		return out
	}
	if len(getSync(tok1)["messages"].([]any)) != 0 {
		t.Fatal("默认分组 sync 不应拉到 A/B 组消息")
	}
	if len(getSync(tok2)["messages"].([]any)) != 1 {
		t.Fatal("A 组 sync 应拉到 1 条本组消息")
	}
	// 跨组伪造 ACK 不计入投递统计
	ackCaller := newTestClient(t, ts.URL)
	resp, ackOut := ackCaller.do("POST", "/v1/ack", map[string]any{"items": []map[string]any{{"seq": seq1, "flags": 1}}}, map[string]string{"Authorization": "Bearer " + tok1})
	if resp.StatusCode != http.StatusOK || ackOut["accepted"] != float64(0) {
		t.Fatalf("跨组 ACK 应被拒绝计数: %d %v", resp.StatusCode, ackOut)
	}
	srv.stats.FlushNow()
	var ackRows int
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM message_delivery WHERE message_seq=? AND device_id=?`, seq1, d1).Scan(&ackRows)
	if ackRows != 0 {
		t.Fatal("跨组 ACK 不应写入 message_delivery")
	}

	// Key 改组只影响未来消息，不影响已发消息的目标快照
	admin.mustOK("POST", fmt.Sprintf("/admin/api/keys/%d/update", keyID), map[string]any{
		"label": "grp-key", "enabled": true, "group_ids": []int64{defGID},
	}, http.StatusOK)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/keys/%d/update", keyID), map[string]any{
		"label": "grp-key", "enabled": true, "group_ids": []int64{},
	}, http.StatusBadRequest)
	// 不传 group_ids 时保留原有分组
	admin.mustOK("POST", fmt.Sprintf("/admin/api/keys/%d/update", keyID), map[string]any{
		"label": "grp-key-renamed", "enabled": true,
	}, http.StatusOK)
	keysList := admin.mustOK("GET", "/admin/api/keys", nil, http.StatusOK)["items"].([]any)
	for _, it := range keysList {
		m := it.(map[string]any)
		if int64(m["id"].(float64)) == keyID {
			gids := m["group_ids"].([]any)
			if len(gids) != 1 || int64(gids[0].(float64)) != defGID {
				t.Fatalf("更新 Key 分组结果不符合预期: %v", gids)
			}
		}
	}
	// 快照验证：gidA 过滤仍能找到 seq1
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM message_groups WHERE message_seq=? AND group_id=?`, seq1, gidA).Scan(&cntDef)
	if cntDef != 1 {
		t.Fatal("Key 改组后历史消息目标分组快照被改变")
	}

	// 仅绑定某组的 Key 阻止删除该分组
	kOnly := admin.mustOK("POST", "/admin/api/keys", map[string]any{"label": "only-B", "group_ids": []int64{gidB}}, http.StatusCreated)
	kOnlyID := int64(kOnly["key"].(map[string]any)["id"].(float64))
	admin.mustOK("POST", fmt.Sprintf("/admin/api/groups/%d/delete", gidB), map[string]any{"move_to_group_id": defGID}, http.StatusConflict)

	// test-send 分组校验与投递
	admin.mustOK("POST", "/admin/api/test-send", map[string]any{"title": "t", "body": "x"}, http.StatusBadRequest)
	tsRes := admin.mustOK("POST", "/admin/api/test-send", map[string]any{"title": "t", "body": "x", "group_ids": []int64{gidB}}, http.StatusAccepted)
	if tsRes["target_devices"].(float64) != 1 || len(tsRes["target_groups"].([]any)) != 1 {
		t.Fatalf("test-send 目标统计错误: %v", tsRes)
	}
	if len(getSync(tok1)["messages"].([]any)) != 0 {
		t.Fatal("默认分组不应收到只发给 B 组的 test-send")
	}

	// 解除 Key 对 B 组独占绑定后删除 B 组：设备迁入默认组，多组 Key 移除 B 组
	admin.mustOK("POST", fmt.Sprintf("/admin/api/keys/%d/update", kOnlyID), map[string]any{
		"label": "only-B", "enabled": true, "group_ids": []int64{gidB, gidA},
	}, http.StatusOK)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/groups/%d/delete", gidB), map[string]any{"move_to_group_id": defGID}, http.StatusOK)
	var d3Group int64
	_ = st.DB.QueryRow(`SELECT group_id FROM devices WHERE id=?`, d3).Scan(&d3Group)
	if d3Group != defGID {
		t.Fatalf("删除分组后设备未迁移到目标组: got %d want %d", d3Group, defGID)
	}
	admin.mustOK("POST", fmt.Sprintf("/admin/api/groups/%d/update", gidA), map[string]any{"name": "研发核心组"}, http.StatusOK)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/groups/%d/update", gidA), map[string]any{"name": "默认分组"}, http.StatusConflict)
}

func TestPairingHostHeaderProtection(t *testing.T) {
	srv, _ := newFixTestServer(t)
	callPair := func(host string) (*httptest.ResponseRecorder, map[string]any) {
		req := httptest.NewRequest("POST", "/admin/api/devices/pairing", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		srv.handleNewPairing(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}
	callSettings := func(host string) string {
		req := httptest.NewRequest("GET", "/admin/api/settings", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		srv.handleGetSettings(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out["public_url_now"].(string)
	}

	// 域名 Host 头：配对拒绝且 public_url_now 为空、不消耗配对码
	srv.auth.mu.Lock()
	before := len(srv.auth.pairCodes)
	srv.auth.mu.Unlock()
	rec, out := callPair("evil.example")
	if rec.Code != http.StatusBadRequest || out["error"].(map[string]any)["code"] != "public_url_required" {
		t.Fatalf("域名 Host 污染期望 400 public_url_required，实际 %d %v", rec.Code, out)
	}
	srv.auth.mu.Lock()
	after := len(srv.auth.pairCodes)
	srv.auth.mu.Unlock()
	if before != after {
		t.Fatal("Host 校验失败不应消耗配对码名额")
	}
	if got := callSettings("evil.example"); got != "" {
		t.Fatalf("域名 Host 下 public_url_now 应为空，实际 %q", got)
	}

	// IP 与 localhost 仍允许推导
	for _, h := range []string{"192.168.1.20:8080", "localhost:8080", "[::1]:8080"} {
		rec, out = callPair(h)
		if rec.Code != http.StatusCreated {
			t.Fatalf("Host=%s 应允许生成配对码，实际 %d %v", h, rec.Code, out)
		}
		if out["server"] != "http://"+h {
			t.Fatalf("Host=%s 生成 server 错误: %v", h, out["server"])
		}
		var qr map[string]any
		_ = json.Unmarshal([]byte(out["qr_payload"].(string)), &qr)
		if qr["server"] != "http://"+h {
			t.Fatalf("qr_payload.server 与 server 不一致: %v", qr)
		}
	}

	// 配置 public_url 后优先使用，忽略 Host
	cfg := srv.getSettings()
	cfg.PublicURL = "https://push.example.com"
	if err := srv.updateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	_, out = callPair("evil.example")
	if out["server"] != "https://push.example.com" {
		t.Fatalf("配置 public_url 后仍被 Host 影响: %v", out["server"])
	}
	if got := callSettings("evil.example"); got != "https://push.example.com" {
		t.Fatalf("public_url_now 未使用配置值: %q", got)
	}
}

func TestTOTPPasswordGateAndReplayProtection(t *testing.T) {
	srv, st := newFixTestServer(t)
	ph, err := security.HashPassword("totp-admin-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.DB.Exec(`INSERT INTO admin_users(username,password_hash,created_at) VALUES('totpadmin',?,1)`, ph)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := res.LastInsertId()

	sess := &AdminSession{UserID: uid, Username: "totpadmin"}
	sessHash := "sess-hash-for-totp-test"
	callTOTPStart := func(pw string) (*httptest.ResponseRecorder, map[string]any) {
		req := jsonRequestWithCtx("POST", "/admin/api/totp/start", `{"password":`+fmt.Sprintf("%q", pw)+`}`, map[any]any{
			ctxAdmin: sess, ctxSessionHash: sessHash,
		})
		rec := httptest.NewRecorder()
		srv.handleTOTPStart(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}

	// 缺少当前密码或密码错误时拒绝生成 TOTP 绑定密钥
	if rec, _ := callTOTPStart(""); rec.Code != http.StatusForbidden {
		t.Fatalf("无密码启动 TOTP 应 403，实际 %d", rec.Code)
	}
	if rec, _ := callTOTPStart("wrong-password"); rec.Code != http.StatusForbidden {
		t.Fatalf("错误密码启动 TOTP 应 403，实际 %d", rec.Code)
	}
	rec, out := callTOTPStart("totp-admin-pass-123")
	if rec.Code != http.StatusOK {
		t.Fatalf("正确密码启动 TOTP 应 200，实际 %d %v", rec.Code, out)
	}
	uriStr := out["uri"].(string)
	u, err := url.Parse(uriStr)
	if err != nil || u.Query().Get("algorithm") != "SHA1" || u.Query().Get("digits") != "6" || u.Query().Get("period") != "30" {
		t.Fatalf("otpauth URI 参数不符合 RFC 6238 默认 SHA1: %s", uriStr)
	}
	secret := out["secret"].(string)

	// 启用 TOTP
	codeNow, _ := security.TOTPAt(secret, time.Now())
	reqEn := jsonRequestWithCtx("POST", "/admin/api/totp/enable", `{"code":"`+codeNow+`"}`, map[any]any{
		ctxAdmin: sess, ctxSessionHash: sessHash,
	})
	recEn := httptest.NewRecorder()
	srv.handleTOTPEnable(recEn, reqEn)
	if recEn.Code != http.StatusOK {
		t.Fatalf("TOTP 启用失败: %d %s", recEn.Code, recEn.Body.String())
	}

	loginAttempt := func(username, totpCode string, ipByte int) (int, string) {
		r := httptest.NewRequest("POST", "/admin/api/login", bytes.NewBufferString(`{"username":"`+username+`","password":"totp-admin-pass-123","totp_code":"`+totpCode+`"}`))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = fmt.Sprintf("10.77.0.%d:12345", ipByte)
		w := httptest.NewRecorder()
		srv.handleAdminLogin(w, r)
		return w.Code, w.Body.String()
	}

	// 启用时使用的验证码不得再次用于登录
	if code, body := loginAttempt("totpadmin", codeNow, 1); code != http.StatusUnauthorized {
		t.Fatalf("启用码重放登录应 401，实际 %d %s", code, body)
	}
	// 下一周期的新码可登录，且同一码第二次登录被拒
	nextCode, _ := security.TOTPAt(secret, time.Now().Add(30*time.Second))
	if code, body := loginAttempt("totpadmin", nextCode, 2); code != http.StatusOK {
		t.Fatalf("新周期 TOTP 登录应 200，实际 %d %s", code, body)
	}
	if code, body := loginAttempt("totpadmin", nextCode, 3); code != http.StatusUnauthorized || !strings.Contains(body, "totp_replayed") {
		t.Fatalf("同一 TOTP 码二次登录应 401 totp_replayed，实际 %d %s", code, body)
	}

	// 并发重放：同一新验证码 8 个并发请求恰好只有 1 个成功
	codeConc, _ := security.TOTPAt(secret, time.Now().Add(60*time.Second))
	// VerifyTOTPStep 允许 +1 偏移；+2 超出窗口，改用另一独立账号验证并发防重放
	sec2 := security.GenerateTOTPSecret()
	c2code, _ := security.TOTPAt(sec2, time.Now())
	_, _ = st.DB.Exec(`UPDATE admin_users SET totp_secret=?, last_totp_step=0 WHERE id=?`, sec2, uid)
	_ = codeConc
	var wg sync.WaitGroup
	var okCount int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			code, _ := loginAttempt("totpadmin", c2code, 20+n)
			if code == http.StatusOK {
				atomic.AddInt32(&okCount, 1)
			}
		}(i)
	}
	wg.Wait()
	if okCount != 1 {
		t.Fatalf("并发重放同一 TOTP 码应恰好 1 次成功，实际 %d", okCount)
	}
}

func TestRateParamsIntegerOnly(t *testing.T) {
	srv, _ := newFixTestServer(t)
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()
	admin, _ := newGroupAdminClient(t, srv, ts)
	gid := defaultGroupFromList(t, admin, "")

	// 全局默认速率：小数拒绝，整数接受并持久化
	settings := admin.mustOK("GET", "/admin/api/settings", nil, http.StatusOK)["settings"].(map[string]any)
	settings["rate_per_sec"] = 2.5
	admin.mustOK("POST", "/admin/api/settings/save", settings, http.StatusBadRequest)
	settings["rate_per_sec"] = 8
	admin.mustOK("POST", "/admin/api/settings/save", settings, http.StatusOK)
	if got := srv.getSettings().RatePerSec; got != 8 {
		t.Fatalf("RatePerSec 应为 8，实际 %d", got)
	}

	// Key 速率：创建与更新均拒绝小数，接受整数
	admin.mustOK("POST", "/admin/api/keys", map[string]any{
		"label": "frac-key", "rate_limit": 1.5, "group_ids": []int64{gid},
	}, http.StatusBadRequest)
	kResp := admin.mustOK("POST", "/admin/api/keys", map[string]any{
		"label": "int-key", "rate_limit": 7, "group_ids": []int64{gid},
	}, http.StatusCreated)
	kid := int64(kResp["key"].(map[string]any)["id"].(float64))
	admin.mustOK("POST", fmt.Sprintf("/admin/api/keys/%d/update", kid), map[string]any{
		"label": "int-key", "rate_limit": 7.5, "group_ids": []int64{gid},
	}, http.StatusBadRequest)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/keys/%d/update", kid), map[string]any{
		"label": "int-key", "rate_limit": 3, "group_ids": []int64{gid},
	}, http.StatusOK)
	for _, it := range admin.mustOK("GET", "/admin/api/keys", nil, http.StatusOK)["items"].([]any) {
		m := it.(map[string]any)
		if int64(m["id"].(float64)) == kid {
			if m["rate_limit"].(float64) != 3 {
				t.Fatalf("rate_limit 应为整数 3，实际 %v", m["rate_limit"])
			}
			return
		}
	}
	t.Fatal("未在列表中找到刚创建的 Key")
}
