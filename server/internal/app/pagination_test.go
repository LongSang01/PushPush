package app

import (
	"fmt"
	"net/http/httptest"
	"testing"

	"pushpush/internal/store"
)

func TestAdminListPaginationDefault20(t *testing.T) {
	srv, st := newFixTestServer(t)
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()
	admin, _ := newGroupAdminClient(t, srv, ts)

	gid := defaultGroupFromList(t, admin, "")

	// 25 个 API Key
	for i := 0; i < 25; i++ {
		admin.mustOK("POST", "/admin/api/keys", map[string]any{"label": fmt.Sprintf("k-%02d", i), "group_ids": []int64{gid}}, 201)
	}
	keys1 := admin.mustOK("GET", "/admin/api/keys", nil, 200)
	if len(keys1["items"].([]any)) != 20 || int(keys1["total"].(float64)) != 25 || int(keys1["page_size"].(float64)) != 20 || int(keys1["page"].(float64)) != 1 {
		t.Fatalf("keys 默认分页不符合预期: items=%d total=%v", len(keys1["items"].([]any)), keys1["total"])
	}
	keys2 := admin.mustOK("GET", "/admin/api/keys?page=2", nil, 200)
	if len(keys2["items"].([]any)) != 5 {
		t.Fatalf("keys 第 2 页应为 5 条: %d", len(keys2["items"].([]any)))
	}
	if got := len(admin.mustOK("GET", "/admin/api/keys?page_size=500", nil, 200)["items"].([]any)); got != 25 {
		t.Fatalf("keys 下拉全量参数应返回 25 条: %d", got)
	}

	// 25 台设备
	for i := 0; i < 25; i++ {
		id := st.NextID()
		if _, err := st.DB.Exec(`INSERT INTO devices(id,name,group_id,token_prefix,token_hash,enabled,created_at) VALUES(?,?,?,?,?,1,1)`, id, fmt.Sprintf("dev-%02d", i), gid, fmt.Sprintf("p%d", i), fmt.Sprintf("h%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	dev1 := admin.mustOK("GET", "/admin/api/devices", nil, 200)
	if len(dev1["items"].([]any)) != 20 || int(dev1["total"].(float64)) != 25 {
		t.Fatalf("devices 默认分页错误: items=%d total=%v", len(dev1["items"].([]any)), dev1["total"])
	}
	dev2 := admin.mustOK("GET", "/admin/api/devices?page=2", nil, 200)
	if len(dev2["items"].([]any)) != 5 {
		t.Fatalf("devices 第 2 页应为 5 条: %d", len(dev2["items"].([]any)))
	}

	// 设备分组
	for i := 0; i < 25; i++ {
		id := st.NextID()
		if _, err := st.DB.Exec(`INSERT INTO device_groups(id,name,is_default,created_at) VALUES(?,?,0,1)`, id, fmt.Sprintf("grp-%02d", i)); err != nil {
			t.Fatal(err)
		}
	}
	gDefault := admin.mustOK("GET", "/admin/api/groups", nil, 200)
	if len(gDefault["items"].([]any)) != 20 {
		t.Fatalf("groups 默认每页应为 20 条: %d", len(gDefault["items"].([]any)))
	}
	gTotal := int(gDefault["total"].(float64))
	gP2 := admin.mustOK("GET", "/admin/api/groups?page=2", nil, 200)
	wantP2 := min(20, gTotal-20)
	if len(gP2["items"].([]any)) != wantP2 {
		t.Fatalf("groups 第 2 页数量错误: got=%d want=%d", len(gP2["items"].([]any)), wantP2)
	}

	// 源模板与订阅任务
	src := &store.PullSource{Slug: "pagination-test", Name: "分页测试源", YAML: "name: 分页测试源\nrequest:\n  url: https://example.com\nextract:\n  version: { json: tag_name }\n"}
	if err := st.CreatePullSource(src); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		s := &store.PullSource{Slug: fmt.Sprintf("pagination-extra-%d", i), Name: fmt.Sprintf("额外源 %d", i), YAML: "name: t\nrequest:\n  url: https://example.com\nextract:\n  version: { json: v }\n"}
		if err := st.CreatePullSource(s); err != nil {
			t.Fatal(err)
		}
		tk := &store.PullTask{
			SourceID: src.ID, Name: fmt.Sprintf("分页任务 %02d", i), ParamsJSON: "{}", Cron: "0 9 * * *", Timezone: "Asia/Shanghai",
			RateGroupID: 1, GroupIDsJSON: fmt.Sprintf("[%d]", gid), Enabled: true,
		}
		if err := st.CreatePullTask(tk); err != nil {
			t.Fatal(err)
		}
	}
	taskPage1 := admin.mustOK("GET", "/admin/api/pull/tasks", nil, 200)
	if len(taskPage1["items"].([]any)) != 20 || int(taskPage1["total"].(float64)) != 25 {
		t.Fatalf("pull tasks 默认分页错误: items=%d total=%v", len(taskPage1["items"].([]any)), taskPage1["total"])
	}
	taskPage2 := admin.mustOK("GET", "/admin/api/pull/tasks?page=2", nil, 200)
	if len(taskPage2["items"].([]any)) != 5 {
		t.Fatalf("pull tasks 第 2 页应为 5 条: %d", len(taskPage2["items"].([]any)))
	}
	if got := len(admin.mustOK("GET", "/admin/api/pull/sources?page_size=200", nil, 200)["items"].([]any)); got < 26 {
		t.Fatalf("sources page_size=200 应返回全部源模板: %d", got)
	}

	// 任务运行历史
	taskList, err := st.ListPullTasksPage(1, 0)
	if err != nil || len(taskList) == 0 {
		t.Fatal(err)
	}
	tid := taskList[0].ID
	for i := 0; i < 25; i++ {
		st.AddPullRun(&store.PullRun{TaskID: tid, RateGroupID: 1, StartedAt: int64(1000 + i), Result: "unchanged"})
	}
	r1 := admin.mustOK("GET", fmt.Sprintf("/admin/api/pull/tasks/%d/runs", tid), nil, 200)
	if len(r1["items"].([]any)) != 20 || int(r1["total"].(float64)) != 25 {
		t.Fatalf("runs 默认分页错误: items=%d total=%v", len(r1["items"].([]any)), r1["total"])
	}
	r2 := admin.mustOK("GET", fmt.Sprintf("/admin/api/pull/tasks/%d/runs?page=2", tid), nil, 200)
	if len(r2["items"].([]any)) != 5 {
		t.Fatalf("runs 第 2 页应为 5 条: %d", len(r2["items"].([]any)))
	}

	// 审计日志与消息分页响应字段
	au := admin.mustOK("GET", "/admin/api/audit", nil, 200)
	if len(au["items"].([]any)) != 20 || int(au["total"].(float64)) < 20 || int(au["page_size"].(float64)) != 20 {
		t.Fatalf("audit 默认分页错误: items=%d page_size=%v", len(au["items"].([]any)), au["page_size"])
	}
	ms := admin.mustOK("GET", "/admin/api/messages?page=1&page_size=20", nil, 200)
	if _, ok := ms["page"]; !ok {
		t.Fatal("messages 响应缺少 page 字段")
	}
}
