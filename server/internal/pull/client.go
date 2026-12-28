package pull

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxResponseBytes = 1 << 20 // 1 MB 响应体硬上限

type ssrfClient struct {
	blockedNets []*net.IPNet
	transport   *http.Transport
}

func newSSRFClient(blockedNets []*net.IPNet) *ssrfClient {
	c := &ssrfClient{blockedNets: blockedNets}
	c.transport = &http.Transport{
		Proxy: nil, // 直连，不使用环境代理
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return c.dialChecked(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	return c
}

func (c *ssrfClient) close() {
	c.transport.CloseIdleConnections()
}

func (c *ssrfClient) dialChecked(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := resolveIPs(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("解析域名失败: %w", err)
	}
	if len(ips) == 0 {
		return nil, errors.New("域名未解析到可用 IP")
	}
	// 取解析结果中第一个不在黑名单内的 IP 直连
	var chosen net.IP
	for _, ip := range ips {
		if c.ipAllowed(ip) {
			chosen = ip
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("出于安全考虑已拦截目标地址（%s 解析到的 IP 命中 SSRF 黑名单 pull_blocked_cidrs）；如需调整请在 config.yml 修改 pull_blocked_cidrs，或设置 pull_allow_private_targets: true", host)
	}
	d := net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
	return d.DialContext(ctx, network, net.JoinHostPort(chosen.String(), port))
}

func resolveIPs(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	var r net.Resolver
	return r.LookupIP(ctx, "ip", host)
}

func (c *ssrfClient) ipBlocked(ip net.IP) bool {
	if ip == nil {
		return true
	}
	for _, n := range c.blockedNets {
		if n != nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

func (c *ssrfClient) ipAllowed(ip net.IP) bool {
	return !c.ipBlocked(ip)
}

func validateTargetURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("生成的请求 URL 不合法: " + raw)
	}
	if u.User != nil {
		return errors.New("URL 不允许包含 user:pass@ 用户信息")
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return fmt.Errorf("仅允许 https:// 请求（当前 %s）；调试普通 HTTP 接口需在模板中显式设置 request.allow_http: true", u.Scheme)
	}
	return nil
}

type fetchResult struct {
	Status     int
	Headers    http.Header
	Body       []byte
	DurationMS int64
}

func (c *ssrfClient) fetch(ctx context.Context, t *Template, params map[string]string, authToken, etag, lastMod string) (*fetchResult, error) {
	rawURL, err := t.renderTemplate(t.Request.URL, params, authToken, nil)
	if err != nil {
		return nil, err
	}
	rawURL = strings.TrimSpace(rawURL)
	if err := validateTargetURL(rawURL, t.Request.AllowHTTP); err != nil {
		return nil, err
	}

	var bodyReader io.Reader
	if strings.TrimSpace(string(t.Request.Body)) != "" && t.Request.Method != "GET" && t.Request.Method != "HEAD" {
		b, err := t.renderTemplate(string(t.Request.Body), params, authToken, nil)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader([]byte(b))
	}

	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(t.Request.TimeoutSeconds)*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, t.Request.Method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	for k, v := range t.Request.Headers {
		hv, err := t.renderTemplate(v, params, authToken, nil)
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(hv)
		// 未填 auth_token 时 "Bearer " 或空值 header 不发送，避免无意义的认证头或触发对端 400
		if trimmed == "" || (authToken == "" && strings.EqualFold(trimmed, "Bearer")) {
			continue
		}
		if strings.ContainsAny(k, "\r\n") || strings.ContainsAny(hv, "\r\n") {
			return nil, errors.New("请求头包含非法换行符")
		}
		req.Header.Set(strings.TrimSpace(k), trimmed)
	}
	if etag != "" && req.Header.Get("If-None-Match") == "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastMod != "" && req.Header.Get("If-Modified-Since") == "" {
		req.Header.Set("If-Modified-Since", lastMod)
	}

	sensitiveHeaders := map[string]bool{
		"Authorization":       true,
		"Cookie":              true,
		"Proxy-Authorization": true,
		"Private-Token":       true,
	}
	for k, v := range t.Request.Headers {
		if strings.Contains(v, "auth_token") {
			sensitiveHeaders[http.CanonicalHeaderKey(strings.TrimSpace(k))] = true
		}
	}
	originOf := func(u *url.URL) string {
		h := strings.ToLower(u.Host)
		if (u.Scheme == "https" && strings.HasSuffix(h, ":443")) || (u.Scheme == "http" && strings.HasSuffix(h, ":80")) {
			h = h[:strings.LastIndexByte(h, ':')]
		}
		return u.Scheme + "://" + h
	}

	httpClient := &http.Client{
		Transport: c.transport,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if t.Request.NoRedirect {
				return http.ErrUseLastResponse
			}
			if len(via) >= 3 {
				return errors.New("重定向次数超过 3 次上限")
			}
			if err := validateTargetURL(r.URL.String(), t.Request.AllowHTTP); err != nil {
				return fmt.Errorf("重定向目标被拒绝: %w", err)
			}
			if originOf(r.URL) != originOf(via[0].URL) {
				for hk := range sensitiveHeaders {
					r.Header.Del(hk)
				}
			}
			return nil
		},
	}

	start := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, sanitizeErr(err, authToken)
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取响应体失败: %w", sanitizeErr(err, authToken))
	}
	if len(rawBody) > maxResponseBytes {
		return nil, fmt.Errorf("响应体超过 %d 字节上限，已丢弃", maxResponseBytes)
	}
	return &fetchResult{
		Status:     resp.StatusCode,
		Headers:    resp.Header,
		Body:       rawBody,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

func sanitizeErr(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "***")
		}
	}
	return errors.New(msg)
}
