package config

import (
	"errors"
	"path"
	"strings"
)

// NormalizeBasePath 规范化子路径挂载前缀：返回 ""（根路径）或 "/xxx"（无尾斜杠）
func NormalizeBasePath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "/" {
		return "", nil
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	if strings.Contains(raw, "//") {
		return "", errors.New("base_path 不能包含空路径段（连续斜杠）")
	}
	for _, r := range raw {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' || r == '~' || r == '/') {
			return "", errors.New("base_path 只能包含字母、数字及 -._~/ 字符")
		}
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." || seg == "." {
			return "", errors.New("base_path 不能包含 . 或 .. 路径段")
		}
	}
	clean := path.Clean(raw)
	if clean == "/" || clean == "/admin" {
		return "", errors.New("base_path 不能为 / 或与内置 /admin 冲突")
	}
	return clean, nil
}
