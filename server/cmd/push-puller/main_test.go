package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pushpush/internal/pull"
	"pushpush/internal/store"
)

const testScriptYAML = `version: 1
name: 测试订阅
type: script
script: |
  return { version: ctx.params.ver, title: "版本 " + ctx.params.ver, text: "正文 " + ctx.params.ver };
extract:
  version: { json: version }
  title: { json: title }
  body: { json: text }
output:
  title: "{{ title }}"
  body: "{{ body }}"
`

func writeFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

func TestConfigTemplateFileAndSecrets(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "templates", "t.yaml"), testScriptYAML, 0o600)
	writeFile(t, filepath.Join(dir, "secrets", "api_key"), "sk_live_abcdef1234567890\n", 0o600)
	t.Setenv("TEST_PULLER_TOKEN", "my-secret-pw")

	cfgYAML := `remote:
  url: https://push.example.com/pushpush/
  api_key_file: secrets/api_key
data_dir: ./state
tasks:
  - name: demo
    template_file: templates/t.yaml
    cron: "*/10 * * * *"
    params:
      ver: v1
      count: 3
    auth_token_env: TEST_PULLER_TOKEN
`
	cfgPath := filepath.Join(dir, "puller.yml")
	writeFile(t, cfgPath, cfgYAML, 0o600)
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig 失败: %v", err)
	}
	if cfg.remoteAPIKey != "sk_live_abcdef1234567890" {
		t.Fatalf("API Key 解析错误: %q", cfg.remoteAPIKey)
	}
	if cfg.DataDir != filepath.Join(dir, "state") {
		t.Fatalf("data_dir 相对路径解析错误: %s", cfg.DataDir)
	}
	tc := cfg.Tasks[0]
	if !strings.HasSuffix(tc.TemplateFile, filepath.Join("templates", "t.yaml")) {
		t.Fatalf("template_file 未按配置目录解析: %s", tc.TemplateFile)
	}
	if tc.resolvedToken != "my-secret-pw" {
		t.Fatalf("auth_token_env 未生效")
	}
	if tc.resolvedParam["ver"] != "v1" || tc.resolvedParam["count"] != "3" {
		t.Fatalf("params 解析错误: %#v", tc.resolvedParam)
	}
	if !tc.isEnabled() {
		t.Fatal("enabled 缺省应为 true")
	}
	if _, err := newRemotePublisher(cfg.Remote, cfg.remoteAPIKey); err != nil {
		t.Fatalf("newRemotePublisher 失败: %v", err)
	}
	for in, want := range map[string]string{
		"https://push.example.com/pushpush":          "https://push.example.com/pushpush/v1/send",
		"https://push.example.com/pushpush/":         "https://push.example.com/pushpush/v1/send",
		"https://push.example.com/pushpush/v1/send":  "https://push.example.com/pushpush/v1/send",
		"https://push.example.com/pushpush/v1/send/": "https://push.example.com/pushpush/v1/send",
	} {
		p, err := newRemotePublisher(RemoteConfig{URL: in}, "k")
		if err != nil || p.sendURL != want {
			t.Fatalf("URL 拼接错误 %q -> %q (%v)，期望 %q", in, p.sendURL, err, want)
		}
	}

	// 各种非法配置必须被拒绝
	cases := map[string]string{
		"两种模板同时填":    strings.Replace(cfgYAML, "template_file: templates/t.yaml", "template_file: templates/t.yaml\n    template: \"name: x\"", 1),
		"都不填":        strings.Replace(cfgYAML, "template_file: templates/t.yaml", "", 1),
		"cron 小于5分钟": strings.Replace(cfgYAML, `cron: "*/10 * * * *"`, `cron: "*/1 * * * *"`, 1),
		"远端强制https":  strings.Replace(cfgYAML, "https://push.example.com/pushpush/", "http://push.example.com", 1),
		"密钥多来源冲突":    strings.Replace(cfgYAML, "api_key_file: secrets/api_key", "api_key_file: secrets/api_key\n  api_key_env: TEST_PULLER_TOKEN", 1),
		"未知字段拒绝":     cfgYAML + "\nunknown_key: 1\n",
		"任务重名":       strings.Replace(cfgYAML, "params:\n      ver: v1", "params:\n      ver: v1", 1) + "  - name: demo\n    template: \"name: x\"\n",
	}
	for name, content := range cases {
		p := filepath.Join(dir, "bad_"+name+".yml")
		writeFile(t, p, content, 0o600)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("预期配置 %q 应报错，但实际通过", name)
		}
	}
}

type fakeRemote struct {
	mu          sync.Mutex
	keys        []string
	bodies      []map[string]any
	uniqueCount int
	seen        map[string]bool
	mode        int // 0=正常 1=直接500 2=先记录后500（模拟响应丢失）
	failAuth    bool
}

func (f *fakeRemote) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path != "/sub/v1/send" || r.Method != http.MethodPost {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk_live_testkey123456" {
			f.failAuth = true
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		key := r.Header.Get("Idempotency-Key")
		f.keys = append(f.keys, key)
		f.bodies = append(f.bodies, body)
		if key != "" {
			if !f.seen[key] {
				f.seen[key] = true
				f.uniqueCount++
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if f.mode == 1 || f.mode == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"injected_failure"}`))
			return
		}
		if key != "" && len(f.keys) > 1 && key == f.keys[len(f.keys)-1] && countStr(f.keys, key) > 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"queued","duplicate":true}`))
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"queued","duplicate":false}`))
	})
}

func countStr(xs []string, target string) int {
	n := 0
	for _, x := range xs {
		if x == target {
			n++
		}
	}
	return n
}

func TestPullerBaselineIdempotencyAndSync(t *testing.T) {
	fake := &fakeRemote{seen: map[string]bool{}}
	remoteSrv := httptest.NewServer(fake.handler(t))
	defer remoteSrv.Close()

	dir := t.TempDir()
	tplPath := filepath.Join(dir, "task.yaml")
	writeFile(t, tplPath, testScriptYAML, 0o600)
	writeFile(t, filepath.Join(dir, "secret.txt"), "pw-123456\n", 0o600)
	writeFile(t, filepath.Join(dir, "key.txt"), "sk_live_testkey123456", 0o600)

	cfgYAML := `remote:
  url: ` + remoteSrv.URL + `/sub
  api_key_file: key.txt
  allow_http: true
allow_private_targets: true
data_dir: state
tasks:
  - name: 状态任务
    template_file: task.yaml
    cron: "*/10 * * * *"
    params:
      ver: v1
    auth_token_file: secret.txt
`
	cfgPath := filepath.Join(dir, "puller.yml")
	writeFile(t, cfgPath, cfgYAML, 0o600)

	openAndSync := func() (*store.Store, *pull.Engine, map[string]int64, *Config) {
		cfg, err := LoadConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		st, err := store.OpenStore(cfg.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		pub, err := newRemotePublisher(cfg.Remote, cfg.remoteAPIKey)
		if err != nil {
			t.Fatal(err)
		}
		eng := pull.NewEngine(st, cfg.BlockedNets(), pub.publish(context.Background()))
		eng.IdemKeyFunc = pub.idemKeyFunc
		ids, err := syncToStore(cfg, st, eng)
		if err != nil {
			t.Fatal(err)
		}
		return st, eng, ids, cfg
	}

	// 1. 首次建基线，不推送
	st, eng, ids, _ := openAndSync()
	res, err := eng.RunSavedTask(context.Background(), ids["状态任务"], false)
	if err != nil || res.Result != "first_run" || res.Pushed {
		t.Fatalf("首次运行预期 first_run 且不推送，实际: %+v err=%v", res, err)
	}
	if fake.uniqueCount != 0 {
		t.Fatalf("首次基线不应推送，远端收到 %d 条", fake.uniqueCount)
	}

	// 2. 更新参数 ver=v2，模拟“远端已收到但响应失败”（mode=2） -> 本地基线不推进
	cfgWriteV2 := strings.Replace(cfgYAML, "ver: v1", "ver: v2", 1)
	writeFile(t, cfgPath, cfgWriteV2, 0o600)
	fake.mode = 2
	// 重新同步到当前打开的库
	eng2Cfg, _ := LoadConfig(cfgPath)
	ids, err = syncToStore(eng2Cfg, st, eng)
	if err != nil {
		t.Fatal(err)
	}
	res, err = eng.RunSavedTask(context.Background(), ids["状态任务"], false)
	if err != nil || res.OK || res.Result != "error" {
		t.Fatalf("远端 500 应返回 error，实际: %+v err=%v", res, err)
	}
	taskAfterFail, _ := st.GetPullTask(ids["状态任务"])
	if taskAfterFail.LastVersion != "v1" {
		t.Fatalf("推送失败后 last_version 不应改变，实际为 %q", taskAfterFail.LastVersion)
	}
	if len(fake.keys) != 1 {
		t.Fatalf("应已发出 1 次推送请求，实际 %d", len(fake.keys))
	}
	keyFirstTry := fake.keys[0]

	// 3. 恢复正常后重试：幂等键必须与上次完全一致，远端按幂等键去重只算 1 条，成功后基线推进到 v2
	fake.mode = 0
	res, err = eng.RunSavedTask(context.Background(), ids["状态任务"], false)
	if err != nil || !res.OK || !res.Pushed || res.Result != "new_version" {
		t.Fatalf("重试应推送成功，实际: %+v err=%v", res, err)
	}
	if len(fake.keys) != 2 || fake.keys[1] != keyFirstTry {
		t.Fatalf("重试幂等键未保持稳定: keys=%v", fake.keys)
	}
	if fake.uniqueCount != 1 {
		t.Fatalf("远端去重后应只有 1 条独立消息，实际 %d", fake.uniqueCount)
	}
	if task, _ := st.GetPullTask(ids["状态任务"]); task.LastVersion != "v2" {
		t.Fatalf("推送成功后基线应推进到 v2，实际 %q", task.LastVersion)
	}

	// 4. 关闭并重开本地状态库 + 更新模板文件内容：任务 ID 与基线保留，模板更新生效
	firstTaskID := ids["状态任务"]
	st.Close()
	updatedYAML := strings.Replace(testScriptYAML, `"正文 "`, `"新正文 "`, 1)
	writeFile(t, tplPath, updatedYAML, 0o600)
	st2, eng2, ids2, _ := openAndSync()
	defer st2.Close()
	if ids2["状态任务"] != firstTaskID {
		t.Fatalf("重启同步后任务 ID 发生变化: %d -> %d", firstTaskID, ids2["状态任务"])
	}
	if task, _ := st2.GetPullTask(ids2["状态任务"]); task.LastVersion != "v2" {
		t.Fatalf("重启后基线丢失: %q", task.LastVersion)
	}
	// 预览（TestSavedTask）不推送、不改基线
	taskForTest, _ := st2.GetPullTask(ids2["状态任务"])
	preview := eng2.TestSavedTask(context.Background(), taskForTest, nil, nil, false)
	if !preview.OK || preview.Pushed || !strings.Contains(preview.Body, "新正文") {
		t.Fatalf("模板更新或预览异常: %+v", preview)
	}
	fake.mu.Lock()
	reqBefore := len(fake.keys)
	fake.mu.Unlock()
	if task, _ := st2.GetPullTask(ids2["状态任务"]); task.LastVersion != "v2" {
		t.Fatalf("预览不应修改基线，实际 %q", task.LastVersion)
	}

	// 5. 从配置移除任务后同步：本地幽灵任务与孤儿模板被清理
	cleanCfg, _ := LoadConfig(cfgPath)
	cleanCfg.Tasks = []TaskConfig{}
	if _, err := syncToStore(cleanCfg, st2, eng2); err != nil {
		t.Fatal(err)
	}
	if list, _ := st2.ListPullTasks(); len(list) != 0 {
		t.Fatalf("移除配置后本地仍残留 %d 个任务", len(list))
	}
	if list, _ := st2.ListPullSources(); len(list) != 0 {
		t.Fatalf("移除配置后本地仍残留 %d 个源模板", len(list))
	}
	fake.mu.Lock()
	if fake.failAuth || len(fake.keys) != reqBefore {
		t.Fatalf("预览或清理阶段发生了意外请求/鉴权失败: auth=%v reqs=%d/%d", fake.failAuth, len(fake.keys), reqBefore)
	}
	fake.mu.Unlock()
}
