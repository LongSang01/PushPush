package pull

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"pushpush/internal/store"
)

func TestScriptTemplateParseAndValidate(t *testing.T) {
	if _, err := ParseTemplate("name: bad\ntype: script\nrequest:\n  url: https://example.com\nunknown_field: 1\n"); err == nil {
		t.Fatal("未知字段仍应被拒绝")
	}
	if _, err := ParseTemplate("name: no-script-url\ntype: script\n"); err == nil {
		t.Fatal("script 类型缺 script.code 与 script.url 应报错")
	}
	if _, err := ParseTemplate("name: bad-sub\ntype: script\nscript:\n  code: 'return 1'\n  typo_key: 1\n"); err == nil {
		t.Fatal("script 下的未知字段应报错")
	}
	shortTpl, err := ParseTemplate("name: short\ntype: script\nscript: |\n  return { version: \"ok-1\" };\n")
	if err != nil || shortTpl.Script.Code != "return { version: \"ok-1\" };\n" {
		t.Fatalf("script: | 简写解析失败: %+v, %v", shortTpl, err)
	}
	tpl, err := ParseTemplate(`name: ok-script
type: script
script:
  url: https://example.com/a.js
  libs:
    - https://example.com/lib.js
`)
	if err != nil {
		t.Fatalf("合法 script 模板解析失败: %v", err)
	}
	if tpl.Extract["version"].JSON != "version" || tpl.Script.CacheSeconds != 3600 || tpl.Script.TimeoutSeconds != 15 {
		t.Fatalf("script 默认值不符合预期: %+v", tpl)
	}
	if _, err := ParseTemplate("name: v\ntype: script\nscript:\n  url: https://example.com/{{ params.ver }}/a.js\n"); err != nil {
		t.Fatalf("script.url 使用 params 变量应合法: %v", err)
	}
}

func TestScriptModeRemoteJSAndEngineFlow(t *testing.T) {
	var libHits, scriptHits atomic.Int32
	libBody := `!function(r,n){"object"==typeof exports?module.exports=n():r.DemoCrypto=n()}("undefined"!=typeof self?self:this,function(){return{tag:function(s){return "lib-"+s;}}});`
	bizBody := `
http({ method: "GET", url: ctx.params.base + "/seed", allow_http: true });
var r = http({
  method: "POST",
  url: ctx.params.base + "/api/data",
  allow_http: true,
  headers: { "Content-Type": "application/x-www-form-urlencoded", "X-Token": ctx.auth_token },
  body: "hello=" + encodeURIComponent(ctx.params.name || "world")
});
if (r.status !== 200) { throw new Error("后端接口返回 " + r.status); }
var j = JSON.parse(r.body);
return { version: DemoCrypto.tag(j.ver), item: j.item, echo: j.echo };
`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lib.js":
			libHits.Add(1)
			_, _ = io.WriteString(w, libBody)
		case "/biz.js":
			scriptHits.Add(1)
			_, _ = io.WriteString(w, bizBody)
		case "/seed":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc123", Path: "/"})
			_, _ = io.WriteString(w, "ok")
		case "/api/data":
			if !strings.Contains(r.Header.Get("Cookie"), "sid=abc123") {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "no cookie")
				return
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.NewEncoder(w).Encode(map[string]string{"ver": "1.0.0", "item": "第一篇文章", "echo": string(b)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	pushes := 0
	eng := NewEngine(st, []*net.IPNet{}, func(g []int64, title, body, clickURL, tag string, pri int, idem string) error {
		pushes++
		return nil
	})

	yml := fmt.Sprintf(`
version: 1
name: 测试脚本源
type: script
script:
  url: "%s/biz.js"
  libs:
    - "%s/lib.js"
  allow_http: true
  cache_seconds: 3600
extract:
  version: { json: version }
  item: { json: item }
output:
  title: "新版 {{ version }}"
  body: "{{ item }}"
`, srv.URL, srv.URL)

	src := &store.PullSource{Slug: "custom-test-script", Name: "测试脚本源", YAML: yml}
	if err := st.CreatePullSource(src); err != nil {
		t.Fatal(err)
	}
	grp, err := st.EnsurePullRateGroup("脚本测试分组", 60, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	paramsJSON, _, _ := paramsMapToJSON(map[string]any{"base": srv.URL, "name": "bob"})
	task := &store.PullTask{
		SourceID: src.ID, Name: "脚本任务", ParamsJSON: paramsJSON, AuthToken: "secret-pw-123",
		Cron: "*/10 * * * *", Timezone: "UTC", RateGroupID: grp.ID, GroupIDsJSON: "[1]",
	}
	if err := st.CreatePullTask(task); err != nil {
		t.Fatal(err)
	}

	// 1. 首次运行只建基线，不推送
	r1, err := eng.RunSavedTask(context.Background(), task.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if !r1.OK || r1.Version != "lib-1.0.0" || r1.Fields["item"] != "第一篇文章" || r1.Pushed {
		t.Fatalf("首次脚本运行不符合预期: %+v", r1)
	}
	if pushes != 0 {
		t.Fatal("首次不应推送")
	}

	// 2. 第二次版本未变 -> unchanged，不重复下载 JS
	r2, err := eng.RunSavedTask(context.Background(), task.ID, false)
	if err != nil || r2.Result != "unchanged" {
		t.Fatalf("第二次应为 unchanged: %+v, %v", r2, err)
	}
	if libHits.Load() != 1 || scriptHits.Load() != 1 {
		t.Fatalf("JS 缓存应生效，libHits=%d scriptHits=%d", libHits.Load(), scriptHits.Load())
	}

	// 3. 模拟密码错误触发后端报错回显密码，确认日志与 Message 已脱敏
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `throw new Error("auth failed for password: " + ctx.auth_token);`)
	}))
	defer failSrv.Close()
	pvFail := eng.PreviewTemplate(context.Background(), fmt.Sprintf(`
name: 脱敏测试
type: script
script:
  url: "%s/fail.js"
  allow_http: true
`, failSrv.URL), nil, "secret-pw-123", grp.ID, "")
	if pvFail.OK || strings.Contains(pvFail.Message, "secret-pw-123") || !strings.Contains(pvFail.Message, "***") {
		t.Fatalf("密码未脱敏: %+v", pvFail)
	}

	// 4. 未开 script.allow_http 时明文 HTTP 下载 JS 必须被拒绝
	pvHTTP := eng.PreviewTemplate(context.Background(), fmt.Sprintf(`
name: 禁http测试
type: script
script:
  url: "%s/biz.js"
`, srv.URL), nil, "", grp.ID, "")
	if pvHTTP.OK {
		t.Fatal("未开 allow_http 不应允许 http 下载 JS")
	}
}

func TestScriptInlineCodePrecedence(t *testing.T) {
	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// script.url 指向不可达地址但提供了内联 code：必须直接运行内联 code，绝不请求 script.url
	eng := NewEngine(st, []*net.IPNet{}, nil)
	pv := eng.PreviewTemplate(context.Background(), `
name: inline-priority
type: script
script:
  url: "http://127.0.0.1:1/should-not-fetch.js"
  code: |
    if (!ctx.params) throw new Error("params missing");
    return { version: "v-inline", hello: ctx.params.who || "default" };
extract:
  version: { json: version }
  hello: { json: hello }
output:
  title: "{{ version }} {{ hello }}"
`, map[string]string{"who": "nihao"}, "tok", 0, "")
	if !pv.OK || pv.Version != "v-inline" || pv.Title != "v-inline nihao" {
		t.Fatalf("内联 code 优先执行失败: %+v", pv)
	}

	// script: | 简写同样可执行，并验证 sleep 桥接
	pv2 := eng.PreviewTemplate(context.Background(), "name: short-run\ntype: script\nscript: |\n  sleep(30);\n  return { version: 'short-ok' };\n", nil, "", 0, "")
	if !pv2.OK || pv2.Version != "short-ok" || pv2.DurationMS < 25 {
		t.Fatalf("script: | 简写或 sleep 执行异常: %+v", pv2)
	}
}
