package config

import (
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
