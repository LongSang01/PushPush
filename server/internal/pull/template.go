package pull

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

type RequestSpec struct {
	Method         string            `yaml:"method"`
	URL            string            `yaml:"url"`
	Headers        map[string]string `yaml:"headers"`
	Body           BodySpec          `yaml:"body"`
	TimeoutSeconds int               `yaml:"timeout_seconds"`
	AllowHTTP      bool              `yaml:"allow_http"`
	NoRedirect     bool              `yaml:"no_redirect"`
}

// BodySpec 支持直接写 YAML 字符串（原样作为请求体），或写 YAML 字典/数组（自动序列化为 JSON 对象/数组）。
type BodySpec string

func (b *BodySpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		*b = BodySpec(value.Value)
		return nil
	}
	v, err := yamlNodeToAny(value)
	if err != nil {
		return fmt.Errorf("request.body 解析失败: %w", err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("request.body 转 JSON 失败: %w", err)
	}
	*b = BodySpec(data)
	return nil
}

func yamlNodeToAny(n *yaml.Node) (any, error) {
	switch n.Kind {
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			val, err := yamlNodeToAny(n.Content[i+1])
			if err != nil {
				return nil, err
			}
			m[n.Content[i].Value] = val
		}
		return m, nil
	case yaml.SequenceNode:
		arr := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, err := yamlNodeToAny(c)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	default:
		var v any
		if err := n.Decode(&v); err != nil {
			return nil, err
		}
		return v, nil
	}
}

type MatchSpec struct {
	Status     []int             `yaml:"status"`
	JSONEquals map[string]string `yaml:"json_equals"`
}

type ExtractSpec struct {
	JSON     string `yaml:"json"`
	Regex    string `yaml:"regex"`
	From     string `yaml:"from"`
	Header   string `yaml:"header"`
	MaxBytes int    `yaml:"max_bytes"`
}

type CompareSpec struct {
	Mode string `yaml:"mode"`
}

type OutputSpec struct {
	Title    string `yaml:"title"`
	Body     string `yaml:"body"`
	ClickURL string `yaml:"click_url"`
	Priority int    `yaml:"priority"`
	Tag      string `yaml:"tag"`
}

type RateGroupSpec struct {
	Name        string `yaml:"name"`
	PerMinute   int    `yaml:"per_minute"`
	PerHour     int    `yaml:"per_hour"`
	Concurrency int    `yaml:"concurrency"`
}

type RateCondition struct {
	Status  []int             `yaml:"status"`
	Headers map[string]string `yaml:"headers"`
	JSON    map[string]string `yaml:"json"`
}

type RateLimitSpec struct {
	When             []RateCondition `yaml:"when"`
	RetryAfterHeader string          `yaml:"retry_after_header"`
	ResetAtHeader    string          `yaml:"reset_at_header"`
	DefaultCooldown  string          `yaml:"default_cooldown"`
}

// ScriptSpec 定义 type=script 模板：
//   - 业务脚本：可直接写在 code（或 script: | 简写）里；也可写 url 运行时联网下载；两者都填时优先 code。
//   - 通用 JS 库：通过 libs URL 列表在运行时联网导入，不内嵌到后端二进制。
type ScriptSpec struct {
	Code               string            `yaml:"code"`                 // 内联业务 JS 代码（直接配置在 YAML 模板中）
	URL                string            `yaml:"url"`                  // 可选：业务脚本远程 URL（支持 {{ params.xxx }} 模板变量）
	Libs               []string          `yaml:"libs"`                 // 前置 JS 库 URL 列表，按顺序在全局作用域执行（UMD 库挂载到全局）
	Integrity          map[string]string `yaml:"integrity"`            // 可选：JS URL -> 期望的 SHA-256 hex，下载或缓存命中后校验一致才执行（防供应链篡改）
	CacheSeconds       int               `yaml:"cache_seconds"`        // 联网下载的 JS 内存缓存秒数（0 默认 3600，最大 86400）
	AllowHTTP          bool              `yaml:"allow_http"`           // 是否允许通过明文 HTTP 下载 JS（默认仅 HTTPS，仍受 SSRF 私网拦截约束）
	TimeoutSeconds     int               `yaml:"timeout_seconds"`      // 下载单个 JS 文件的超时秒数（默认 15，1~60）
	ExecTimeoutSeconds int               `yaml:"exec_timeout_seconds"` // 单次脚本执行总预算秒数（默认 20，范围 5~45，超时中断 JS 并取消 HTTP 连接）
}

func (s *ScriptSpec) UnmarshalYAML(value *yaml.Node) error {
	// 支持 script: | 直接写一段 JS 代码的简写形式
	if value.Kind == yaml.ScalarNode {
		s.Code = value.Value
		return nil
	}
	allowed := map[string]bool{
		"code": true, "url": true, "libs": true, "integrity": true, "cache_seconds": true, "allow_http": true,
		"timeout_seconds": true, "exec_timeout_seconds": true,
	}
	if value.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(value.Content); i += 2 {
			if !allowed[value.Content[i].Value] {
				return fmt.Errorf("script 下不支持的字段: %s", value.Content[i].Value)
			}
		}
	}
	type plain ScriptSpec
	var p plain
	if err := value.Decode(&p); err != nil {
		return err
	}
	*s = ScriptSpec(p)
	return nil
}

type Template struct {
	Version   int                    `yaml:"version"`
	Name      string                 `yaml:"name"`
	Type      string                 `yaml:"type"`
	Request   RequestSpec            `yaml:"request"`
	Script    ScriptSpec             `yaml:"script"`
	Match     MatchSpec              `yaml:"match"`
	Extract   map[string]ExtractSpec `yaml:"extract"`
	Compare   CompareSpec            `yaml:"compare"`
	Output    OutputSpec             `yaml:"output"`
	RateGroup RateGroupSpec          `yaml:"rate_group"`
	RateLimit RateLimitSpec          `yaml:"rate_limit"`
}

var (
	identRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sha256HexRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	hdrKeyRe    = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
	paramRe     = regexp.MustCompile(`^params\.([A-Za-z_][A-Za-z0-9_]*)$`)
	varExprRe   = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)
	defaultRe   = regexp.MustCompile(`^default\(\s*(?:'([^']*)'|"([^"]*)"|([^'"][^)]*?))\s*\)$`)
)

func ParseTemplate(raw string) (*Template, error) {
	if len(raw) > 128*1024 {
		return nil, errors.New("模板 YAML 过大（上限 128KB）")
	}
	dec := yaml.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.KnownFields(true)
	var t Template
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("YAML 解析失败（检查字段拼写与缩进）: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("YAML 只能包含一个文档")
	}
	t.normalizeDefaults()
	if err := t.validate(); err != nil {
		return nil, err
	}
	return &t, nil
}

func (t *Template) normalizeDefaults() {
	if t.Version == 0 {
		t.Version = 1
	}
	t.Name = strings.TrimSpace(t.Name)
	t.Type = strings.ToLower(strings.TrimSpace(t.Type))
	if t.Type == "" {
		t.Type = "http"
	}
	t.Request.Method = strings.ToUpper(strings.TrimSpace(t.Request.Method))
	if t.Request.Method == "" {
		t.Request.Method = "GET"
	}
	if t.Request.TimeoutSeconds == 0 {
		t.Request.TimeoutSeconds = 10
	}
	t.Compare.Mode = strings.TrimSpace(t.Compare.Mode)
	if t.Compare.Mode == "" {
		t.Compare.Mode = "change"
	}
	if len(t.Match.Status) == 0 {
		t.Match.Status = []int{200}
	}
	if len(t.Extract) == 0 {
		if t.Type == "script" {
			t.Extract = map[string]ExtractSpec{"version": {JSON: "version"}}
		} else {
			t.Extract = map[string]ExtractSpec{"version": {JSON: "tag_name"}}
		}
	}
	if t.Type == "script" {
		if t.Script.TimeoutSeconds == 0 {
			t.Script.TimeoutSeconds = 15
		}
		if t.Script.ExecTimeoutSeconds == 0 {
			t.Script.ExecTimeoutSeconds = 20
		}
		if t.Script.CacheSeconds == 0 {
			t.Script.CacheSeconds = 3600
		}
	}
	if strings.TrimSpace(t.Output.Title) == "" {
		name := t.Name
		if name == "" {
			name = "拉取订阅"
		}
		t.Output.Title = name + " 更新 {{ version }}"
	}
	if t.Output.Priority == 0 {
		t.Output.Priority = 3
	}
	if t.RateLimit.RetryAfterHeader == "" {
		t.RateLimit.RetryAfterHeader = "Retry-After"
	}
}

func (t *Template) validate() error {
	if t.Version != 1 {
		return fmt.Errorf("不支持的模板 version：%d（当前仅支持 1）", t.Version)
	}
	if t.Name == "" {
		return errors.New("模板 name 不能为空")
	}
	if utf8.RuneCountInString(t.Name) > 64 {
		return errors.New("模板 name 不能超过 64 字符")
	}
	if t.Type != "http" && t.Type != "script" {
		return fmt.Errorf("暂不支持的模板 type: %s（当前支持 http、script）", t.Type)
	}
	if t.Type == "http" {
		switch t.Request.Method {
		case "GET", "POST", "PUT", "HEAD", "PATCH":
		default:
			return fmt.Errorf("不支持的 HTTP method: %s", t.Request.Method)
		}
		if strings.TrimSpace(t.Request.URL) == "" {
			return errors.New("request.url 不能为空")
		}
		if t.Request.TimeoutSeconds < 1 || t.Request.TimeoutSeconds > 30 {
			return errors.New("request.timeout_seconds 需在 1~30 秒之间")
		}
		if len(t.Request.Headers) > 32 {
			return errors.New("request.headers 数量不能超过 32 个")
		}
		for k := range t.Request.Headers {
			if strings.TrimSpace(k) != k || !hdrKeyRe.MatchString(k) {
				return fmt.Errorf("请求头名称 %q 不合法", k)
			}
		}
	} else {
		if strings.TrimSpace(t.Script.Code) == "" && strings.TrimSpace(t.Script.URL) == "" {
			return errors.New("type 为 script 时需填写 script.code（内联 JS 代码）或 script.url（远程脚本 URL）之一")
		}
		if len(t.Script.Code) > 96*1024 {
			return errors.New("script.code 内联 JS 代码过大（上限 96KB）")
		}
		if len(t.Script.Libs) > 16 {
			return errors.New("script.libs 数量不能超过 16 个")
		}
		for i, u := range t.Script.Libs {
			if strings.TrimSpace(u) == "" {
				return fmt.Errorf("script.libs[%d] 不能为空 URL", i)
			}
		}
		if t.Script.TimeoutSeconds < 1 || t.Script.TimeoutSeconds > 60 {
			return errors.New("script.timeout_seconds 需在 1~60 秒之间")
		}
		if t.Script.ExecTimeoutSeconds < 5 || t.Script.ExecTimeoutSeconds > 45 {
			return errors.New("script.exec_timeout_seconds 需在 5~45 秒之间")
		}
		if t.Script.CacheSeconds < 0 || t.Script.CacheSeconds > 86400 {
			return errors.New("script.cache_seconds 需在 0~86400 之间")
		}
		if len(t.Script.Integrity) > 32 {
			return errors.New("script.integrity 条目不能超过 32 个")
		}
		for u, sum := range t.Script.Integrity {
			if strings.TrimSpace(u) == "" || strings.ContainsAny(u, "\r\n") {
				return errors.New("script.integrity 的 URL 键不合法")
			}
			if !sha256HexRe.MatchString(strings.TrimSpace(sum)) {
				return fmt.Errorf("script.integrity[%s] 必须是 64 位十六进制 SHA-256 值", u)
			}
		}
	}
	if len(t.Extract) > 32 {
		return errors.New("extract 字段数量不能超过 32 个")
	}
	if _, ok := t.Extract["version"]; !ok {
		return errors.New("extract 中必须定义 version 字段（用于版本比较去重）")
	}
	for k, spec := range t.Extract {
		if !identRe.MatchString(k) {
			return fmt.Errorf("extract 字段名 %q 不合法（仅限字母、数字、下划线且以字母/下划线开头）", k)
		}
		modes := 0
		if spec.JSON != "" {
			modes++
		}
		if spec.Regex != "" {
			modes++
		}
		if spec.Header != "" {
			modes++
		}
		if modes != 1 {
			return fmt.Errorf("extract.%s 需在 json、regex、header 中恰好选择一种提取方式", k)
		}
		if spec.Regex != "" && !strings.Contains(spec.Regex, "{{") {
			if _, err := regexp.Compile(spec.Regex); err != nil {
				return fmt.Errorf("extract.%s 正则无效: %w", k, err)
			}
		}
		if spec.MaxBytes < 0 || spec.MaxBytes > 8192 {
			return fmt.Errorf("extract.%s.max_bytes 需在 0~8192 之间（0 用默认上限）", k)
		}
	}
	if t.Compare.Mode != "change" && t.Compare.Mode != "semver" {
		return fmt.Errorf("compare.mode 仅支持 change 或 semver，当前为 %s", t.Compare.Mode)
	}
	for _, st := range t.Match.Status {
		if st < 100 || st > 599 {
			return fmt.Errorf("match.status 状态码 %d 无效", st)
		}
	}
	if t.Output.Priority < 1 || t.Output.Priority > 5 {
		return errors.New("output.priority 需在 1~5 之间")
	}
	if t.RateGroup.PerMinute < 0 || t.RateGroup.PerHour < 0 || t.RateGroup.Concurrency < 0 || t.RateGroup.Concurrency > 16 {
		return errors.New("rate_group 限流参数不能为负，concurrency 范围 0~16")
	}
	if t.RateLimit.DefaultCooldown != "" {
		if _, err := parseFlexDuration(t.RateLimit.DefaultCooldown); err != nil {
			return fmt.Errorf("rate_limit.default_cooldown 格式无效（如 15m、30s）: %w", err)
		}
	}
	for i, cond := range t.RateLimit.When {
		if len(cond.Status) == 0 && len(cond.Headers) == 0 && len(cond.JSON) == 0 {
			return fmt.Errorf("rate_limit.when[%d] 至少需要一个判定条件（status / headers / json）", i)
		}
		for _, st := range cond.Status {
			if st < 100 || st > 599 {
				return fmt.Errorf("rate_limit.when[%d] 状态码 %d 无效", i, st)
			}
		}
	}

	// 静态检查模板中的变量引用与过滤器，保存前就能发现变量名写错
	sources := []string{t.Request.URL, string(t.Request.Body), t.Output.Title, t.Output.Body, t.Output.ClickURL, t.Output.Tag, t.Script.URL}
	sources = append(sources, t.Script.Libs...)
	for _, h := range t.Request.Headers {
		sources = append(sources, h)
	}
	for _, s := range sources {
		if err := t.checkTemplateVars(s); err != nil {
			return err
		}
	}
	return nil
}

func (t *Template) checkTemplateVars(s string) error {
	matches := varExprRe.FindAllStringSubmatch(s, -1)
	for _, m := range matches {
		expr := strings.TrimSpace(m[1])
		parts := strings.Split(expr, "|")
		root := strings.TrimSpace(parts[0])
		switch {
		case root == "auth_token":
		case paramRe.MatchString(root):
		default:
			if _, ok := t.Extract[root]; !ok {
				return fmt.Errorf("模板变量 %q 未定义（可用 params.xxx、auth_token 或 extract 字段名 %s）", root, strings.Join(extractKeys(t), ", "))
			}
		}
		for _, f := range parts[1:] {
			f = strings.TrimSpace(f)
			if f == "urlencode" || f == "trim" || defaultRe.MatchString(f) {
				continue
			}
			return fmt.Errorf("不支持的过滤器 %q（支持 urlencode、trim、default('...')）", f)
		}
	}
	return nil
}

func extractKeys(t *Template) []string {
	keys := make([]string, 0, len(t.Extract))
	for k := range t.Extract {
		keys = append(keys, k)
	}
	return keys
}

// renderTemplate 单次替换，不会把替换结果（如 release notes 里的 {{...}}）再次当模板解析。
func (t *Template) renderTemplate(s string, params map[string]string, authToken string, extracted map[string]string) (string, error) {
	var renderErr error
	out := varExprRe.ReplaceAllStringFunc(s, func(full string) string {
		if renderErr != nil {
			return full
		}
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(full, "{{"), "}}"))
		parts := strings.Split(inner, "|")
		root := strings.TrimSpace(parts[0])

		val := ""
		missingParam := ""
		if root == "auth_token" {
			val = authToken
		} else if m := paramRe.FindStringSubmatch(root); m != nil {
			v, ok := params[m[1]]
			if !ok {
				missingParam = m[1]
			}
			val = v
		} else if v, ok := extracted[root]; ok {
			val = v
		} else {
			renderErr = fmt.Errorf("未定义的模板变量: %s", root)
			return full
		}

		for _, f := range parts[1:] {
			f = strings.TrimSpace(f)
			switch {
			case f == "trim":
				val = strings.TrimSpace(val)
			case f == "urlencode":
				val = url.PathEscape(val)
			default:
				if m := defaultRe.FindStringSubmatch(f); m != nil {
					if val == "" {
						dv := m[1]
						if dv == "" {
							dv = m[2]
						}
						if dv == "" && m[3] != "" {
							dv = strings.TrimSpace(m[3])
						}
						val = dv
					}
				}
			}
		}
		if missingParam != "" && val == "" {
			renderErr = fmt.Errorf("缺少模板参数 params.%s（请在任务参数中提供）", missingParam)
			return full
		}
		return val
	})
	if renderErr != nil {
		return "", renderErr
	}
	return out, nil
}

func parseFlexDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	if sec, err := strconv.Atoi(s); err == nil {
		return time.Duration(sec) * time.Second, nil
	}
	return 0, fmt.Errorf("无法解析时长 %q", s)
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	s = s[:maxBytes]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
