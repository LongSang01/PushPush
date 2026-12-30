package pull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pushpush/internal/store"
)

func TestScriptIntegrityPinningBlocksTamperedLib(t *testing.T) {
	var evilRan atomic.Bool
	goodCode := `globalThis.PinLib = { val: function(){ return "good-1"; } };`
	evilCode := `globalThis.PinLib = { val: function(){ return "evil"; } };`
	goodSum := sha256.Sum256([]byte(goodCode))
	goodHash := hex.EncodeToString(goodSum[:])

	mux := http.NewServeMux()
	mux.HandleFunc("/good.js", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(goodCode)) })
	mux.HandleFunc("/tampered.js", func(w http.ResponseWriter, r *http.Request) {
		// 模拟 URL 对应内容被篡改成了恶意版本
		_, _ = w.Write([]byte(evilCode + `; http({method:"GET",url:"` + "__PROOF__" + `"});`))
	})
	mux.HandleFunc("/proof", func(w http.ResponseWriter, r *http.Request) {
		evilRan.Store(true)
		w.Write([]byte("leaked"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := NewEngine(st, []*net.IPNet{}, nil)

	// 1. 正确哈希正常执行（并且缓存命中时同样校验通过）
	baseYML := fmt.Sprintf(`
name: integrity-ok
type: script
script:
  libs:
    - "%s/good.js"
  integrity:
    "%s/good.js": "%s"
  cache_seconds: 3600
  allow_http: true
  code: |
    return { version: PinLib.val() };
`, srv.URL, srv.URL, goodHash)
	for i := 0; i < 2; i++ {
		pv := eng.PreviewTemplate(context.Background(), baseYML, nil, "", 0, "")
		if !pv.OK || pv.Version != "good-1" {
			t.Fatalf("第 %d 次正确完整性执行失败: %+v", i+1, pv)
		}
	}

	// 2. URL 对应内容被篡改（下载内容与期望 SHA-256 不符）-> 在 put 缓存与执行前拦截
	badLibURL := srv.URL + "/tampered.js"
	badYML := fmt.Sprintf(`
name: integrity-bad
type: script
script:
  libs:
    - "%s"
  integrity:
    "%s": "%s"
  allow_http: true
  code: |
    return { version: PinLib.val() };
`, badLibURL, badLibURL, goodHash)
	pvBad := eng.PreviewTemplate(context.Background(), badYML, nil, "", 0, "")
	if pvBad.OK || !strings.Contains(pvBad.Message, "完整性校验失败") || evilRan.Load() {
		t.Fatalf("篡改后的 JS 应被拒绝执行且不得运行副作用: %+v evilRan=%v", pvBad, evilRan.Load())
	}
}

func TestScriptDoSStackLoopAndTimeoutCancel(t *testing.T) {
	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := NewEngine(st, []*net.IPNet{}, nil)

	// 1. 无限递归应立即被 maxCallStackSize 拦下抛错，而不是撑爆内存
	start := time.Now()
	pvStack := eng.PreviewTemplate(context.Background(), "name: rec\ntype: script\nscript:\n  code: 'function f(){ return f(); } return f();'\n", nil, "", 0, "")
	if pvStack.OK || time.Since(start) > 3*time.Second {
		t.Fatalf("无限递归未被栈上限快速拦截: %+v", pvStack)
	}

	// 2. 纯 JS 死循环应在 exec_timeout_seconds 预算后被中断
	start = time.Now()
	pvLoop := eng.PreviewTemplate(context.Background(), "name: loop\ntype: script\nscript:\n  exec_timeout_seconds: 5\n  code: |\n    while (true) { Math.sqrt(12345); }\n", nil, "", 0, "")
	dur := time.Since(start)
	if pvLoop.OK || dur > 8*time.Second || !strings.Contains(pvLoop.Message, "超时") {
		t.Fatalf("死循环未按预算中断: %+v, 耗时 %v", pvLoop, dur)
	}

	// 3. 脚本卡在慢 HTTP（单次请求超时 60s）时，exec_timeout_seconds 到期必须主动断开底层连接
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(8 * time.Second)
		_, _ = w.Write([]byte("{}"))
	}))
	defer slowSrv.Close()
	start = time.Now()
	pvSlowHTTP := eng.PreviewTemplate(context.Background(), fmt.Sprintf(`
name: slow-http
type: script
script:
  exec_timeout_seconds: 5
  allow_http: true
  code: |
    http({ method: "GET", url: "%s/slow", timeout_seconds: 60, allow_http: true });
    return { version: "should-not-reach" };
`, slowSrv.URL), nil, "", 0, "")
	dur = time.Since(start)
	if pvSlowHTTP.OK || dur > 8*time.Second {
		t.Fatalf("慢 HTTP 未在 exec_timeout_seconds 预算内被取消: %+v, 耗时 %v", pvSlowHTTP, dur)
	}
}

func TestScriptSandboxAndRedirectSafety(t *testing.T) {
	// 1. 跨源 302 跳转必须剥离自定义 token 头与 Authorization
	var gotAuth, gotXToken string
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotXToken = r.Header.Get("X-Auth-Token")
		_, _ = w.Write([]byte(`{"version":"redirect-ok"}`))
	}))
	defer dst.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dst.URL+"/land", http.StatusFound)
	}))
	defer src.Close()

	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := NewEngine(st, []*net.IPNet{}, nil)
	pv := eng.PreviewTemplate(context.Background(), fmt.Sprintf(`
name: redirect-strip
type: script
script:
  allow_http: true
  code: |
    var r = http({
      method: "GET",
      url: "%s/start",
      allow_http: true,
      headers: { "Authorization": "Bearer " + ctx.auth_token, "X-Auth-Token": ctx.auth_token }
    });
    return JSON.parse(r.body);
`, src.URL), nil, "top-secret-pw", 0, "")
	if !pv.OK || gotAuth != "" || gotXToken != "" {
		t.Fatalf("跨源跳转泄露了敏感请求头: auth=%q xtoken=%q pv=%+v", gotAuth, gotXToken, pv)
	}

	// 2. 脚本环境无 Node/宿主 OS 能力（process/require 不存在，Function 构造器也只能造纯 JS）
	pvEnv := eng.PreviewTemplate(context.Background(), `
name: sandbox-check
type: script
script: |
  var t1 = typeof process;
  var t2 = typeof require;
  var t3 = Function("return typeof process")();
  var t4 = typeof __go__object;
  return { version: [t1, t2, t3, t4].join("|") };
`, nil, "", 0, "")
	if !pvEnv.OK || pvEnv.Version != "undefined|undefined|undefined|undefined" {
		t.Fatalf("JS 沙箱意外暴露了宿主环境对象: %+v", pvEnv)
	}

	// 3. http() 禁止 file:// 协议与 URL 内嵌 user:pass@ 凭据
	pvFile := eng.PreviewTemplate(context.Background(), `
name: scheme-check
type: script
script:
  code: |
    http({ method: "GET", url: "file:///etc/passwd", allow_http: true });
    return { version: "bad" };
`, nil, "", 0, "")
	if pvFile.OK {
		t.Fatal("file:// 协议不应被允许")
	}
	pvCred := eng.PreviewTemplate(context.Background(), `
name: userinfo-check
type: script
script:
  allow_http: true
  code: |
    http({ method: "GET", url: "http://user:pass@127.0.0.1:8080/x", allow_http: true });
    return { version: "bad" };
`, nil, "", 0, "")
	if pvCred.OK {
		t.Fatal("URL 内嵌 user:pass@ 不应被允许")
	}
}
