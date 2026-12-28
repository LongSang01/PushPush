package config

import (
	"net"
	"os"
	"testing"
)

// TestDeployConfigExamples 校验 deploy/config 下的示例文件始终与 Config 结构保持一致，防止示例过期。
func TestDeployConfigExamples(t *testing.T) {
	paths := []string{
		"../../../deploy/config/nginx.yml.example",
		"../../../deploy/config/standalone-ssl.yml.example",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("读取示例配置失败: %v", err)
			}
			var cfg Config
			if err := decodeConfigYAML(b, &cfg); err != nil {
				t.Fatalf("示例 YAML 解析失败: %v", err)
			}
			// 证书文件在开发机上不存在，置空后走完整 Validate 逻辑（含端口、base_path、代理网段校验）
			cfg.TLSCert, cfg.TLSKey = "", ""
			if err := cfg.Validate(); err != nil {
				t.Fatalf("示例配置未通过 Config.Validate(): %v", err)
			}
		})
	}
}

func TestPullBlockedCIDRsConfig(t *testing.T) {
	// 1. 缺省（nil）使用默认黑名单，私网/回环/链路本地/CGNAT 全部命中
	c := &Config{}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	nets := c.PullBlockedNets()
	hit := func(ip string) bool {
		p := net.ParseIP(ip)
		for _, n := range nets {
			if n.Contains(p) {
				return true
			}
		}
		return false
	}
	for _, ip := range []string{"10.1.2.3", "172.31.0.1", "192.168.1.1", "127.0.0.1", "169.254.169.254", "100.100.100.200", "0.0.0.0", "fd00::1", "fe80::1", "::1"} {
		if !hit(ip) {
			t.Fatalf("默认黑名单未拦截私网/受限地址 %s", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "140.82.121.4", "2606:4700::1111"} {
		if hit(ip) {
			t.Fatalf("公网地址 %s 不应被默认黑名单拦截", ip)
		}
	}

	// 2. 自定义黑名单（含裸 IP 写法）：只拦截配置的网段
	c2 := &Config{PullBlockedCIDRs: []string{"203.0.113.0/24", "10.1.2.3"}}
	if err := c2.Validate(); err != nil {
		t.Fatal(err)
	}
	custom := c2.PullBlockedNets()
	contains := func(ip string) bool {
		for _, n := range custom {
			if n.Contains(net.ParseIP(ip)) {
				return true
			}
		}
		return false
	}
	if !contains("203.0.113.9") || !contains("10.1.2.3") || contains("10.1.2.4") || contains("192.168.1.1") {
		t.Fatal("自定义黑名单匹配结果错误")
	}

	// 3. 显式空列表 [] 和 pull_allow_private_targets: true 均表示不拦截
	c3 := &Config{PullBlockedCIDRs: []string{}}
	_ = c3.Validate()
	if len(c3.PullBlockedNets()) != 0 {
		t.Fatal("显式空列表 pull_blocked_cidrs: [] 应为不拦截")
	}
	c4 := &Config{PullAllowPrivateTargets: true}
	_ = c4.Validate()
	if len(c4.PullBlockedNets()) != 0 {
		t.Fatal("pull_allow_private_targets=true 应绕过黑名单")
	}

	// 4. 非法网段返回明确错误
	c5 := &Config{PullBlockedCIDRs: []string{"999.999.0.0/8"}}
	if err := c5.Validate(); err == nil {
		t.Fatal("非法 CIDR 未被拒绝")
	}
}
