package app

import (
	"fmt"
	"net/http/httptest"
	"testing"
)

func TestPullAdminAPIEndToEnd(t *testing.T) {
	srv, _ := newFixTestServer(t)
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()
	admin, _ := newGroupAdminClient(t, srv, ts)

	// 1. 内置源模板与默认拉取分组已自动初始化
	sources := admin.mustOK("GET", "/admin/api/pull/sources", nil, 200)["items"].([]any)
	if len(sources) != 2 {
		t.Fatalf("内置源模板数量错误: %d", len(sources))
	}
	builtin := sources[0].(map[string]any)
	bid := int64(builtin["id"].(float64))
	admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/sources/%d/update", bid), map[string]any{"yaml": builtin["yaml"]}, 400)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/sources/%d/delete", bid), map[string]any{}, 400)

	rgList := admin.mustOK("GET", "/admin/api/pull/groups", nil, 200)["items"].([]any)
	if len(rgList) < 3 {
		t.Fatalf("默认拉取分组未初始化: %d", len(rgList))
	}

	// 2. 拉取分组 CRUD 与整数校验（小数返回 400）
	admin.mustOK("POST", "/admin/api/pull/groups", map[string]any{"name": "小数分组", "per_minute": 1.5}, 400)
	cg := admin.mustOK("POST", "/admin/api/pull/groups", map[string]any{"name": "测试限流组", "per_minute": 20, "per_hour": 200, "concurrency": 2}, 201)
	cgid := int64(cg["id"].(float64))

	// 3. 源模板 YAML 校验、自定义源 CRUD
	admin.mustOK("POST", "/admin/api/pull/sources", map[string]any{"yaml": "name: bad\nunknown_key: 1"}, 400)
	customYAML := `version: 1
name: 内网探测测试
type: http
request:
  url: "https://127.0.0.1:9/version"
extract:
  version: { json: tag_name }
output:
  title: "{{ version }}"
`
	cs := admin.mustOK("POST", "/admin/api/pull/sources", map[string]any{"yaml": customYAML}, 201)
	csID := int64(cs["id"].(float64))

	// 4. 订阅任务 CRUD、cron 最小间隔校验、Token 不回显
	dg := admin.mustOK("POST", "/admin/api/groups", map[string]any{"name": "拉取通知设备组"}, 201)
	dgid := int64(dg["id"].(float64))

	baseBody := func() map[string]any {
		return map[string]any{
			"source_id": csID, "name": "测试订阅", "params": map[string]any{},
			"auth_token": "ghp_supersecret_token_123456", "cron": "0 9 * * *", "timezone": "Asia/Shanghai",
			"rate_group_id": cgid, "group_ids": []int64{dgid}, "enabled": true,
		}
	}
	tooFast := baseBody()
	tooFast["cron"] = "*/1 * * * *"
	admin.mustOK("POST", "/admin/api/pull/tasks", tooFast, 400)
	noGroup := baseBody()
	noGroup["group_ids"] = []int64{}
	admin.mustOK("POST", "/admin/api/pull/tasks", noGroup, 400)

	ct := admin.mustOK("POST", "/admin/api/pull/tasks", baseBody(), 201)
	tid := int64(ct["id"].(float64))
	if _, leaked := ct["auth_token"]; leaked {
		t.Fatal("接口响应泄露了 auth_token 字段")
	}
	if ct["has_token"] != true {
		t.Fatalf("has_token 应为 true: %v", ct)
	}
	if ct["next_run_at"].(float64) <= 0 {
		t.Fatal("创建后 next_run_at 未计算")
	}

	// 源被任务引用时不可删除；限流组被任务引用时不可删除
	admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/sources/%d/delete", csID), map[string]any{}, 400)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/groups/%d/delete", cgid), map[string]any{}, 400)

	// 更新时留空 Token 保留原值；clear_token=true 清除
	upd := baseBody()
	delete(upd, "auth_token")
	upd["name"] = "改名后的订阅"
	updRes := admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/tasks/%d/update", tid), upd, 200)
	if updRes["has_token"] != true {
		t.Fatal("更新留空 Token 不应清除已保存 Token")
	}
	updClear := baseBody()
	updClear["auth_token"] = ""
	updClear["clear_token"] = true
	updClearRes := admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/tasks/%d/update", tid), updClear, 200)
	if updClearRes["has_token"] != false {
		t.Fatal("clear_token=true 应清除 Token")
	}

	// 立即运行触发 SSRF 拦截（127.0.0.1），结果记录为 error 且推进到下次调度
	runRes := admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/tasks/%d/run", tid), map[string]any{}, 200)
	rp := runRes["result"].(map[string]any)
	if rp["ok"] != false || rp["result"] != "error" {
		t.Fatalf("内网地址运行应按错误处理: %v", rp)
	}
	runs := admin.mustOK("GET", fmt.Sprintf("/admin/api/pull/tasks/%d/runs", tid), nil, 200)["items"].([]any)
	if len(runs) != 1 {
		t.Fatalf("运行历史应有 1 条记录，实际 %d", len(runs))
	}

	// 试运行草稿 YAML（不推送、不落任务状态）
	pv := admin.mustOK("POST", "/admin/api/pull/preview", map[string]any{
		"yaml": customYAML, "params": map[string]any{},
	}, 200)
	if pv["ok"] != false {
		t.Fatalf("127.0.0.1 草稿试运行应被 SSRF 拦截: %v", pv)
	}

	admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/tasks/%d/delete", tid), map[string]any{}, 200)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/groups/%d/delete", cgid), map[string]any{}, 200)
	admin.mustOK("POST", fmt.Sprintf("/admin/api/pull/sources/%d/delete", csID), map[string]any{}, 200)
}
