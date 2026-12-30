package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"pushpush/internal/config"
	"pushpush/internal/pull"
)

const (
	defaultCron     = "0 9 * * *" // 与服务端 buildPullTaskFromBody 默认一致
	defaultTimezone = "Asia/Shanghai"
	maxTemplateSize = 2 << 20
)

// 与服务端 handlers_pull.go 的参数校验规则保持一致
var pullParamKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type RemoteConfig struct {
	URL            string `yaml:"url"`
	APIKey         string `yaml:"api_key"`
	APIKeyFile     string `yaml:"api_key_file"`
	APIKeyEnv      string `yaml:"api_key_env"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
	AllowHTTP      bool   `yaml:"allow_http"` // 仅用于本机/内网调试明文远端；默认强制 HTTPS
	CAFile         string `yaml:"ca_file"`    // 可选：额外信任的私有根 CA 证书 PEM
}

type TaskConfig struct {
	Name             string         `yaml:"name"`
	TemplateFile     string         `yaml:"template_file"`
	Template         string         `yaml:"template"`
	Cron             string         `yaml:"cron"`
	Timezone         string         `yaml:"timezone"`
	Enabled          *bool          `yaml:"enabled"`
	NotifyOnFirstRun bool           `yaml:"notify_on_first_run"`
	Params           map[string]any `yaml:"params"`
	AuthToken        string         `yaml:"auth_token"`
	AuthTokenFile    string         `yaml:"auth_token_file"`
	AuthTokenEnv     string         `yaml:"auth_token_env"`

	// 运行时解析出的有效值（不来自 YAML）
	resolvedYAML  string
	resolvedToken string
	resolvedParam map[string]string
}

func (t *TaskConfig) isEnabled() bool {
	return t.Enabled == nil || *t.Enabled
}

type Config struct {
	Remote              RemoteConfig `yaml:"remote"`
	SecretKey           string       `yaml:"secret_key"` // 可选：覆盖默认 AES 加密密钥（默认 PushPush@2026）
	DataDir             string       `yaml:"data_dir"`
	AllowPrivateTargets bool         `yaml:"allow_private_targets"`
	BlockedCIDRs        []string     `yaml:"blocked_cidrs"`
	Tasks               []TaskConfig `yaml:"tasks"`

	baseDir      string
	blockedNets  []*net.IPNet
	remoteAPIKey string
}

// LoadConfig 读取并完整校验拉取器配置（含外置模板解析、cron 校验、密钥文件/环境变量读取）。
// 所有相对路径（data_dir、template_file、*_file）均相对于配置文件所在目录解析。
func LoadConfig(path string) (*Config, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("解析配置路径失败: %w", err)
	}
	baseDir := filepath.Dir(absPath)
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件失败: %w", err)
	}
	if len(raw) > maxTemplateSize {
		return nil, errors.New("配置文件过大（上限 2MB）")
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("解析配置 YAML 失败（未知字段也会报错）: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("配置文件只能包含一个 YAML 文档")
	}
	cfg.baseDir = baseDir
	if strings.TrimSpace(cfg.SecretKey) == "" {
		cfg.SecretKey = DefaultSecretKey
	}

	// 远端校验
	cfg.Remote.URL = strings.TrimSpace(cfg.Remote.URL)
	u, err := url.Parse(cfg.Remote.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("remote.url 无效: %q", cfg.Remote.URL)
	}
	if u.User != nil {
		return nil, errors.New("remote.url 不允许包含 user:pass@ 用户信息")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("remote.url 不应包含 query 或 fragment，请只写到站点/子路径根（如 https://host:port/pushpush）")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && cfg.Remote.AllowHTTP) {
		return nil, errors.New("remote.url 必须使用 https（本机调试明文 HTTP 需显式设置 remote.allow_http: true）")
	}
	if cfg.Remote.TimeoutSeconds == 0 {
		cfg.Remote.TimeoutSeconds = 20
	}
	if cfg.Remote.TimeoutSeconds < 3 || cfg.Remote.TimeoutSeconds > 120 {
		return nil, errors.New("remote.timeout_seconds 范围为 3~120 秒")
	}
	cfg.Remote.CAFile = resolvePath(baseDir, cfg.Remote.CAFile)
	cfg.Remote.APIKeyFile = resolvePath(baseDir, cfg.Remote.APIKeyFile)
	cfg.remoteAPIKey, err = resolveSecret(cfg.Remote.APIKey, cfg.Remote.APIKeyFile, cfg.Remote.APIKeyEnv, "remote.api_key")
	if err != nil {
		return nil, err
	}
	cfg.remoteAPIKey, err = decryptSecretIfNeeded(cfg.remoteAPIKey, cfg.SecretKey)
	if err != nil {
		return nil, fmt.Errorf("remote.api_key 解密失败: %w", err)
	}
	if cfg.remoteAPIKey == "" {
		return nil, errors.New("缺少远端推送凭据：请配置 remote.api_key、remote.api_key_file 或 remote.api_key_env")
	}

	// 本地状态目录与 SSRF 策略
	if strings.TrimSpace(cfg.DataDir) == "" {
		cfg.DataDir = "./data"
	}
	cfg.DataDir = resolvePath(baseDir, cfg.DataDir)
	if cfg.BlockedCIDRs == nil {
		cfg.BlockedCIDRs = config.DefaultPullBlockedCIDRs
	}
	if cfg.AllowPrivateTargets {
		cfg.blockedNets = nil
	} else {
		cfg.blockedNets, err = parseIPNets(cfg.BlockedCIDRs)
		if err != nil {
			return nil, fmt.Errorf("blocked_cidrs 无效: %w", err)
		}
	}

	// 任务校验
	if len(cfg.Tasks) == 0 {
		return nil, errors.New("tasks 不能为空：至少配置一个订阅任务")
	}
	seenNames := map[string]bool{}
	for i := range cfg.Tasks {
		t := &cfg.Tasks[i]
		t.Name = strings.TrimSpace(t.Name)
		if t.Name == "" {
			return nil, fmt.Errorf("第 %d 个任务缺少 name", i+1)
		}
		if utf8.RuneCountInString(t.Name) > 64 || len(t.Name) > 200 {
			return nil, fmt.Errorf("任务名称过长（最多 64 字符）: %q", t.Name)
		}
		if seenNames[t.Name] {
			return nil, fmt.Errorf("任务名称重复: %q（任务名需唯一，且作为幂等键的一部分，请勿随意改名）", t.Name)
		}
		seenNames[t.Name] = true

		hasFile := strings.TrimSpace(t.TemplateFile) != ""
		hasInline := strings.TrimSpace(t.Template) != ""
		if hasFile == hasInline {
			return nil, fmt.Errorf("任务 %q：template_file 与 template 必须且只能填写一个", t.Name)
		}
		if hasFile {
			t.TemplateFile = resolvePath(baseDir, t.TemplateFile)
			data, err := os.ReadFile(t.TemplateFile)
			if err != nil {
				return nil, fmt.Errorf("任务 %q 读取模板文件失败: %w", t.Name, err)
			}
			if len(data) > maxTemplateSize {
				return nil, fmt.Errorf("任务 %q 模板文件超过 2MB", t.Name)
			}
			t.resolvedYAML = string(data)
		} else {
			t.resolvedYAML = t.Template
		}
		if _, err := pull.ParseTemplate(t.resolvedYAML); err != nil {
			return nil, fmt.Errorf("任务 %q 模板校验失败: %w", t.Name, err)
		}

		t.Cron = strings.Join(strings.Fields(t.Cron), " ")
		if t.Cron == "" {
			t.Cron = defaultCron
		}
		if strings.TrimSpace(t.Timezone) == "" {
			t.Timezone = defaultTimezone
		}
		if _, err := pull.NextRunMillis(t.Cron, t.Timezone); err != nil {
			return nil, fmt.Errorf("任务 %q 调度无效: %w", t.Name, err)
		}

		t.resolvedParam = map[string]string{}
		for k, v := range t.Params {
			switch v.(type) {
			case map[string]any, []any:
				return nil, fmt.Errorf("任务 %q 参数 params.%s 仅支持字符串/数字/布尔标量", t.Name, k)
			}
		}
		_, strParams, err := pull.ParamsFromAny(t.Params)
		if err != nil {
			return nil, fmt.Errorf("任务 %q 参数无效: %w", t.Name, err)
		}
		if len(strParams) > 32 {
			return nil, fmt.Errorf("任务 %q：模板参数数量不能超过 32 个", t.Name)
		}
		for k, v := range strParams {
			if !pullParamKeyRe.MatchString(k) {
				return nil, fmt.Errorf("任务 %q 参数名 %q 不合法（仅限字母、数字、下划线）", t.Name, k)
			}
			if len(v) > 2048 {
				return nil, fmt.Errorf("任务 %q 参数 %s 的值过长（上限 2048 字节）", t.Name, k)
			}
		}
		t.resolvedParam = strParams

		t.AuthTokenFile = resolvePath(baseDir, t.AuthTokenFile)
		t.resolvedToken, err = resolveSecret(t.AuthToken, t.AuthTokenFile, t.AuthTokenEnv, "任务 "+t.Name+" 的 auth_token")
		if err != nil {
			return nil, err
		}
		t.resolvedToken, err = decryptSecretIfNeeded(t.resolvedToken, cfg.SecretKey)
		if err != nil {
			return nil, fmt.Errorf("任务 %q 的 auth_token 解密失败: %w", t.Name, err)
		}
		if len(t.resolvedToken) > 512 {
			return nil, fmt.Errorf("任务 %q 的 auth_token 长度不能超过 512 字符", t.Name)
		}
	}
	return &cfg, nil
}

func (c *Config) BlockedNets() []*net.IPNet { return c.blockedNets }

func resolvePath(baseDir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(baseDir, p)
}

func resolveSecret(inline, file, envName, label string) (string, error) {
	n := 0
	if strings.TrimSpace(inline) != "" {
		n++
	}
	if strings.TrimSpace(file) != "" {
		n++
	}
	if strings.TrimSpace(envName) != "" {
		n++
	}
	if n > 1 {
		return "", fmt.Errorf("%s：内联值、*_file、*_env 三种方式只能选一种", label)
	}
	switch {
	case strings.TrimSpace(file) != "":
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("%s 读取密钥文件失败: %w", label, err)
		}
		s := strings.TrimSpace(string(data))
		if s == "" || len(s) > 64<<10 {
			return "", fmt.Errorf("%s 密钥文件为空或超过 64KB", label)
		}
		if fi, err := os.Stat(file); err == nil && fi.Mode().Perm()&0o077 != 0 {
			fmt.Fprintf(os.Stderr, "[push-puller] 警告：密钥文件 %s 权限为 %o，建议执行 chmod 600 %s\n", file, fi.Mode().Perm(), file)
		}
		return s, nil
	case strings.TrimSpace(envName) != "":
		s := strings.TrimSpace(os.Getenv(envName))
		if s == "" {
			return "", fmt.Errorf("%s 环境变量 %s 未设置或为空", label, envName)
		}
		return s, nil
	default:
		return strings.TrimSpace(inline), nil
	}
}

func parseIPNets(entries []string) ([]*net.IPNet, error) {
	out := make([]*net.IPNet, 0, len(entries))
	for _, entry := range entries {
		e := strings.TrimSpace(entry)
		if e == "" {
			continue
		}
		if !strings.Contains(e, "/") {
			ip := net.ParseIP(e)
			if ip == nil {
				return nil, fmt.Errorf("无效的 IP: %s", e)
			}
			if ip.To4() != nil {
				e += "/32"
			} else {
				e += "/128"
			}
		}
		_, n, err := net.ParseCIDR(e)
		if err != nil {
			return nil, fmt.Errorf("无效的网段 %s: %w", e, err)
		}
		out = append(out, n)
	}
	return out, nil
}
