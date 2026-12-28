package config

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen         string   `yaml:"listen"`
	TLSCert        string   `yaml:"tls_cert"`
	TLSKey         string   `yaml:"tls_key"`
	DataDir        string   `yaml:"data_dir"`
	BasePath       string   `yaml:"base_path"`
	TrustedProxies []string `yaml:"trusted_proxies"`

	PullAllowPrivateTargets bool     `yaml:"pull_allow_private_targets"`
	PullBlockedCIDRs        []string `yaml:"pull_blocked_cidrs"`

	trustedNets     []*net.IPNet
	pullBlockedNets []*net.IPNet
}

// DefaultPullBlockedCIDRs 默认拦截的私网、回环、链路本地、CGNAT、组播与保留地址段。
var DefaultPullBlockedCIDRs = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.88.99.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"100::/64",
	"2001:db8::/32",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
}

func LoadConfig(path string) (*Config, error) {
	c := &Config{
		Listen:         "127.0.0.1:8080",
		DataDir:        "./data",
		TrustedProxies: []string{"127.0.0.1", "::1"},
	}
	if path != "" {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("读取配置文件失败: %w", err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			log.Printf("[安全提醒] 配置文件 %s 权限为 %o，建议执行 chmod 600 %s", path, info.Mode().Perm(), path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := decodeConfigYAML(b, c); err != nil {
			return nil, err
		}
	}
	return c, c.Validate()
}

func decodeConfigYAML(b []byte, c *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return fmt.Errorf("解析 YAML 配置失败: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err != nil {
			return fmt.Errorf("解析 YAML 配置失败: %w", err)
		}
		return errors.New("配置文件中包含多余的 YAML 文档")
	}
	return nil
}

func (c *Config) Validate() error {
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = "127.0.0.1:8080"
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return errors.New("tls_cert 和 tls_key 必须成对配置（都不填则走 HTTP/Nginx 模式）")
	}
	bp, err := NormalizeBasePath(c.BasePath)
	if err != nil {
		return fmt.Errorf("base_path 配置无效: %w", err)
	}
	if bp == "/v1" || bp == "/healthz" {
		return fmt.Errorf("base_path 不能与内置路径 %s 冲突", bp)
	}
	c.BasePath = bp

	if c.DataDir == "" {
		c.DataDir = "./data"
	}
	abs, err := filepath.Abs(c.DataDir)
	if err != nil {
		return err
	}
	c.DataDir = abs

	_, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen 地址无效（应为 host:port 格式）: %w", err)
	}
	if port == "" {
		return errors.New("listen 端口不能为空")
	}

	c.trustedNets = nil
	for _, p := range c.TrustedProxies {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.Contains(p, "/") {
			ip := net.ParseIP(p)
			if ip == nil {
				return fmt.Errorf("无效的 trusted_proxies IP: %s", p)
			}
			if ip.To4() != nil {
				p += "/32"
			} else {
				p += "/128"
			}
		}
		_, n, err := net.ParseCIDR(p)
		if err != nil {
			return fmt.Errorf("无效的 trusted_proxies 网段 %s: %w", p, err)
		}
		c.trustedNets = append(c.trustedNets, n)
	}

	blocked := c.PullBlockedCIDRs
	if blocked == nil {
		blocked = DefaultPullBlockedCIDRs
	}
	parsedBlocked, err := parseIPNetList(blocked)
	if err != nil {
		return fmt.Errorf("pull_blocked_cidrs 配置无效: %w", err)
	}
	if c.PullAllowPrivateTargets {
		c.pullBlockedNets = nil
	} else {
		c.pullBlockedNets = parsedBlocked
	}

	if c.TLSCert != "" {
		if err := checkCertPair(c.TLSCert, c.TLSKey); err != nil {
			return err
		}
	}
	return nil
}

func checkCertPair(certFile, keyFile string) error {
	for _, f := range []string{certFile, keyFile} {
		fi, err := os.Stat(f)
		if err != nil {
			return fmt.Errorf("无法访问证书/私钥文件 %s: %w", f, err)
		}
		if fi.IsDir() {
			return fmt.Errorf("%s 是目录，应为文件", f)
		}
	}
	if _, err := tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		return fmt.Errorf("证书与私钥不匹配或格式错误: %w", err)
	}
	return nil
}

// PullBlockedNets 返回拉取功能生效的拦截网段列表，空切片表示不拦截。
func (c *Config) PullBlockedNets() []*net.IPNet {
	return c.pullBlockedNets
}

func parseIPNetList(entries []string) ([]*net.IPNet, error) {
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

func (c *Config) IsTLS() bool { return c.TLSCert != "" }

func (c *Config) IsTrustedProxy(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, n := range c.trustedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
