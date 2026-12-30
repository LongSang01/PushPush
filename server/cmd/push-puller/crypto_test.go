package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"pushpush/internal/pull"
	"pushpush/internal/store"
)

func TestAESGCMRoundTripAndTamper(t *testing.T) {
	secret := "TestP@ss-虚构测试密码🚀"
	c1, err := encryptSecret(secret, DefaultSecretKey)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := encryptSecret(secret, DefaultSecretKey)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c1, encPrefix) || c1 == c2 {
		t.Fatalf("密文格式或随机 nonce 异常: %q %q", c1, c2)
	}
	if strings.Contains(c1, "TestP") {
		t.Fatal("密文包含明文片段")
	}
	back, err := decryptSecretIfNeeded(c1, DefaultSecretKey)
	if err != nil || back != secret {
		t.Fatalf("解密结果不符: %q err=%v", back, err)
	}
	// 错误密钥解不开
	if _, err := decryptSecretIfNeeded(c1, "wrong-key"); err == nil {
		t.Fatal("错误密钥应解密失败")
	}
	// 篡改最后一个 base64 字符（注意填充）或直接篡改编码前内容
	tampered := c1[:len(c1)-2] + ("AA")
	if tampered == c1 {
		tampered = c1[:len(c1)-2] + "BB"
	}
	if _, err := decryptSecretIfNeeded(tampered, DefaultSecretKey); err == nil {
		t.Fatal("篡改后的密文应认证失败")
	}
	// 无前缀明文原样兼容
	if got, err := decryptSecretIfNeeded("plain-pw", DefaultSecretKey); err != nil || got != "plain-pw" {
		t.Fatalf("明文兼容失败: %q %v", got, err)
	}
}

func TestEncryptedAuthTokenAtRestAndRuntime(t *testing.T) {
	dir := t.TempDir()
	// 密文写入密钥文件（password 文件里不出现明文）
	encToken, err := encryptSecret("s3cr3t-value", DefaultSecretKey)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "password.enc"), encToken+"\n", 0o600)
	writeFile(t, filepath.Join(dir, "key.enc"), "sk_live_enc_test_key_1234", 0o600)
	// 模拟 api_key 也加密
	encKey, _ := encryptSecret("sk_live_enc_test_key_1234", DefaultSecretKey)
	writeFile(t, filepath.Join(dir, "key.enc"), encKey+"\n", 0o600)

	yamlTpl := `version: 1
name: 加密凭据测试
type: script
script: |
  if (ctx.auth_token !== "s3cr3t-value") { throw new Error("got unexpected token: " + ctx.auth_token); }
  return { version: "v1", title: "t", text: "ok" };
extract:
  version: { json: version }
  title: { json: title }
  body: { json: text }
`
	writeFile(t, filepath.Join(dir, "t.yaml"), yamlTpl, 0o600)
	cfgYAML := `remote:
  url: https://push.example.com
  api_key_file: key.enc
data_dir: ./state
tasks:
  - name: enc-task
    template_file: t.yaml
    auth_token_file: password.enc
`
	cfgPath := filepath.Join(dir, "puller.yml")
	writeFile(t, cfgPath, cfgYAML, 0o600)

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig 失败: %v", err)
	}
	if cfg.remoteAPIKey != "sk_live_enc_test_key_1234" || cfg.Tasks[0].resolvedToken != "s3cr3t-value" {
		t.Fatalf("配置密文未正确解密到内存: key=%q token=%q", cfg.remoteAPIKey, cfg.Tasks[0].resolvedToken)
	}

	st, err := store.OpenStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := pull.NewEngine(st, nil, func(_ []int64, _, _, _, _ string, _ int, _ string) error { return nil })
	eng.TokenDecoder = tokenDecoderFor(cfg.SecretKey)

	ids, err := syncToStore(cfg, st, eng)
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.GetPullTask(ids["enc-task"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(task.AuthToken, encPrefix) || strings.Contains(task.AuthToken, "s3cr3t-value") {
		t.Fatalf("SQLite 中 auth_token 未加密: %q", task.AuthToken)
	}
	// 模拟第二次启动同步同一明文，密文串变化但都能正常解密运行
	ids2, err := syncToStore(cfg, st, eng)
	if err != nil {
		t.Fatal(err)
	}
	task2, _ := st.GetPullTask(ids2["enc-task"])
	if task2.AuthToken != task.AuthToken {
		// 允许每次重加密产生新随机 nonce 密文，但运行必须能解密出原文
		t.Log("同步后 auth_token 密文已轮换（随机 nonce），正常")
	}
	preview := eng.TestSavedTask(context.Background(), task2, nil, nil, false)
	if !preview.OK || preview.Version != "v1" {
		t.Fatalf("运行时脚本未拿到解密后的 token: %+v", preview)
	}
}
