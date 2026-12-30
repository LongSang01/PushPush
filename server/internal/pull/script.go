package pull

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
)

const (
	maxJSSourceBytes  = 2 << 20 // 单个 JS 文件最大 2MB（避免超大源码编译耗时与高内存峰值）
	defaultJSCacheSec = 3600
)

type cachedJS struct {
	code string
	at   time.Time
}

// jsCodeCache 按 URL 缓存联网下载的 JS 源码（内存缓存，重启后自动重新拉取）。
type jsCodeCache struct {
	mu    sync.Mutex
	items map[string]cachedJS
}

func newJSCodeCache() *jsCodeCache {
	return &jsCodeCache{items: map[string]cachedJS{}}
}

func (c *jsCodeCache) get(u string, ttl time.Duration) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[u]
	if !ok || ttl <= 0 || time.Since(it.at) > ttl {
		return it.code, false
	}
	return it.code, true
}

func (c *jsCodeCache) getStale(u string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[u]
	return it.code, ok
}

func (c *jsCodeCache) put(u, code string) {
	c.mu.Lock()
	// 防止恶意或异常大量不同 URL 撑爆内存：超过 512 个条目时清空重建
	if len(c.items) >= 512 {
		c.items = map[string]cachedJS{}
	}
	c.items[u] = cachedJS{code: code, at: time.Now()}
	c.mu.Unlock()
}

func (e *Engine) fetchJSCode(ctx context.Context, t *Template, params map[string]string, authToken, rawTplURL string) (string, string, error) {
	rawURL, err := t.renderTemplate(rawTplURL, params, authToken, nil)
	if err != nil {
		return "", "", err
	}
	rawURL = strings.TrimSpace(rawURL)
	allowHTTP := t.Script.AllowHTTP
	if err := validateTargetURL(rawURL, allowHTTP); err != nil {
		return "", "", err
	}
	cacheTTL := time.Duration(t.Script.CacheSeconds) * time.Second
	if cacheTTL <= 0 {
		cacheTTL = defaultJSCacheSec * time.Second
	}
	if code, ok := e.jsCache.get(rawURL, cacheTTL); ok {
		if err := verifyJSIntegrity(t, rawURL, code); err != nil {
			return "", "", err
		}
		return code, rawURL, nil
	}

	timeout := time.Duration(t.Script.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", defaultBrowserUA)
	req.Header.Set("Accept", "application/javascript, text/javascript, */*;q=0.5")

	hc := &http.Client{
		Transport: e.client.transport,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("JS 下载重定向超过 3 次上限")
			}
			if err := validateTargetURL(r.URL.String(), allowHTTP); err != nil {
				return fmt.Errorf("JS 下载重定向被拒绝: %w", err)
			}
			return nil
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		if stale, ok := e.jsCache.getStale(rawURL); ok && verifyJSIntegrity(t, rawURL, stale) == nil {
			return stale, rawURL, nil
		}
		return "", "", fmt.Errorf("下载 JS 失败: %w", sanitizeErr(err, authToken))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if stale, ok := e.jsCache.getStale(rawURL); ok && verifyJSIntegrity(t, rawURL, stale) == nil {
			return stale, rawURL, nil
		}
		return "", "", fmt.Errorf("下载 JS 返回 HTTP %d（%s）", resp.StatusCode, rawURL)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSSourceBytes+1))
	if err != nil {
		return "", "", fmt.Errorf("读取 JS 内容失败: %w", sanitizeErr(err, authToken))
	}
	if len(data) > maxJSSourceBytes {
		return "", "", fmt.Errorf("JS 文件超过 %d 字节上限（%s）", maxJSSourceBytes, rawURL)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return "", "", fmt.Errorf("JS 文件内容为空（%s）", rawURL)
	}
	code := string(data)
	if err := verifyJSIntegrity(t, rawURL, code); err != nil {
		return "", "", err
	}
	e.jsCache.put(rawURL, code)
	return code, rawURL, nil
}

func verifyJSIntegrity(t *Template, rawURL, code string) error {
	want := strings.ToLower(strings.TrimSpace(t.Script.Integrity[rawURL]))
	if want == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(code))
	got := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return fmt.Errorf("JS 完整性校验失败（SHA-256 与 script.integrity 不匹配），已拒绝执行: %s", rawURL)
	}
	return nil
}

const defaultBrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// runScript 加载联网 JS 库与业务脚本执行，返回与 HTTP 拉取一致的 fetchResult，
// 从而完整复用现有 match / extract / output / compare / 推送基线逻辑。
func (e *Engine) runScript(ctx context.Context, t *Template, params map[string]string, authToken string) (*fetchResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	vm := goja.New()
	// 限制 JS 调用栈深度（goja 默认 math.MaxInt32），防无限递归撑爆内存导致进程被 OOM 杀死
	vm.SetMaxCallStackSize(4096)
	// 浏览器风格全局别名，帮助 UMD 库定位全局对象；不定义 exports/module/define，
	// 让 UMD 库走浏览器全局分支挂载到 globalThis（如 CryptoJS、sm2、sm3）。
	_ = vm.Set("self", vm.GlobalObject())
	_ = vm.Set("window", vm.GlobalObject())

	// 提供标准 Web Crypto getRandomValues（底层用 Go 标准库 crypto/rand），供 JS 加密库安全取随机数
	_ = vm.Set("__pushpushRandHex", func(n int) (string, error) {
		if n <= 0 || n > 65536 {
			return "", errors.New("getRandomValues 长度非法")
		}
		b := make([]byte, n)
		if _, err := crand.Read(b); err != nil {
			return "", err
		}
		return hex.EncodeToString(b), nil
	})
	if _, err := vm.RunString(`
(function () {
    globalThis.crypto = {
        getRandomValues: function (arr) {
            var hex = __pushpushRandHex(arr.byteLength);
            var view = new Uint8Array(arr.buffer, arr.byteOffset, arr.byteLength);
            for (var i = 0; i < view.length; i++) {
                view[i] = parseInt(hex.substr(i * 2, 2), 16);
            }
            return arr;
        }
    };
})();
`); err != nil {
		return nil, fmt.Errorf("初始化 JS 运行环境失败: %w", err)
	}

	// 防止纯 JS 死循环或慢 HTTP 卡死：到达总预算后同时中断 JS 并取消底层 HTTP 请求上下文。
	// （goja Interrupt 只作用于 JS 指令循环，不能单独打断正在阻塞执行的 Go 原生函数）
	budget := time.Duration(t.Script.ExecTimeoutSeconds) * time.Second
	if budget < 5*time.Second {
		budget = 20 * time.Second
	}
	timer := time.AfterFunc(budget, func() {
		vm.Interrupt("脚本执行超过时间预算")
		cancel()
	})
	defer timer.Stop()

	// 每次运行使用独立 Cookie Jar，保证会话隔离且 cookie 在多次 http() 间自动传递
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}

	allowHTTP := t.Script.AllowHTTP || t.Request.AllowHTTP
	jsHTTP := func(opts map[string]interface{}) (map[string]interface{}, error) {
		return e.doBridgeHTTP(ctx, t, jar, allowHTTP, authToken, opts)
	}
	jsCookies := func(rawURL string) (map[string]string, error) {
		u, err := url.Parse(strings.TrimSpace(rawURL))
		if err != nil {
			return nil, err
		}
		out := map[string]string{}
		for _, c := range jar.Cookies(u) {
			out[c.Name] = c.Value
		}
		return out, nil
	}
	// sleep(ms) 供脚本模拟人类操作间隔，支持 ctx 取消且单次最长 10 秒
	jsSleep := func(ms int) {
		if ms <= 0 {
			return
		}
		if ms > 10000 {
			ms = 10000
		}
		t := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
		}
	}

	// 1. 按顺序联网下载并执行 JS 库（如 crypto-js、sm-crypto）
	for _, libTpl := range t.Script.Libs {
		code, libURL, err := e.fetchJSCode(ctx, t, params, authToken, libTpl)
		if err != nil {
			return nil, fmt.Errorf("JS 库加载失败: %w", err)
		}
		if _, err := vm.RunScript(libURL, code); err != nil {
			return nil, sanitizeErr(fmt.Errorf("JS 库执行失败（%s）: %w", libURL, err), authToken)
		}
	}

	// 2. 业务脚本：优先使用模板内联 script.code，未填写时从 script.url 联网下载
	var code, scriptURL string
	if strings.TrimSpace(t.Script.Code) != "" {
		code = t.Script.Code
		scriptURL = "inline:" + t.Name
	} else {
		code, scriptURL, err = e.fetchJSCode(ctx, t, params, authToken, t.Script.URL)
		if err != nil {
			return nil, fmt.Errorf("业务脚本加载失败: %w", err)
		}
	}
	wrapped := "(function(ctx, http, cookies, sleep) {\n\"use strict\";\nvar console = { log: function(){}, warn: function(){}, error: function(){} };\n" + code + "\n})"
	val, err := vm.RunScript(scriptURL, wrapped)
	if err != nil {
		return nil, sanitizeErr(fmt.Errorf("业务脚本语法错误（%s）: %w", scriptURL, err), authToken)
	}
	fn, ok := goja.AssertFunction(val)
	if !ok {
		return nil, errors.New("业务脚本包装失败")
	}

	ctxObj := map[string]interface{}{
		"params":     params,
		"auth_token": authToken,
		"authToken":  authToken,
		"http":       jsHTTP,
		"cookies":    jsCookies,
		"sleep":      jsSleep,
	}
	_ = vm.Set("ctx", vm.ToValue(ctxObj))
	_ = vm.Set("http", jsHTTP)
	_ = vm.Set("cookies", jsCookies)
	_ = vm.Set("sleep", jsSleep)

	ret, err := fn(goja.Undefined(), vm.ToValue(ctxObj), vm.ToValue(jsHTTP), vm.ToValue(jsCookies), vm.ToValue(jsSleep))
	if err != nil {
		var iErr *goja.InterruptedError
		if errors.As(err, &iErr) || ctx.Err() != nil {
			return nil, fmt.Errorf("JS 脚本执行超时或被取消（exec_timeout_seconds=%d）", t.Script.ExecTimeoutSeconds)
		}
		return nil, sanitizeErr(fmt.Errorf("JS 脚本运行报错: %w", err), authToken)
	}
	if ret == nil || goja.IsUndefined(ret) || goja.IsNull(ret) {
		return nil, errors.New("JS 脚本未返回结果（请 return 一个 JSON 对象或 {status, body}）")
	}

	return jsReturnToFetchResult(ret.Export())
}

func (e *Engine) doBridgeHTTP(ctx context.Context, t *Template, jar http.CookieJar, allowHTTP bool, authToken string, opts map[string]interface{}) (map[string]interface{}, error) {
	rawURL := strings.TrimSpace(toStr(opts["url"]))
	if rawURL == "" {
		return nil, errors.New("http() 缺少 url 参数")
	}
	reqAllowHTTP := allowHTTP || toBool(opts["allow_http"])
	if err := validateTargetURL(rawURL, reqAllowHTTP); err != nil {
		return nil, err
	}
	method := strings.ToUpper(strings.TrimSpace(toStr(opts["method"])))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodHead, http.MethodPatch, http.MethodDelete, http.MethodOptions:
	default:
		return nil, fmt.Errorf("http() 不支持的 method: %s", method)
	}

	var bodyReader io.Reader
	if b, exists := opts["body"]; exists && b != nil {
		switch bv := b.(type) {
		case string:
			if bv != "" && method != http.MethodGet && method != http.MethodHead {
				bodyReader = strings.NewReader(bv)
			}
		default:
			if method != http.MethodGet && method != http.MethodHead {
				jb, err := json.Marshal(bv)
				if err != nil {
					return nil, err
				}
				bodyReader = bytes.NewReader(jb)
			}
		}
	}

	timeoutSec := toInt(opts["timeout_seconds"], t.Script.TimeoutSeconds)
	if timeoutSec < 1 {
		timeoutSec = 15
	}
	if timeoutSec > 60 {
		timeoutSec = 60
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, rawURL, bodyReader)
	if err != nil {
		return nil, sanitizeErr(err, authToken)
	}
	req.Header.Set("User-Agent", defaultBrowserUA)
	if hMap, ok := opts["headers"].(map[string]interface{}); ok {
		for k, v := range hMap {
			k = strings.TrimSpace(k)
			if !hdrKeyRe.MatchString(k) {
				return nil, fmt.Errorf("http() 请求头名称不合法: %q", k)
			}
			vs := strings.TrimSpace(toStr(v))
			if strings.ContainsAny(vs, "\r\n") {
				return nil, errors.New("http() 请求头包含非法换行符")
			}
			req.Header.Set(k, vs)
		}
	}

	noRedirect := toBool(opts["no_redirect"])
	hc := &http.Client{
		Transport: e.client.transport,
		Jar:       jar,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if noRedirect {
				return http.ErrUseLastResponse
			}
			if len(via) >= 3 {
				return errors.New("重定向次数超过 3 次上限")
			}
			if err := validateTargetURL(r.URL.String(), reqAllowHTTP); err != nil {
				return fmt.Errorf("重定向目标被拒绝: %w", err)
			}
			if !sameOrigin(r.URL, via[0].URL) || !sameOrigin(r.URL, via[len(via)-1].URL) {
				for hk := range r.Header {
					lk := strings.ToLower(hk)
					if lk == "cookie" || lk == "proxy-authorization" || strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "password") {
						r.Header.Del(hk)
					}
				}
				r.Header.Del("Authorization")
			}
			return nil
		},
	}

	resp, err := hc.Do(req)
	if err != nil {
		return nil, sanitizeErr(err, authToken)
	}
	defer resp.Body.Close()
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", sanitizeErr(err, authToken))
	}
	if len(rawBody) > maxResponseBytes {
		return nil, fmt.Errorf("响应体超过 %d 字节上限", maxResponseBytes)
	}

	headers := map[string]string{}
	for k, vals := range resp.Header {
		headers[strings.ToLower(k)] = strings.Join(vals, ", ")
	}
	cookies := map[string]string{}
	for _, c := range jar.Cookies(req.URL) {
		cookies[c.Name] = c.Value
	}
	return map[string]interface{}{
		"status":  resp.StatusCode,
		"headers": headers,
		"body":    string(rawBody),
		"cookies": cookies,
	}, nil
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func jsReturnToFetchResult(raw interface{}) (*fetchResult, error) {
	status := http.StatusOK
	headers := make(http.Header)
	switch v := raw.(type) {
	case string:
		return &fetchResult{Status: status, Headers: headers, Body: []byte(v)}, nil
	case map[string]interface{}:
		if s, ok := v["status"]; ok {
			status = toInt(s, http.StatusOK)
		}
		if hm, ok := v["headers"].(map[string]interface{}); ok {
			for k, hv := range hm {
				headers.Set(k, toStr(hv))
			}
		}
		if b, exists := v["body"]; exists {
			switch bv := b.(type) {
			case string:
				return &fetchResult{Status: status, Headers: headers, Body: []byte(bv)}, nil
			default:
				bb, err := json.Marshal(bv)
				return &fetchResult{Status: status, Headers: headers, Body: bb}, err
			}
		}
		bb, err := json.Marshal(v)
		return &fetchResult{Status: status, Headers: headers, Body: bb}, err
	default:
		bb, err := json.Marshal(v)
		return &fetchResult{Status: status, Headers: headers, Body: bb}, err
	}
}

func toStr(v interface{}) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	case fmt.Stringer:
		return s.String()
	default:
		return fmt.Sprint(v)
	}
}

func toInt(v interface{}, def int) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case float32:
		return int(n)
	case string:
		var x int
		if _, err := fmt.Sscanf(strings.TrimSpace(n), "%d", &x); err == nil {
			return x
		}
	}
	return def
}

func toBool(v interface{}) bool {
	b, _ := v.(bool)
	return b
}
