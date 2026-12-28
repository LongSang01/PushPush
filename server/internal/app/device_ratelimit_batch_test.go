package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDeviceBatchAckAndRateLimit(t *testing.T) {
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
	admin.mustOK("POST", "/admin/api/setup", map[string]any{
		"setup_code": code, "username": "admin", "password": "supersecret12345",
	}, http.StatusCreated)
	admin.csrf = admin.mustOK("GET", "/admin/api/session", nil, http.StatusOK)["csrf_token"].(string)

	gid := defaultGroupFromList(t, admin, "")
	keyResp := admin.mustOK("POST", "/admin/api/keys", map[string]any{"label": "batch-key", "group_ids": []int64{gid}}, http.StatusCreated)
	apiKey := keyResp["token"].(string)
	keyID := int64(keyResp["key"].(map[string]any)["id"].(float64))
	if keyID < 1_700_000_000_000 {
		t.Fatalf("API Key ID 应为时间戳: %d", keyID)
	}

	pairDevice := func(name string) (string, int64) {
		pairResp := admin.mustOK("POST", "/admin/api/devices/pairing", nil, http.StatusCreated)
		pc := pairResp["code"].(string)
		devResp := newTestClient(t, httpSrv.URL).mustOK("POST", "/v1/pair", map[string]any{"code": pc, "device_name": name}, http.StatusCreated)
		did := int64(devResp["device_id"].(float64))
		if did < 1_700_000_000_000 {
			t.Fatalf("设备 ID 应为时间戳: %d", did)
		}
		return devResp["device_token"].(string), did
	}

	devToken1, dev1ID := pairDevice("Batch-Dev-1")
	devToken2, _ := pairDevice("Batch-Dev-2")
	dev1 := newTestClient(t, httpSrv.URL)
	hdr1 := map[string]string{"Authorization": "Bearer " + devToken1}

	var seqs []int64
	for i := 0; i < 10; i++ {
		resp, m := newTestClient(t, httpSrv.URL).do("POST", "/v1/send", map[string]any{"title": "t", "body": "b"}, map[string]string{"Authorization": "Bearer " + apiKey})
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("发送消息失败: %d %v", resp.StatusCode, m)
		}
		seq := int64(m["seq"].(float64))
		if seq < 1_700_000_000_000 {
			t.Fatalf("消息 seq 应为时间戳: %d", seq)
		}
		if len(seqs) > 0 && seq <= seqs[len(seqs)-1] {
			t.Fatalf("消息 seq 未严格递增: %d <= %d", seq, seqs[len(seqs)-1])
		}
		seqs = append(seqs, seq)
	}

	var items []map[string]any
	for _, s := range seqs {
		items = append(items, map[string]any{"seq": s, "flags": 1})
	}
	// 混入重复 seq、不存在的 seq 与非本组 seq，验证批量过滤和去重
	items = append(items,
		map[string]any{"seq": seqs[0], "flags": 1},
		map[string]any{"seq": seqs[0], "flags": 2},
		map[string]any{"seq": seqs[0] + 99999999999, "flags": 1},
		map[string]any{"seq": 12345, "flags": 1},
	)
	ackResp, ackOut := dev1.do("POST", "/v1/ack", map[string]any{"items": items}, hdr1)
	if ackResp.StatusCode != http.StatusOK {
		t.Fatalf("批量 ACK 失败: %d %v", ackResp.StatusCode, ackOut)
	}
	if got := int(ackOut["accepted"].(float64)); got != 10 {
		t.Fatalf("批量 ACK accepted 应为 10，实际 %d", got)
	}
	var lastAck int64
	if err := st.DB.QueryRow(`SELECT last_ack_seq FROM devices WHERE id=?`, dev1ID).Scan(&lastAck); err != nil {
		t.Fatal(err)
	}
	if lastAck != seqs[len(seqs)-1] {
		t.Fatalf("last_ack_seq 未更新为最大 ACK seq：got=%d want=%d", lastAck, seqs[len(seqs)-1])
	}

	// 新设备桶初始满 40：连续打 60 次 sync，应出现 429 且带 Retry-After
	dev2 := newTestClient(t, httpSrv.URL)
	hdr2 := map[string]string{"Authorization": "Bearer " + devToken2}
	got200, got429 := 0, 0
	for i := 0; i < 60; i++ {
		resp, _ := dev2.do("GET", "/v1/sync?limit=1", nil, hdr2)
		switch resp.StatusCode {
		case http.StatusOK:
			got200++
		case http.StatusTooManyRequests:
			got429++
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("429 响应缺少 Retry-After")
			}
		default:
			t.Fatalf("意外状态码: %d", resp.StatusCode)
		}
	}
	if got200 == 0 || got429 == 0 || got200 > 50 {
		t.Fatalf("限流计数不符合预期：200=%d 429=%d", got200, got429)
	}
}
