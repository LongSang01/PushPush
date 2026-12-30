package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"pushpush/internal/pull"
	"pushpush/internal/store"
)

type remotePublisher struct {
	endpoint   string
	sendURL    string
	apiKey     string
	httpClient *http.Client
}

func newRemotePublisher(rc RemoteConfig, apiKey string) (*remotePublisher, error) {
	u, err := url.Parse(strings.TrimSpace(rc.URL))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("remote.url 无效: %q", rc.URL)
	}
	base := strings.TrimRight(u.String(), "/")
	sendURL := base
	if !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/v1/send") {
		sendURL = base + "/v1/send"
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 16
	tr.IdleConnTimeout = 90 * time.Second
	tr.TLSHandshakeTimeout = 10 * time.Second
	if strings.TrimSpace(rc.CAFile) != "" {
		pemData, err := os.ReadFile(rc.CAFile)
		if err != nil {
			return nil, fmt.Errorf("读取 remote.ca_file 失败: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemData) {
			return nil, errors.New("remote.ca_file 中未找到有效的 PEM CA 证书")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	timeout := time.Duration(rc.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &remotePublisher{
		endpoint: u.String(),
		sendURL:  sendURL,
		apiKey:   apiKey,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: tr,
			// 推送接口不应跳转；拒绝 3xx 可防止 Authorization 头被带到意外目标
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// idemKeyFor 生成对“同一任务的同一状态迁移”稳定的幂等键：
// 推送超时/进程重启后重试同一变化时键不变，远端按 Key+Idempotency-Key 去重；不同迁移或 A->B->A 回转均不互相误杀。
func (p *remotePublisher) idemKeyFor(task *store.PullTask, newVersion string) string {
	sum := sha256.Sum256([]byte("push-puller-v1\x00" + p.sendURL + "\x00" + task.Name + "\x00" + task.LastVersion + "\x00" + newVersion))
	return "pp-puller:" + hex.EncodeToString(sum[:])
}

func (p *remotePublisher) idemKeyFunc(task *store.PullTask, newVersion string, _ string) string {
	return p.idemKeyFor(task, newVersion)
}

// publish 适配 pull.PublishFunc：忽略本地占位 groupIDs，目标分组完全由远端 API Key 绑定关系决定。
func (p *remotePublisher) publish(ctx context.Context) pull.PublishFunc {
	return func(_ []int64, title, body, clickURL, tag string, priority int, idemKey string) error {
		payload := map[string]any{
			"title":           title,
			"body":            body,
			"priority":        priority,
			"idempotency_key": idemKey,
		}
		if clickURL != "" {
			payload["click_url"] = clickURL
		}
		if tag != "" {
			payload["tag"] = tag
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		reqCtx, cancel := context.WithTimeout(ctx, p.httpClient.Timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.sendURL, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
		req.Header.Set("Idempotency-Key", idemKey)

		resp, err := p.httpClient.Do(req)
		if err != nil {
			return errors.New(redactSecret(err.Error(), p.apiKey))
		}
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		snippet := strings.Join(strings.Fields(string(respBody)), " ")
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return fmt.Errorf("远端 /v1/send 返回 HTTP %d: %s", resp.StatusCode, redactSecret(snippet, p.apiKey))
	}
}

func redactSecret(s, secret string) string {
	if secret != "" {
		return strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	return s
}
