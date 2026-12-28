package pull

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

func applyExtract(t *Template, body []byte, headers http.Header) (map[string]string, error) {
	out := make(map[string]string, len(t.Extract))
	root := gjson.ParseBytes(body)
	usedJSON := false
	for _, spec := range t.Extract {
		if spec.JSON != "" {
			usedJSON = true
			break
		}
	}
	if usedJSON && !json.Valid(body) {
		return nil, errors.New("响应不是合法 JSON，无法按 JSON 路径提取（确认 Content-Type 或检查接口是否返回了错误页）")
	}

	resolving := map[string]bool{}
	var resolve func(key string) (string, error)
	resolve = func(key string) (string, error) {
		if v, ok := out[key]; ok {
			return v, nil
		}
		if resolving[key] {
			return "", fmt.Errorf("extract.%s.from 存在循环引用", key)
		}
		spec, ok := t.Extract[key]
		if !ok {
			return "", fmt.Errorf("正则 from 引用了不存在的提取字段或 JSON 路径: %s", key)
		}
		resolving[key] = true
		defer delete(resolving, key)
		var val string
		switch {
		case spec.Header != "":
			val = headers.Get(spec.Header)
		case spec.Regex != "":
			src := string(body)
			if spec.From != "" {
				if _, isField := t.Extract[spec.From]; isField {
					v, err := resolve(spec.From)
					if err != nil {
						return "", err
					}
					src = v
				} else {
					if !gjson.ValidBytes(body) {
						return "", fmt.Errorf("extract.%s.from=%s 需要合法 JSON 响应，或是另一个 extract 字段名", key, spec.From)
					}
					src = root.Get(spec.From).String()
				}
			}
			re, err := regexp.Compile(spec.Regex)
			if err != nil {
				return "", fmt.Errorf("extract.%s 正则无效: %w", key, err)
			}
			m := re.FindStringSubmatch(src)
			if len(m) > 1 {
				val = m[1]
			} else if len(m) == 1 {
				val = m[0]
			}
		case spec.JSON != "":
			res := root.Get(spec.JSON)
			if res.Exists() {
				val = res.String()
			}
		}
		maxB := spec.MaxBytes
		if maxB <= 0 {
			maxB = 4000
		}
		val = truncateUTF8(strings.TrimSpace(val), maxB)
		out[key] = val
		return val, nil
	}
	for k := range t.Extract {
		if _, err := resolve(k); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func matchSpec(t *Template, status int, body []byte) error {
	if len(t.Match.Status) > 0 {
		ok := false
		for _, st := range t.Match.Status {
			if st == status {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("HTTP 状态码 %d 不在允许范围 %v 内", status, t.Match.Status)
		}
	}
	if len(t.Match.JSONEquals) > 0 {
		if !json.Valid(body) {
			return errors.New("match.json_equals 校验需要响应为合法 JSON")
		}
		root := gjson.ParseBytes(body)
		for path, want := range t.Match.JSONEquals {
			got := root.Get(path).String()
			if got != want {
				return fmt.Errorf("业务校验未通过：字段 %s 实际为 %q，期望 %q", path, truncateUTF8(got, 80), want)
			}
		}
	}
	return nil
}

func globMatch(value, pattern string) bool {
	if !strings.Contains(pattern, "*") {
		return value == pattern
	}
	quoted := regexp.QuoteMeta(pattern)
	re := regexp.MustCompile(strings.ReplaceAll(quoted, `\*`, `.*`))
	return re.MatchString(value)
}

// evaluateRateLimit 按 YAML rate_limit 规则判定是否触发限流；触发时返回冷却时长（有上下限保护）。
func evaluateRateLimit(t *Template, status int, headers http.Header, body []byte, now time.Time) (time.Duration, bool, string) {
	if len(t.RateLimit.When) == 0 {
		return 0, false, ""
	}
	var bodyJSON gjson.Result
	parsedJSON := false

	for _, cond := range t.RateLimit.When {
		matched := true
		if len(cond.Status) > 0 {
			in := false
			for _, st := range cond.Status {
				if st == status {
					in = true
					break
				}
			}
			if !in {
				matched = false
			}
		}
		if matched {
			for hk, hv := range cond.Headers {
				if !globMatch(headers.Get(hk), hv) {
					matched = false
					break
				}
			}
		}
		if matched && len(cond.JSON) > 0 {
			if !parsedJSON {
				parsedJSON = true
				if json.Valid(body) {
					bodyJSON = gjson.ParseBytes(body)
				} else {
					bodyJSON = gjson.Result{}
					matched = false
				}
			}
			if matched && !bodyJSON.Exists() {
				matched = false
			}
			for jp, jv := range cond.JSON {
				if !globMatch(bodyJSON.Get(jp).String(), jv) {
					matched = false
					break
				}
			}
		}
		if !matched {
			continue
		}

		// 依次尝试 Retry-After 秒数/日期、Reset Unix 时间戳、默认冷却时长
		var cd time.Duration
		if h := strings.TrimSpace(headers.Get(t.RateLimit.RetryAfterHeader)); h != "" {
			if sec, err := strconv.Atoi(h); err == nil && sec >= 0 {
				cd = time.Duration(sec) * time.Second
			} else if when, err := http.ParseTime(h); err == nil {
				cd = when.Sub(now)
			}
		}
		if cd <= 0 && t.RateLimit.ResetAtHeader != "" {
			if raw := strings.TrimSpace(headers.Get(t.RateLimit.ResetAtHeader)); raw != "" {
				if ts, err := strconv.ParseInt(raw, 10, 64); err == nil && ts > 0 {
					var reset time.Time
					if ts > 100_000_000_000 { // 兼容毫秒时间戳
						reset = time.UnixMilli(ts)
					} else {
						reset = time.Unix(ts, 0)
					}
					cd = reset.Add(5 * time.Second).Sub(now)
				}
			}
		}
		if cd <= 0 {
			if d, err := parseFlexDuration(t.RateLimit.DefaultCooldown); err == nil && d > 0 {
				cd = d
			} else {
				cd = 15 * time.Minute
			}
		}
		if cd < 10*time.Second {
			cd = 10 * time.Second
		}
		if cd > 24*time.Hour {
			cd = 24 * time.Hour
		}
		reason := fmt.Sprintf("命中 YAML 限流规则（HTTP %d）", status)
		return cd, true, reason
	}
	return 0, false, ""
}

// semverGreater 比较语义化版本（允许 v 前缀，缺失的次/修订号按 0 处理）。
func semverGreater(a, b string) bool {
	pa, oka := parseSemver(a)
	pb, okb := parseSemver(b)
	if !oka || !okb {
		// 非标准 semver 时退化为字符串不等（交给 change 语义处理或视为变化）
		return strings.TrimSpace(a) != strings.TrimSpace(b)
	}
	for i := 0; i < 3; i++ {
		if pa.core[i] != pb.core[i] {
			return pa.core[i] > pb.core[i]
		}
	}
	// 正式版 > 预发布版
	if pa.pre == "" && pb.pre != "" {
		return true
	}
	if pa.pre != "" && pb.pre == "" {
		return false
	}
	if pa.pre == "" && pb.pre == "" {
		return false
	}
	ai, bi := strings.Split(pa.pre, "."), strings.Split(pb.pre, ".")
	for i := 0; i < len(ai) && i < len(bi); i++ {
		if ai[i] == bi[i] {
			continue
		}
		an, aerr := strconv.Atoi(ai[i])
		bn, berr := strconv.Atoi(bi[i])
		switch {
		case aerr == nil && berr == nil:
			return an > bn
		case aerr == nil:
			return false // 数字标识符优先级低于非数字
		case berr == nil:
			return true
		default:
			return ai[i] > bi[i]
		}
	}
	return len(ai) > len(bi)
}

type semverParts struct {
	core [3]int
	pre  string
}

func parseSemver(s string) (semverParts, bool) {
	var out semverParts
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		out.pre = s[i+1:]
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 1 || len(parts) > 3 {
		return out, false
	}
	for i := 0; i < 3; i++ {
		if i >= len(parts) {
			out.core[i] = 0
			continue
		}
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return out, false
		}
		out.core[i] = n
	}
	return out, true
}

func sanitizeTag(tag string) string {
	tag = strings.TrimSpace(tag)
	var b strings.Builder
	for _, r := range tag {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == ':' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	return truncateUTF8(out, 64)
}

func sanitizeClickURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "https://") && len(raw) <= 2000 {
		return raw
	}
	return ""
}
