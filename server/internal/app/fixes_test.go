package app

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"pushpush/internal/security"
)

func newFixTestServer(t *testing.T) (*Server, *Store) {
	t.Helper()
	cfg := &Config{Listen: "127.0.0.1:0", DataDir: t.TempDir(), TrustedProxies: []string{"127.0.0.1", "::1"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, err := NewServer(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	return srv, st
}

func jsonRequestWithCtx(method, path string, body string, vals map[any]any) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx := req.Context()
	for k, v := range vals {
		ctx = context.WithValue(ctx, k, v)
	}
	return req.WithContext(ctx)
}

func TestArgonSemaphoreAndBusyHandlers(t *testing.T) {
	// 用真实 HashPassword 后台并发占满 Argon2 槽位，验证三个密码校验处理器立即 429（不触碰 security 私有信号量）
	busySrv, busySt := newFixTestServer(t)
	bph, err := security.HashPassword("correct-password-123")
	if err != nil {
		t.Fatal(err)
	}
	bres, err := busySt.DB.Exec(`INSERT INTO admin_users(username,password_hash,created_at) VALUES('busy-alice',?,1)`, bph)
	if err != nil {
		t.Fatal(err)
	}
	buid, _ := bres.LastInsertId()
	btoken, bsess := busySrv.auth.createSession(buid, "busy-alice")
	bsessHash := security.HashSecret(btoken)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var stopOnce sync.Once
	stopWorkers := func() {
		stopOnce.Do(func() {
			close(stop)
			wg.Wait()
		})
	}
	defer stopWorkers()
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = security.HashPassword("argon-slot-saturation-password")
				}
			}
		}()
	}
	time.Sleep(100 * time.Millisecond) // 等待后台哈希占住槽位

	expectBusy := func(name string, call func() int) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if call() == http.StatusTooManyRequests {
				return
			}
		}
		t.Fatalf("%s 在 Argon2 槽位占满时未返回 429", name)
	}
	expectBusy("登录", func() int {
		rec := httptest.NewRecorder()
		busySrv.handleAdminLogin(rec, jsonRequestWithCtx("POST", "/admin/api/login", `{"username":"busy-alice","password":"bad-password-123"}`, nil))
		return rec.Code
	})
	expectBusy("改密", func() int {
		rec := httptest.NewRecorder()
		busySrv.handleChangePassword(rec, jsonRequestWithCtx("POST", "/admin/api/password", `{"old_password":"wrong-old-pass","new_password":"new-password-12345"}`, map[any]any{
			ctxAdmin: bsess, ctxSessionHash: bsessHash,
		}))
		return rec.Code
	})
	expectBusy("关 TOTP", func() int {
		rec := httptest.NewRecorder()
		busySrv.handleTOTPDisable(rec, jsonRequestWithCtx("POST", "/admin/api/totp/disable", `{"password":"wrong-pass"}`, map[any]any{
			ctxAdmin: bsess, ctxSessionHash: bsessHash,
		}))
		return rec.Code
	})
	stopWorkers()

	srv, st := newFixTestServer(t)
	ph, err := security.HashPassword("correct-password-123")
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.DB.Exec(`INSERT INTO admin_users(username,password_hash,created_at) VALUES('alice',?,1)`, ph)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := res.LastInsertId()
	token, sess := srv.auth.createSession(uid, "alice")
	sessHash := security.HashSecret(token)

	// 改密旧密码失败限流：5 次后第 6 次 429
	rec := httptest.NewRecorder()
	for i := 0; i < 5; i++ {
		rec = httptest.NewRecorder()
		srv.handleChangePassword(rec, jsonRequestWithCtx("POST", "/admin/api/password", `{"old_password":"wrong-old-pass","new_password":"new-password-12345"}`, map[any]any{
			ctxAdmin: sess, ctxSessionHash: sessHash,
		}))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("第 %d 次旧密码错误期望 403，实际 %d", i+1, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	srv.handleChangePassword(rec, jsonRequestWithCtx("POST", "/admin/api/password", `{"old_password":"wrong-old-pass","new_password":"new-password-12345"}`, map[any]any{
		ctxAdmin: sess, ctxSessionHash: sessHash,
	}))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("改密失败超限应返回 429，实际 %d", rec.Code)
	}

	// TOTP 关闭失败限流
	for i := 0; i < 5; i++ {
		rec = httptest.NewRecorder()
		srv.handleTOTPDisable(rec, jsonRequestWithCtx("POST", "/admin/api/totp/disable", `{"password":"wrong-pass"}`, map[any]any{
			ctxAdmin: sess, ctxSessionHash: sessHash,
		}))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("第 %d 次关 TOTP 密码错误期望 403，实际 %d", i+1, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	srv.handleTOTPDisable(rec, jsonRequestWithCtx("POST", "/admin/api/totp/disable", `{"password":"wrong-pass"}`, map[any]any{
		ctxAdmin: sess, ctxSessionHash: sessHash,
	}))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("关 TOTP 失败超限应返回 429，实际 %d", rec.Code)
	}

	// 未失败前成功后 Reset：新用户场景下先验证改密成功后计数清空
	srv2, st2 := newFixTestServer(t)
	ph2, _ := security.HashPassword("old-password-12345")
	r2, _ := st2.DB.Exec(`INSERT INTO admin_users(username,password_hash,created_at) VALUES('bob',?,1)`, ph2)
	uid2, _ := r2.LastInsertId()
	tok2, sess2 := srv2.auth.createSession(uid2, "bob")
	sh2 := security.HashSecret(tok2)
	for i := 0; i < 4; i++ {
		rec = httptest.NewRecorder()
		srv2.handleChangePassword(rec, jsonRequestWithCtx("POST", "/admin/api/password", `{"old_password":"bad-old-password","new_password":"brand-new-pass-123"}`, map[any]any{
			ctxAdmin: sess2, ctxSessionHash: sh2,
		}))
	}
	// 清理另一个会话并塞入 totpPending，验证改密成功连带清理
	tokOther, _ := srv2.auth.createSession(uid2, "bob")
	otherHash := security.HashSecret(tokOther)
	srv2.auth.mu.Lock()
	srv2.auth.totpPending[otherHash] = "JBSWY3DPEHPK3PXP"
	srv2.auth.mu.Unlock()

	rec = httptest.NewRecorder()
	srv2.handleChangePassword(rec, jsonRequestWithCtx("POST", "/admin/api/password", `{"old_password":"old-password-12345","new_password":"brand-new-pass-123"}`, map[any]any{
		ctxAdmin: sess2, ctxSessionHash: sh2,
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("正确旧密码改密应成功，实际 %d %s", rec.Code, rec.Body.String())
	}
	srv2.auth.mu.Lock()
	_, otherExists := srv2.auth.sessions[otherHash]
	_, pendingExists := srv2.auth.totpPending[otherHash]
	srv2.auth.mu.Unlock()
	if otherExists || pendingExists {
		t.Fatal("改密后其它会话及其 totpPending 应被删除")
	}
	// 外部行为断言 Reset：改密前已累计 4 次失败；成功后连续 5 次错误旧密码仍 403，第 6 次才 429
	for i := 0; i < 5; i++ {
		rec = httptest.NewRecorder()
		srv2.handleChangePassword(rec, jsonRequestWithCtx("POST", "/admin/api/password", `{"old_password":"bad-old-password","new_password":"another-pass-123"}`, map[any]any{
			ctxAdmin: sess2, ctxSessionHash: sh2,
		}))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("改密成功后第 %d 次旧密码错误期望 403，实际 %d", i+1, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	srv2.handleChangePassword(rec, jsonRequestWithCtx("POST", "/admin/api/password", `{"old_password":"bad-old-password","new_password":"another-pass-123"}`, map[any]any{
		ctxAdmin: sess2, ctxSessionHash: sh2,
	}))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("改密成功后第 6 次旧密码错误期望 429，实际 %d", rec.Code)
	}
}

func TestMessageDetailOverlaySeqIsolation(t *testing.T) {
	srv, _ := newFixTestServer(t)
	m1, _, err := srv.publish(1, []int64{srv.defaultGroupID()}, PublishInput{Title: "m1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	m2, _, err := srv.publish(1, []int64{srv.defaultGroupID()}, PublishInput{Title: "m2"}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = srv.st.DB.Exec(`INSERT INTO devices(name,group_id,token_prefix,token_hash,enabled,created_at) VALUES('dev',(SELECT id FROM device_groups WHERE is_default=1),'p','h',1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	// 两条消息 ACK 均只留在内存增量中，未 FlushNow
	srv.stats.Record(1, m1.Seq, FlagArrived, 1)
	srv.stats.Record(1, m2.Seq, FlagArrived|FlagClicked, 1)

	req := httptest.NewRequest("GET", "/admin/api/messages/"+itoa(m1.Seq), nil)
	req.SetPathValue("seq", itoa(m1.Seq))
	rec := httptest.NewRecorder()
	srv.handleMessageDetail(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("详情接口状态 %d", rec.Code)
	}
	var detail struct {
		Devices []DeviceDeliveryView `json:"devices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Devices) != 1 || detail.Devices[0].Flags != FlagArrived {
		t.Fatalf("详情混入了其它 seq 的内存增量: %+v", detail.Devices)
	}

	rows := srv.stats.OverlayRows(nil, map[int64]struct{}{m1.Seq: {}})
	if len(rows) != 1 || rows[0].MessageSeq != m1.Seq {
		t.Fatalf("OverlayRows 未按允许 seq 过滤: %+v", rows)
	}
	counts := srv.computeMsgCounts([]*Message{m1, m2})
	if counts[0].ArrivedCount != 1 || counts[1].ArrivedCount != 1 {
		t.Fatalf("列表内存增量统计异常: %+v", counts)
	}
}

func TestIdempotencyScopedByAPIKey(t *testing.T) {
	srv, _ := newFixTestServer(t)
	send := func(keyID int64, idem, body string) (int, map[string]any) {
		k := &APIKeyRecord{ID: keyID, GroupIDs: []int64{srv.defaultGroupID()}}
		req := jsonRequestWithCtx("POST", "/v1/send", `{"title":"t","body":"`+body+`"}`, map[any]any{ctxAPIKey: k})
		req.Header.Set("Idempotency-Key", idem)
		rec := httptest.NewRecorder()
		srv.handleSend(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	c1, b1 := send(1, "same-idem", "key1-body")
	c2, b2 := send(2, "same-idem", "key2-body")
	if c1 != http.StatusAccepted || c2 != http.StatusAccepted {
		t.Fatalf("不同 Key 相同幂等键均应入库成功: %d %v / %d %v", c1, b1, c2, b2)
	}
	if b1["seq"] == b2["seq"] {
		t.Fatalf("不同 Key 的幂等键不应共享 seq: %v", b1["seq"])
	}
	cDup, bDup := send(1, "same-idem", "changed-body")
	if cDup != http.StatusOK || bDup["duplicate"] != true || bDup["seq"] != b1["seq"] {
		t.Fatalf("同 Key 重试应 duplicate=true 且 seq 相同: %d %v", cDup, bDup)
	}
	m2, ok := srv.loadMessageBySeq(int64(b2["seq"].(float64)))
	if !ok || m2.Body != "key2-body" || m2.APIKeyID != 2 {
		t.Fatalf("Key2 消息内容或归属错误: %+v", m2)
	}
	// 超长原始幂等键（加前缀前）仍按 128 字节限制
	longIdem := strings.Repeat("a", 129)
	cLong, _ := send(1, longIdem, "x")
	if cLong != http.StatusBadRequest {
		t.Fatalf("超过 128 字节的幂等键应返回 400，实际 %d", cLong)
	}
}

func TestHTTPServerTimeoutsForSlowlorisAndSSE(t *testing.T) {
	srv, _ := newFixTestServer(t)
	httpSrv := srv.buildHTTPServer()
	if httpSrv.ReadTimeout != 30*time.Second {
		t.Fatalf("ReadTimeout 应为 30s，实际 %v", httpSrv.ReadTimeout)
	}
	if httpSrv.WriteTimeout != 0 {
		t.Fatalf("不应设置短 WriteTimeout 破坏 SSE，实际 %v", httpSrv.WriteTimeout)
	}
}

func TestSSESessionInvalidationAndTOTPMapCleanup(t *testing.T) {
	srv, _ := newFixTestServer(t)
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()

	for _, mode := range []string{"delete", "clearAll"} {
		token, sess := srv.auth.createSession(1, "admin")
		h := security.HashSecret(token)

		req, _ := http.NewRequest("GET", ts.URL+"/admin/api/events", nil)
		req.AddCookie(&http.Cookie{Name: adminCookieName(req), Value: token})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(resp.Body)
		// 读取到 hello 事件空行结束
		for i := 0; i < 8; i++ {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("读取 SSE hello 失败: %v", err)
			}
			if line == "\n" {
				break
			}
		}
		srv.auth.mu.Lock()
		lastSeenAfterConnect := sess.LastSeen
		srv.auth.mu.Unlock()
		srv.sse.Broadcast("test-unthrottled-"+mode+itoa(time.Now().UnixNano()), map[string]any{"k": "v"})
		time.Sleep(1200 * time.Millisecond) // 跨过 1s 周期会话检查
		srv.auth.mu.Lock()
		lastSeenNow := sess.LastSeen
		srv.auth.mu.Unlock()
		if !lastSeenNow.Equal(lastSeenAfterConnect) {
			t.Fatal("SSE 校验会话不应刷新 LastSeen")
		}

		if mode == "delete" {
			srv.auth.deleteSession(h)
		} else {
			srv.auth.clearAllSessions()
		}
		closedCh := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, br)
			close(closedCh)
		}()
		select {
		case <-closedCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s 后 SSE 流未在超时内关闭", mode)
		}
		resp.Body.Close()

		deadline := time.Now().Add(2 * time.Second)
		for {
			srv.sse.mu.Lock()
			n := len(srv.sse.clients)
			srv.sse.mu.Unlock()
			if n == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("SSE 退出后未释放连接槽位")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// 过期删除与超过 32 个淘汰均清理 totpPending
	tokenA, sessA := srv.auth.createSession(1, "admin")
	hA := security.HashSecret(tokenA)
	srv.auth.mu.Lock()
	srv.auth.totpPending[hA] = "secret-a"
	sessA.LastSeen = time.Now().Add(-24 * time.Hour)
	srv.auth.mu.Unlock()
	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/session", nil)
	req.AddCookie(&http.Cookie{Name: adminCookieName(req), Value: tokenA})
	rec := httptest.NewRecorder()
	srv.requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec, req)
	srv.auth.mu.Lock()
	_, pendingA := srv.auth.totpPending[hA]
	srv.auth.mu.Unlock()
	if pendingA {
		t.Fatal("会话过期删除时应清理 totpPending")
	}

	firstTok, _ := srv.auth.createSession(1, "admin")
	firstHash := security.HashSecret(firstTok)
	srv.auth.mu.Lock()
	srv.auth.totpPending[firstHash] = "secret-evict"
	srv.auth.mu.Unlock()
	for i := 0; i < 32; i++ {
		srv.auth.createSession(1, "admin")
	}
	srv.auth.mu.Lock()
	_, evictedPending := srv.auth.totpPending[firstHash]
	_, evictedSess := srv.auth.sessions[firstHash]
	srv.auth.mu.Unlock()
	if evictedSess || evictedPending {
		t.Fatal("超过 32 个淘汰最老会话时应同步清理 totpPending")
	}
}

func TestLatencySampleDedupAndHTTPAckForcedVia2(t *testing.T) {
	srv, _ := newFixTestServer(t)
	m, _, err := srv.publish(1, []int64{srv.defaultGroupID()}, PublishInput{Title: "lat"}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = srv.st.DB.Exec(`INSERT INTO devices(id,name,group_id,token_prefix,token_hash,enabled,created_at) VALUES(7,'dev',(SELECT id FROM device_groups WHERE is_default=1),'p7','h7',1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	dev := &DeviceRecord{ID: 7}
	body := `{"items":[{"seq":` + itoa(m.Seq) + `,"flags":1,"via":1}]}`
	req := jsonRequestWithCtx("POST", "/v1/ack", body, map[any]any{ctxDevice: dev})
	rec := httptest.NewRecorder()
	srv.handleHTTPAck(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP ACK 失败: %d", rec.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["accepted"] != float64(1) {
		t.Fatalf("HTTP ACK 响应异常: %v %v", err, out)
	}
	// HTTP ACK 即使伪造 via=1 也必须强制落为 via=2（补拉），不污染实时 WS 延迟；
	// 实时延迟采样去重与 via=2 不采样由 stats 包 TestStatsLatencySampleDedup 直接验证。
	rows := srv.stats.OverlayRows(nil, map[int64]struct{}{m.Seq: {}})
	if len(rows) != 1 || rows[0].Via != 2 {
		t.Fatalf("HTTP ACK via 应被强制为 2: %+v", rows)
	}
	srv.stats.FlushNow()
	var dbVia int
	if err := srv.st.DB.QueryRow(`SELECT via FROM message_delivery WHERE message_seq=? AND device_id=7`, m.Seq).Scan(&dbVia); err != nil || dbVia != 2 {
		t.Fatalf("HTTP ACK 落库 via 应为 2，实际 %d err=%v", dbVia, err)
	}
}

func TestSyncSinceLastSeenAndConcurrentWrites(t *testing.T) {
	srv, st := newFixTestServer(t)
	res, err := st.DB.Exec(`INSERT INTO devices(name,group_id,token_prefix,token_hash,enabled,created_at) VALUES('dev',(SELECT id FROM device_groups WHERE is_default=1),'px','hx',1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	devID, _ := res.LastInsertId()
	futureTs := time.Now().Add(time.Hour).UnixMilli()
	_, _ = st.DB.Exec(`UPDATE devices SET last_seen_at=? WHERE id=?`, futureTs, devID)
	dev := &DeviceRecord{ID: devID, LastAckSeq: 0}

	for _, bad := range []string{"abc", "999999999999999999999", "1.5"} {
		req := httptest.NewRequest("GET", "/v1/sync?since="+bad, nil)
		ctx := context.WithValue(req.Context(), ctxDevice, dev)
		rec := httptest.NewRecorder()
		srv.handleSync(rec, req.WithContext(ctx))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法 since=%s 应返回 400，实际 %d", bad, rec.Code)
		}
	}
	for _, okVal := range []string{"-5", "0"} {
		req := httptest.NewRequest("GET", "/v1/sync?since="+okVal, nil)
		ctx := context.WithValue(req.Context(), ctxDevice, dev)
		rec := httptest.NewRecorder()
		srv.handleSync(rec, req.WithContext(ctx))
		if rec.Code != http.StatusOK {
			t.Fatalf("合法 since=%s 应返回 200，实际 %d", okVal, rec.Code)
		}
	}
	var gotSeen int64
	_ = st.DB.QueryRow(`SELECT last_seen_at FROM devices WHERE id=?`, devID).Scan(&gotSeen)
	if gotSeen < futureTs {
		t.Fatalf("last_seen_at 被较旧时间覆盖: got %d want >= %d", gotSeen, futureTs)
	}

	// Audit 内部持有 writeMu，与 publish 并发执行不应死锁
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			st.Audit("test", "127.0.0.1", strings.Repeat("审", 150)+itoa(int64(n)))
		}(i)
		go func(n int) {
			defer wg.Done()
			_, _, _ = srv.publish(1, []int64{srv.defaultGroupID()}, PublishInput{Title: "t", Body: itoa(int64(n))}, "")
		}(i)
	}
	wg.Wait()
	rows := st.ListAudit(10)
	found := false
	for _, r := range rows {
		if r.Event == "test" {
			found = true
			if len(r.Detail) > 300 || !utf8.ValidString(r.Detail) {
				t.Fatalf("审计 detail 截断产生非法 UTF-8 或超长: %d bytes", len(r.Detail))
			}
		}
	}
	if !found {
		t.Fatal("未写入审计日志")
	}
}

func TestPublishErrorsKeyValidationPairCodeAndConfig(t *testing.T) {
	srv, st := newFixTestServer(t)
	k := &APIKeyRecord{ID: 1, GroupIDs: []int64{srv.defaultGroupID()}}
	// 参数错误 -> 400
	rec := httptest.NewRecorder()
	srv.handleSend(rec, jsonRequestWithCtx("POST", "/v1/send", `{"click_url":"javascript:alert(1)"}`, map[any]any{ctxAPIKey: k}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("publish 参数错误应返回 400，实际 %d", rec.Code)
	}

	// 内部 DB 错误 -> 500 固定文案（直接调 handleSend 绕过 Key 查询）
	_ = st.Close()
	rec = httptest.NewRecorder()
	srv.handleSend(rec, jsonRequestWithCtx("POST", "/v1/send", `{"body":"hello"}`, map[any]any{ctxAPIKey: k}))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("publish DB 错误应返回 500，实际 %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "closed") || strings.Contains(rec.Body.String(), "sql") {
		t.Fatalf("500 响应不应回显底层 SQL 错误: %s", rec.Body.String())
	}

	// IP 白名单与 label rune 校验
	for _, good := range []string{"", "   ", "1.2.3.4, 10.0.0.0/8", "2001:db8::1/64"} {
		if err := validateKeyParams(&APIKeyRecord{Label: strings.Repeat("标", 64), IPAllowlist: good}); err != nil {
			t.Fatalf("合法参数被拒绝 ip=%q: %v", good, err)
		}
	}
	for _, bad := range []string{"1.2.3.4,bad", "1.2.3.4,", "999.1.1.1", "10.0.0.0/33"} {
		if err := validateKeyParams(&APIKeyRecord{Label: "ok", IPAllowlist: bad}); err == nil {
			t.Fatalf("非法 IP 白名单应被拒绝: %q", bad)
		}
	}
	if err := validateKeyParams(&APIKeyRecord{Label: strings.Repeat("标", 65)}); err == nil {
		t.Fatal("65 字符 label 应被拒绝")
	}

	// 配对码满 10 个：优先清理过期，再删 ExpiresAt 最早的有效码
	srv2, _ := newFixTestServer(t)
	a := srv2.auth
	now := time.Now()
	earliestCode := "earliest-valid-code"
	a.mu.Lock()
	for i := 0; i < 9; i++ {
		h := security.HashSecret(itoa(int64(i + 100)))
		a.pairCodes[h] = pairingEntry{ExpiresAt: now.Add(time.Duration(i+10) * time.Minute)}
	}
	a.pairCodes[security.HashSecret(earliestCode)] = pairingEntry{ExpiresAt: now.Add(2 * time.Minute)}
	a.pairCodes["expired-hash"] = pairingEntry{ExpiresAt: now.Add(-time.Minute)}
	a.mu.Unlock()
	_ = a.newPairCode()
	a.mu.Lock()
	_, earliestStillThere := a.pairCodes[security.HashSecret(earliestCode)]
	_, expiredStillThere := a.pairCodes["expired-hash"]
	_, oneValidStillThere := a.pairCodes[security.HashSecret(itoa(int64(100)))]
	total := len(a.pairCodes)
	a.mu.Unlock()
	if earliestStillThere || expiredStillThere || !oneValidStillThere || total != 10 {
		t.Fatalf("配对码淘汰策略错误: earliest=%v expired=%v other=%v total=%d",
			earliestStillThere, expiredStillThere, oneValidStillThere, total)
	}

	// 严格 YAML：未知字段、多文档拒绝
	for _, badYAML := range []string{
		"listen: \"127.0.0.1:8080\"\nunknown_field: 1\n",
		"listen: \"127.0.0.1:8080\"\n---\nlisten: \"127.0.0.1:9090\"\n",
	} {
		p := t.TempDir() + "/bad.yml"
		if err := os.WriteFile(p, []byte(badYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(p); err == nil {
			t.Fatalf("非法 YAML 应被拒绝: %q", badYAML)
		}
	}
}

func TestSetupInsertErrorClassificationAndPasswordMsg(t *testing.T) {
	srv, st := newFixTestServer(t)
	code, err := srv.InitSetupCodeIfNeeded()
	if err != nil {
		t.Fatal(err)
	}
	// 非唯一约束的 DB 错误应返回 500 而不是 409
	_, err = st.DB.Exec(`CREATE TRIGGER fail_admin_insert BEFORE INSERT ON admin_users BEGIN SELECT RAISE(ABORT, 'disk io failure'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.handleAdminSetup(rec, jsonRequestWithCtx("POST", "/admin/api/setup",
		`{"setup_code":"`+code+`","username":"admin","password":"supersecret12345"}`, nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("setup 内部 DB 错误应返回 500，实际 %d %s", rec.Code, rec.Body.String())
	}
	_, _ = st.DB.Exec(`DROP TRIGGER fail_admin_insert`)

	// 唯一约束冲突 -> 409
	_, err = st.DB.Exec(`CREATE TRIGGER unique_admin_insert BEFORE INSERT ON admin_users BEGIN SELECT RAISE(ABORT, 'UNIQUE constraint failed: admin_users.username'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	srv.handleAdminSetup(rec, jsonRequestWithCtx("POST", "/admin/api/setup",
		`{"setup_code":"`+code+`","username":"admin","password":"supersecret12345"}`, nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("setup 用户名冲突应返回 409，实际 %d %s", rec.Code, rec.Body.String())
	}
	_, _ = st.DB.Exec(`DROP TRIGGER unique_admin_insert`)

	// 密码长度文案与实际字节检查一致
	rec = httptest.NewRecorder()
	srv.handleAdminSetup(rec, jsonRequestWithCtx("POST", "/admin/api/setup",
		`{"setup_code":"`+code+`","username":"admin","password":"short"}`, nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "12~128 字节") {
		t.Fatalf("密码长度报错文案不符: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSubpathGzipUTF8AndAPIKeyJSON(t *testing.T) {
	cfg := &Config{Listen: "127.0.0.1:0", DataDir: t.TempDir(), BasePath: "/push", TrustedProxies: []string{"127.0.0.1"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, _ := NewServer(cfg, st)

	for _, tc := range []struct {
		orig, query, want string
	}{
		{"/admin", "", "/push/admin/"},
		{"/admin", "?a=1&b=2", "/push/admin/?a=1&b=2"},
		{"/push/admin", "?x=y", "/push/admin/?x=y"},
	} {
		req := httptest.NewRequest("GET", tc.orig+tc.query, nil)
		rec := httptest.NewRecorder()
		srv.basePathMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("不应进入下游 handler: %s", r.URL.Path)
		})).ServeHTTP(rec, req)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != tc.want {
			t.Fatalf("GET %s 跳转期望 %s，实际 %d %s", tc.orig+tc.query, tc.want, rec.Code, rec.Header().Get("Location"))
		}
	}

	for _, tc := range []struct {
		hdr  string
		want bool
	}{
		{"", false}, {"gzip", true}, {"GZIP", true}, {"xgzip", false}, {"br, xgzip", false},
		{"gzip;q=0", false}, {"gzip; q=0.0", false}, {"gzip;q=0.5", true}, {"br, gzip; q=1", true},
		{"gzip;q=abc", false}, {"*", true}, {"*;q=0", false},
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("Accept-Encoding", tc.hdr)
		if got := acceptsGzip(req); got != tc.want {
			t.Fatalf("Accept-Encoding %q acceptsGzip=%v，期望 %v", tc.hdr, got, tc.want)
		}
	}

	// UTF-8 rune 安全截断设备名
	srv2, _ := newFixTestServer(t)
	pairCode := srv2.auth.newPairCode()
	longName := strings.Repeat("设备名", 20) // 180 bytes
	rec := httptest.NewRecorder()
	srv2.handlePair(rec, jsonRequestWithCtx("POST", "/v1/pair", `{"code":"`+pairCode+`","device_name":"`+longName+`"}`, nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("配对失败: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	name := out["name"].(string)
	if len(name) > 128 || !utf8.ValidString(name) {
		t.Fatalf("设备名截断后超长或 UTF-8 非法: len=%d valid=%v", len(name), utf8.ValidString(name))
	}

	// api_key_id JSON 标签与 WS 手工帧不受影响
	m := &Message{Seq: 1, ID: "x", APIKeyID: 42}
	b, _ := json.Marshal(m)
	if !strings.Contains(string(b), `"api_key_id":42`) {
		t.Fatalf("Message JSON 应包含 api_key_id: %s", string(b))
	}
	wire := string(srv2.marshalWireMessage(m))
	if strings.Contains(wire, "api_key_id") {
		t.Fatalf("WS wire 消息不应包含 api_key_id: %s", wire)
	}
}
