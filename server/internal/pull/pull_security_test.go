package pull

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pushpush/internal/store"
)

func TestRedirectStripsCrossOriginAuthHeaders(t *testing.T) {
	const secret = "super-secret-token-abc"
	var targetGot, sameGot map[string]string

	landing := func(w http.ResponseWriter, r *http.Request, sink *map[string]string) {
		m := map[string]string{}
		for _, k := range []string{"Authorization", "Private-Token", "X-Custom-Auth", "X-Normal"} {
			m[k] = r.Header.Get(k)
		}
		*sink = m
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v1.0.0"}`))
	}

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		landing(w, r, &targetGot)
	}))
	defer target.Close()

	var origin *httptest.Server
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, origin.URL+"/landing", http.StatusFound)
		case "/cross":
			http.Redirect(w, r, target.URL+"/landing", http.StatusFound)
		default:
			landing(w, r, &sameGot)
		}
	}))
	defer origin.Close()

	yml := fmt.Sprintf(`
name: redir
request:
  url: %q
  allow_http: true
  headers:
    Authorization: "Bearer {{ auth_token }}"
    Private-Token: "{{ auth_token }}"
    X-Custom-Auth: "Token {{ auth_token }}"
    X-Normal: "keep"
extract:
  version: { json: tag_name }
`, origin.URL+"{{ params.path }}")

	tpl, err := ParseTemplate(yml)
	if err != nil {
		t.Fatal(err)
	}
	c := newSSRFClient(nil)
	ctx := context.Background()

	if _, err := c.fetch(ctx, tpl, map[string]string{"path": "/same"}, secret, "", ""); err != nil {
		t.Fatal(err)
	}
	if sameGot["Authorization"] == "" || sameGot["Private-Token"] != secret || sameGot["X-Custom-Auth"] == "" {
		t.Fatalf("同源重定向应保留鉴权头: %+v", sameGot)
	}

	if _, err := c.fetch(ctx, tpl, map[string]string{"path": "/cross"}, secret, "", ""); err != nil {
		t.Fatal(err)
	}
	if targetGot["Authorization"] != "" || targetGot["Private-Token"] != "" || targetGot["X-Custom-Auth"] != "" {
		t.Fatalf("跨源重定向泄露了鉴权头: %+v", targetGot)
	}
	if targetGot["X-Normal"] != "keep" {
		t.Fatalf("普通请求头不应被剥离: %+v", targetGot)
	}
}

func TestPreviewHasNoGroupSideEffects(t *testing.T) {
	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	eng := NewEngine(st, nil, func([]int64, string, string, string, string, int, string) error { return nil })
	g, err := st.EnsurePullRateGroup("已有分组", 30, 100, 2)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"tag_name":"v9"}`))
	}))
	defer srv.Close()

	baseYML := func(groupName string) string {
		return fmt.Sprintf(`
name: preview
request:
  url: %q
  allow_http: true
extract:
  version: { json: tag_name }
rate_group:
  name: %q
rate_limit:
  when:
    - status: [429]
`, srv.URL, groupName)
	}

	before, _ := st.ListPullRateGroups()
	res := eng.PreviewTemplate(context.Background(), baseYML("预览专属新组"), nil, "", 0, "")
	if res.Result != "rate_limited" {
		t.Fatalf("预期命中限流预览，实际 %+v", res)
	}
	res2 := eng.PreviewTemplate(context.Background(), baseYML("已有分组"), nil, "", g.ID, "")
	if res2.Result != "rate_limited" {
		t.Fatalf("预期命中限流预览，实际 %+v", res2)
	}

	after, _ := st.ListPullRateGroups()
	if len(after) != len(before) {
		t.Fatalf("预览不应新建限流分组：before=%d after=%d", len(before), len(after))
	}
	fresh, err := st.GetPullRateGroup(g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.CooldownUntil != 0 {
		t.Fatalf("预览不应把冷却写入数据库：cooldown_until=%d", fresh.CooldownUntil)
	}

	gl := newGroupLimiter(g.ID, 1000, 10, nil, time.Now())
	gl.updateCooldown(50_000)
	gl.updateCooldown(20_000)
	if gl.cooldownMS != 50_000 {
		t.Fatalf("冷却截止时间不应被旧值回退覆盖：got=%d", gl.cooldownMS)
	}
}

func TestTokenRedactedInPersistedRunErrors(t *testing.T) {
	const token = "ghp_secret_token_987654321"
	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": token, "code": token})
	}))
	defer srv.Close()

	yml := fmt.Sprintf(`
name: redact
request:
  url: %q
  allow_http: true
match:
  status: [200]
  json_equals:
    code: "expected-value"
extract:
  version: { json: tag_name }
output:
  title: "t"
`, srv.URL)

	src := &store.PullSource{Slug: "custom_redact_test", Name: "redact", YAML: yml}
	if err := st.CreatePullSource(src); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st, nil, func([]int64, string, string, string, string, int, string) error { return nil })
	if err := eng.SeedBuiltins(); err != nil {
		t.Fatal(err)
	}
	groups, err := st.ListPullRateGroups()
	if err != nil || len(groups) == 0 {
		t.Fatalf("缺少限流分组: err=%v", err)
	}
	task := &store.PullTask{
		SourceID: src.ID, Name: "redact-task", ParamsJSON: "{}", AuthToken: token,
		Cron: "0 9 * * *", Timezone: "Asia/Shanghai", RateGroupID: groups[0].ID, GroupIDsJSON: "[1]",
		Enabled: true, NextRunAt: time.Now().Add(time.Hour).UnixMilli(),
	}
	if err := st.CreatePullTask(task); err != nil {
		t.Fatal(err)
	}
	res, err := eng.RunSavedTask(context.Background(), task.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Message, token) || !strings.Contains(res.Message, "***") {
		t.Fatalf("返回错误未脱敏 token: %s", res.Message)
	}
	fresh, _ := st.GetPullTask(task.ID)
	if strings.Contains(fresh.LastError, token) {
		t.Fatalf("数据库 last_error 泄露 token: %s", fresh.LastError)
	}
	runs, err := st.ListPullRuns(task.ID, 10)
	if err != nil || len(runs) == 0 {
		t.Fatalf("缺少运行记录: err=%v", err)
	}
	for _, r := range runs {
		if strings.Contains(r.Message, token) || strings.Contains(r.Version, token) {
			t.Fatalf("pull_runs 泄露 token: %+v", r)
		}
	}
}

func TestCronInjectionStringsRejected(t *testing.T) {
	bad := []string{
		"0 9 * * *; rm -rf /",
		"$(touch /tmp/pwn) * * * *",
		"`id` * * * *",
		"*/1 * * * *",
		"@every 1s",
		"0 9 * * * | sh",
		"0 9 * * * \n 0 * * * *",
	}
	for _, s := range bad {
		if _, _, _, err := ValidateSchedule(s, "Asia/Shanghai"); err == nil {
			t.Fatalf("非法 cron 未被拒绝: %q", s)
		}
	}
	if _, _, _, err := ValidateSchedule("0 9 * * *", "../../etc"); err == nil {
		t.Fatal("非法时区路径未拒绝")
	}
}

func TestHeaderNameValidationAndIPv4MappedIPv6(t *testing.T) {
	for _, h := range []string{"Bad Header", "X-Inject: 1", " Authorization", "Authorization\t"} {
		yml := "name: h\nrequest:\n  url: https://example.com\n  headers:\n    " + fmt.Sprintf("%q", h) + ": v\nextract:\n  version: { json: tag_name }\n"
		if _, err := ParseTemplate(yml); err == nil {
			t.Fatalf("非法 header 名未拒绝: %q", h)
		}
	}

	_, n4, _ := net.ParseCIDR("127.0.0.0/8")
	c := newSSRFClient([]*net.IPNet{n4})
	if !c.ipBlocked(net.ParseIP("::ffff:127.0.0.1")) || !c.ipBlocked(net.ParseIP("127.0.0.1")) {
		t.Fatal("IPv4 映射 IPv6 回环地址应命中回环黑名单")
	}
}
