package pull

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pushpush/internal/config"
	"pushpush/internal/store"
)

func TestBuiltinTemplatesParseAndValidate(t *testing.T) {
	for _, raw := range []string{BuiltinGitHubYAML, BuiltinGitLabYAML} {
		tpl, err := ParseTemplate(raw)
		if err != nil {
			t.Fatalf("内置模板解析失败: %v", err)
		}
		if tpl.Extract["version"].JSON == "" {
			t.Fatal("内置模板必须提取 version")
		}
		if len(tpl.RateLimit.When) == 0 {
			t.Fatal("内置模板必须配置 YAML 限流检测规则")
		}
	}

	// 严格字段检查：拼错字段、缺少 version、未知过滤器均应拒绝
	badCases := []string{
		"version: 1\nname: x\nreqest:\n  url: https://example.com\nextract:\n  version: {json: a}\noutput: {title: '{{ version }}'}",
		"version: 1\nname: x\nrequest:\n  url: https://example.com\nextract:\n  v: {json: a}\noutput: {title: '{{ v }}'}",
		"version: 1\nname: x\nrequest:\n  url: https://example.com\nextract:\n  version: {json: a, regex: 'a'}\noutput: {title: '{{ version }}'}",
		"version: 1\nname: x\nrequest:\n  url: https://example.com\nextract:\n  version: {json: a}\noutput: {title: '{{ params.x | upper }}'}",
		"version: 1\nname: x\nrequest:\n  url: https://example.com\nextract:\n  version: {json: a}\noutput: {title: '{{ undefined_extract_field }}'}",
	}
	for i, raw := range badCases {
		if _, err := ParseTemplate(raw); err == nil {
			t.Fatalf("非法模板 #%d 未被拒绝", i)
		}
	}
}

func TestRenderTemplateFiltersAndDefault(t *testing.T) {
	tpl, err := ParseTemplate(`
version: 1
name: t
request:
  url: "https://example.com/{{ params.path }}"
extract:
  version: { json: tag_name }
output:
  title: "{{ params.owner | default('cli') }}/{{ params.repo | urlencode }} {{ version }}"
`)
	if err != nil {
		t.Fatal(err)
	}
	// 未提供 owner 时 default 过滤器应生效；repo 含 / 应 urlencode；notes 中的 {{ }} 不被二次解析
	notes := "hello {{ version }} {{ auth_token }}"
	got, err := tpl.renderTemplate("{{ params.owner | default('cli') }}/{{ params.repo | urlencode }} | {{ version }}", map[string]string{"repo": "a/b"}, "SECRET", map[string]string{"version": notes})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "cli/a%2Fb | ") || !strings.Contains(got, "{{ auth_token }}") || strings.Contains(got, "SECRET") {
		t.Fatalf("模板渲染不符合预期: %s", got)
	}

	// 缺失参数无默认值时应报错，错误信息不泄露 auth_token
	_, err = tpl.renderTemplate("{{ params.repo }} {{ auth_token }}", map[string]string{}, "SECRET", nil)
	if err == nil || !strings.Contains(err.Error(), "params.repo") {
		t.Fatalf("缺少参数未报错: %v", err)
	}
}

func TestExtractAndSemverAndRateLimit(t *testing.T) {
	tpl, err := ParseTemplate(`
version: 1
name: t
request:
  url: https://example.com
extract:
  ver_short: { regex: '^v(.+)$', from: version }
  version: { json: data.tag }
  via_header: { header: X-Version }
output:
  title: "{{ ver_short }}"
`)
	if err != nil {
		t.Fatal(err)
	}
	h := func() http.Header { hh := http.Header{}; hh.Set("X-Version", "hdr-1"); return hh }()
	fields, err := applyExtract(tpl, []byte(`{"data":{"tag":"v2.3.4"}}`), h)
	if err != nil {
		t.Fatal(err)
	}
	if fields["version"] != "v2.3.4" || fields["ver_short"] != "2.3.4" || fields["via_header"] != "hdr-1" {
		t.Fatalf("提取结果错误: %#v", fields)
	}

	if !semverGreater("v1.2.0", "1.1.9") || !semverGreater("1.10.0", "1.9.0") || !semverGreater("1.0.0", "1.0.0-rc.1") {
		t.Fatal("semverGreater 正例失败")
	}
	if semverGreater("v1.2.0", "1.2.0") || semverGreater("1.0.0-rc.1", "1.0.0") {
		t.Fatal("semverGreater 反例失败")
	}

	rlTpl, err := ParseTemplate(`
version: 1
name: rl
request: { url: "https://example.com" }
extract:
  version: { json: tag }
output: { title: "{{ version }}" }
rate_limit:
  when:
    - status: [429]
    - status: [403]
      headers: { X-RateLimit-Remaining: "0" }
      json: { message: "*rate limit*" }
  retry_after_header: Retry-After
  reset_at_header: X-RateLimit-Reset
  default_cooldown: 15m
`)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cd, hit, _ := evaluateRateLimit(rlTpl, 429, func() http.Header { hh := http.Header{}; hh.Set("Retry-After", "45"); return hh }(), []byte(`{}`), now)
	if !hit || cd != 45*time.Second {
		t.Fatalf("Retry-After 冷却解析失败: %v %v", hit, cd)
	}
	// Retry-After: 1 被最小 10s 夹紧
	cd, hit, _ = evaluateRateLimit(rlTpl, 429, func() http.Header { hh := http.Header{}; hh.Set("Retry-After", "1"); return hh }(), []byte(`{}`), now)
	if !hit || cd != 10*time.Second {
		t.Fatalf("最小冷却夹紧失败: %v %v", hit, cd)
	}
	// 403 + remaining 0 + json message 通配命中，reset header 生效
	resetTs := time.Now().Add(20 * time.Minute).Unix()
	hh := http.Header{}
	hh.Set("X-RateLimit-Remaining", "0")
	hh.Set("X-RateLimit-Reset", fmt.Sprint(resetTs))
	cd, hit, _ = evaluateRateLimit(rlTpl, 403, hh, []byte(`{"message":"API rate limit exceeded"}`), now)
	if !hit || cd < 19*time.Minute || cd > 21*time.Minute {
		t.Fatalf("X-RateLimit-Reset 冷却解析失败: %v %v", hit, cd)
	}
	// 普通 403（非配额耗尽）不应误判
	_, hit, _ = evaluateRateLimit(rlTpl, 403, http.Header{}, []byte(`{"message":"forbidden"}`), now)
	if hit {
		t.Fatal("普通 403 不应触发限流")
	}
}

func TestGroupLimiterBudgets(t *testing.T) {
	now := time.Now()
	gl := newGroupLimiter(1, 0, 3, nil, now)
	g := &store.PullRateGroup{ID: 1, PerMinute: 3, PerHour: 5, Concurrency: 1}
	// 初始令牌桶应为满桶（3 个令牌），前 3 次立即通过
	for i := 0; i < 3; i++ {
		if ok, _, _ := gl.checkAndConsume(g, now); !ok {
			t.Fatalf("第 %d 次请求应通过", i+1)
		}
	}
	ok, retryAt, _ := gl.checkAndConsume(g, now)
	if ok || !retryAt.After(now) {
		t.Fatal("超过每分钟上限后应限流并返回未来重试时间")
	}
	// 1 分钟后令牌补充，但每小时 5 次窗口只再允许 2 次
	later := now.Add(61 * time.Second)
	for i := 0; i < 2; i++ {
		if ok, _, _ := gl.checkAndConsume(g, later); !ok {
			t.Fatalf("小时窗口内第 %d 次补充请求应通过", i+1)
		}
	}
	if ok, _, reason := gl.checkAndConsume(g, later.Add(5*time.Second)); ok || !strings.Contains(reason, "每小时") {
		t.Fatalf("每小时滑动窗口未生效: %v %s", ok, reason)
	}

	if !gl.acquireSlot(1) || gl.acquireSlot(1) {
		t.Fatal("并发槽限制错误")
	}
	gl.releaseSlot()
	if !gl.acquireSlot(1) {
		t.Fatal("释放并发槽后应可再次获取")
	}
	gl.releaseSlot()
}

func TestScheduleAndSSRF(t *testing.T) {
	if _, err := NextRunMillis("*/1 * * * *", "Asia/Shanghai"); err == nil {
		t.Fatal("每分钟一次的过密 cron 应被拒绝")
	}
	if _, err := NextRunMillis("0 9 * * *", "Invalid/Zone"); err == nil {
		t.Fatal("非法时区应被拒绝")
	}
	if next, err := NextRunMillis("0 9 * * *", "Asia/Shanghai"); err != nil || next <= time.Now().UnixMilli() {
		t.Fatalf("合法 cron 下次执行时间异常: %d %v", next, err)
	}

	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.16.0.1", "169.254.169.254", "100.100.100.200", "::1"} {
		if !newSSRFClient(defaultTestBlockedNets(t)).ipBlocked(net.ParseIP(ip)) {
			t.Fatalf("危险 IP %s 未被拦截", ip)
		}
	}
	c := newSSRFClient(defaultTestBlockedNets(t))
	if c.ipBlocked(net.ParseIP("8.8.8.8")) || c.ipBlocked(net.ParseIP("140.82.114.4")) {
		t.Fatal("公网 IP 不应被拦截")
	}
	if err := validateTargetURL("http://example.com/x", false); err == nil {
		t.Fatal("未开 allow_http 时 http 应被拒绝")
	}
	if err := validateTargetURL("https://user:pass@example.com/x", false); err == nil {
		t.Fatal("userinfo URL 应被拒绝")
	}
}

func TestEngineEndToEndFlow(t *testing.T) {
	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var mu sync.Mutex
	version := "v1.0.0"
	rateLimitMode := false
	httpCalls := int32(0)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&httpCalls, 1)
		mu.Lock()
		ver, limited := version, rateLimitMode
		mu.Unlock()
		if limited {
			w.Header().Set("Retry-After", "20")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limit exceeded"}`))
			return
		}
		etag := `"etag-` + ver + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"tag_name": ver, "name": "Release " + ver, "html_url": "https://github.com/acme/widget/releases/tag/" + ver,
			"body": "release notes of " + ver,
		})
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	_ = u
	yml := fmt.Sprintf(`
version: 1
name: 测试 Releases
type: http
request:
  method: GET
  url: "%s/releases/latest"
  allow_http: true
  headers:
    Authorization: "Bearer {{ auth_token }}"
extract:
  version: { json: tag_name }
  release_name: { json: name }
  url: { json: html_url }
output:
  title: "widget 有新版本 {{ version }}"
  body: "{{ release_name }}"
  click_url: "{{ url }}"
compare:
  mode: semver
rate_group: { name: "TestGroup", per_minute: 120, per_hour: 1000, concurrency: 2 }
rate_limit:
  when:
    - status: [429]
  retry_after_header: Retry-After
  default_cooldown: 10m
`, srv.URL)

	src := &store.PullSource{Slug: "test_rel", Name: "测试 Releases", YAML: yml}
	if err := st.CreatePullSource(src); err != nil {
		t.Fatal(err)
	}
	rg := &store.PullRateGroup{Name: "TestGroup", PerMinute: 120, PerHour: 1000, Concurrency: 2}
	if err := st.CreatePullRateGroup(rg); err != nil {
		t.Fatal(err)
	}

	type pubRec struct {
		groups []int64
		title  string
		body   string
		idem   string
	}
	var pubs []pubRec
	eng := NewEngine(st, []*net.IPNet{}, func(groupIDs []int64, title, body, clickURL, tag string, priority int, idemKey string) error {
		pubs = append(pubs, pubRec{groups: groupIDs, title: title, body: body, idem: idemKey})
		return nil
	})

	mkTask := func(name string) *store.PullTask {
		tk := &store.PullTask{
			SourceID: src.ID, Name: name, ParamsJSON: "{}", Cron: "0 9 * * *", Timezone: "Asia/Shanghai",
			RateGroupID: rg.ID, GroupIDsJSON: "[2]", Enabled: true,
		}
		if err := st.CreatePullTask(tk); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	t1 := mkTask("t1")
	ctx := context.Background()

	// 1. 首次运行：记录基线不推送
	r1, err := eng.RunSavedTask(ctx, t1.ID, false)
	if err != nil || !r1.OK || r1.Result != "first_run" || r1.Pushed || len(pubs) != 0 {
		t.Fatalf("首次基线不符合预期: %+v err=%v pubs=%d", r1, err, len(pubs))
	}
	got1, _ := st.GetPullTask(t1.ID)
	if got1.LastVersion != "v1.0.0" || got1.NextRunAt <= time.Now().UnixMilli() {
		t.Fatalf("首跑后状态未落库: version=%q next=%d", got1.LastVersion, got1.NextRunAt)
	}

	// 2. 版本未变：带 ETag 返回 304，不推送
	r2, _ := eng.RunSavedTask(ctx, t1.ID, true)
	if r2.Result != "not_modified" || len(pubs) != 0 || r2.HTTPStatus != 304 {
		t.Fatalf("304 分支不符合预期: %+v", r2)
	}

	// 3. 发布新版本：推送一次并更新基线
	mu.Lock()
	version = "v1.1.0"
	mu.Unlock()
	r3, _ := eng.RunSavedTask(ctx, t1.ID, false)
	if r3.Result != "new_version" || !r3.Pushed || len(pubs) != 1 || pubs[0].title != "widget 有新版本 v1.1.0" {
		t.Fatalf("新版本推送不符合预期: %+v pubs=%+v", r3, pubs)
	}
	got1, _ = st.GetPullTask(t1.ID)
	if got1.LastVersion != "v1.1.0" {
		t.Fatalf("推送后版本未更新: %s", got1.LastVersion)
	}

	// 4. 命中 YAML 限流规则：进入分组冷却；同组另一任务随后被节流且不发 HTTP
	mu.Lock()
	rateLimitMode = true
	mu.Unlock()
	r4, _ := eng.RunSavedTask(ctx, t1.ID, true)
	if r4.Result != "rate_limited" {
		t.Fatalf("应命中限流冷却: %+v", r4)
	}
	gAfter, _ := st.GetPullRateGroup(rg.ID)
	if gAfter.CooldownUntil <= time.Now().UnixMilli() {
		t.Fatal("限流冷却截止时间未写入数据库")
	}
	before := atomic.LoadInt32(&httpCalls)
	t2 := mkTask("t2")
	r5, _ := eng.RunSavedTask(ctx, t2.ID, true)
	if r5.Result != "throttled" || atomic.LoadInt32(&httpCalls) != before {
		t.Fatalf("冷却期间同组任务应被节流且不发 HTTP: %+v calls=%d->%d", r5, before, atomic.LoadInt32(&httpCalls))
	}

	// 5. 清除冷却 + 测试推送：强制推一条且不改变正式版本基线
	_ = st.SetPullGroupCooldown(rg.ID, 0)
	eng.ClearGroupCooldown(rg.ID)
	mu.Lock()
	rateLimitMode = false
	mu.Unlock()
	rt := eng.TestSavedTask(ctx, got1, nil, nil, true)
	if rt.Result != "test_push" || !rt.Pushed || len(pubs) != 2 {
		t.Fatalf("测试推送失败: %+v", rt)
	}
	got1AfterTest, _ := st.GetPullTask(t1.ID)
	if got1AfterTest.LastVersion != "v1.1.0" {
		t.Fatalf("测试推送不应修改正式基线: %s", got1AfterTest.LastVersion)
	}

	// 6. 试运行 YAML 草稿：不落库、不推送，展示 would_push
	pv := eng.PreviewTemplate(ctx, yml, map[string]string{}, "", rg.ID, "v1.0.0")
	if !pv.OK || pv.Result != "preview" || !pv.WouldPush || len(pubs) != 2 {
		t.Fatalf("草稿试运行异常: %+v pubs=%d", pv, len(pubs))
	}
	runs, _ := st.ListPullRuns(t1.ID, 50)
	for _, run := range runs {
		if run.Result == "test_push" || run.Result == "preview" {
			t.Fatal("测试推送与试运行不应写入 pull_runs")
		}
	}
}

func TestBuiltinSeedAndPrivateSSRFBlock(t *testing.T) {
	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := NewEngine(st, defaultTestBlockedNets(t), nil)
	if err := eng.SeedBuiltins(); err != nil {
		t.Fatal(err)
	}
	if err := eng.SeedBuiltins(); err != nil {
		t.Fatal("SeedBuiltins 应可重复幂等执行:", err)
	}
	sources, _ := st.ListPullSources()
	if len(sources) != 2 {
		t.Fatalf("应只有 2 个内置源模板，实际 %d", len(sources))
	}

	// 本地 127.0.0.1 默认黑名单下即使模板开 allow_http 也必须被 SSRF 拦截
	eng2 := NewEngine(st, defaultTestBlockedNets(t), nil)
	pv := eng2.PreviewTemplate(context.Background(), `
version: 1
name: ssrf
request:
  url: "http://127.0.0.1:9/version"
  allow_http: true
extract:
  version: { json: v }
output: { title: "{{ version }}" }
`, map[string]string{}, "", 0, "")
	if pv.OK || !strings.Contains(pv.Message, "已拦截") {
		t.Fatalf("SSRF 未拦截 127.0.0.1: %+v", pv)
	}
}

func defaultTestBlockedNets(t *testing.T) []*net.IPNet {
	t.Helper()
	cfg := &config.Config{}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg.PullBlockedNets()
}

func TestMinimalTemplateAndYAMLBodyMap(t *testing.T) {
	// 只写 name 和 request.url 也应合法：extract 默认 tag_name、status 默认 200、title 自动生成
	minimal, err := ParseTemplate("name: 极简测试\nrequest:\n  url: https://example.com/latest\n")
	if err != nil {
		t.Fatalf("极简模板解析失败: %v", err)
	}
	if minimal.Match.Status[0] != 200 || minimal.Extract["version"].JSON != "tag_name" {
		t.Fatalf("默认值未生效: %+v", minimal)
	}
	if !strings.Contains(minimal.Output.Title, "极简测试") || minimal.Output.Priority != 3 {
		t.Fatalf("默认标题或优先级异常: %+v", minimal.Output)
	}
	if err := matchSpec(minimal, 500, []byte(`{"tag_name":"v1"}`)); err == nil {
		t.Fatal("未显式写 match.status 时应默认拒绝 500")
	}

	// request.body 写 YAML 字典自动转 JSON，参数渲染后仍为合法 JSON
	tpl, err := ParseTemplate(`
name: post测试
request:
  method: POST
  url: https://example.com/query
  body:
    project_id: 123
    enabled: true
    project: "{{ params.project }}"
    channel: "{{ params.channel | default('stable') }}"
    tags: ["a", "{{ params.tag }}"]
extract:
  version: { json: ver }
`)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := tpl.renderTemplate(string(tpl.Request.Body), map[string]string{"project": "demo", "tag": "t1"}, "", nil)
	if err != nil || !json.Valid([]byte(rendered)) {
		t.Fatalf("字典 body 渲染后不是合法 JSON: %s err=%v", rendered, err)
	}
	var decoded map[string]any
	_ = json.Unmarshal([]byte(rendered), &decoded)
	if decoded["project_id"] != float64(123) || decoded["enabled"] != true || decoded["project"] != "demo" || decoded["channel"] != "stable" {
		t.Fatalf("JSON body 字段值不符合预期: %#v", decoded)
	}
}
