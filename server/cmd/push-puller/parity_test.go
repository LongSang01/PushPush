package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"pushpush/internal/pull"
	"pushpush/internal/store"
)

const parityTemplateYAML = `version: 1
name: 通用发布通知
type: script
script: |
  var v = "v2.3.4";
  return { tag_name: v, note: "更新说明-" + ctx.params.channel + "-" + ctx.auth_token };
extract:
  version: { json: tag_name }
  note: { json: note }
output:
  title: "{{ params.channel }} 发布 {{ version }}"
  body: "{{ note }}"
  click_url: "https://example.com/release/{{ version }}"
  priority: 4
  tag: "rel-{{ params.channel }}"
`

func TestTemplateParityWithServerEngine(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "tpl.yaml"), parityTemplateYAML, 0o600)
	cfgYAML := `remote:
  url: https://push.example.com
  api_key: sk_live_parity_test_key
data_dir: ./state
tasks:
  - name: 对齐测试
    template_file: tpl.yaml
    params:
      channel: stable
    auth_token: token-xyz
`
	cfgPath := filepath.Join(dir, "puller.yml")
	writeFile(t, cfgPath, cfgYAML, 0o600)
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig 失败: %v", err)
	}
	if cfg.Tasks[0].Cron != "0 9 * * *" {
		t.Fatalf("默认 cron 应与服务端一致为 0 9 * * *，实际 %q", cfg.Tasks[0].Cron)
	}

	st, err := store.OpenStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var pushedCalls int
	var lastTitle, lastBody string
	eng := pull.NewEngine(st, nil, func(_ []int64, title, body, _, _ string, _ int, _ string) error {
		pushedCalls++
		lastTitle, lastBody = title, body
		return nil
	})
	eng.TokenDecoder = tokenDecoderFor(cfg.SecretKey)
	ids, err := syncToStore(cfg, st, eng)
	if err != nil {
		t.Fatal(err)
	}
	task, _ := st.GetPullTask(ids["对齐测试"])

	// 服务端后台「预览」路径：PreviewTemplate（传入明文参数与 Token）
	_, strParams, _ := pull.ParamsFromAny(map[string]any{"channel": "stable"})
	srvPreview := eng.PreviewTemplate(context.Background(), parityTemplateYAML, strParams, "token-xyz", task.RateGroupID, "")

	// puller 的 -test 路径：TestSavedTask(push=false)
	pullerPreview := eng.TestSavedTask(context.Background(), task, nil, nil, false)

	if srvPreview.Result != pullerPreview.Result || srvPreview.OK != pullerPreview.OK ||
		srvPreview.Version != pullerPreview.Version || srvPreview.Title != pullerPreview.Title ||
		srvPreview.Body != pullerPreview.Body || srvPreview.Tag != pullerPreview.Tag ||
		srvPreview.ClickURL != pullerPreview.ClickURL || srvPreview.Priority != pullerPreview.Priority {
		t.Fatalf("预览结果不一致：\nserver=%+v\npuller=%+v", srvPreview, pullerPreview)
	}
	if !strings.Contains(pullerPreview.Body, "token-xyz") {
		t.Fatalf("加密存储的 Token 未在模板渲染中正确还原: %s", pullerPreview.Body)
	}
	if pushedCalls != 0 {
		t.Fatalf("预览不应触发推送回调，实际 %d 次", pushedCalls)
	}

	// 与服务端一致的「测试推送」push=true：强推一条但不改变基线
	tp := eng.TestSavedTask(context.Background(), task, nil, nil, true)
	if !tp.OK || tp.Result != "test_push" || !tp.Pushed || pushedCalls != 1 {
		t.Fatalf("测试推送行为异常: %+v calls=%d", tp, pushedCalls)
	}
	if lastTitle != pullerPreview.Title || lastBody != pullerPreview.Body {
		t.Fatalf("测试推送内容与预览不一致: %q / %q", lastTitle, lastBody)
	}
	after, _ := st.GetPullTask(ids["对齐测试"])
	if after.LastVersion != "" {
		t.Fatalf("测试推送不应修改正式版本基线，实际 %q", after.LastVersion)
	}

	// 校验规则与服务端一致
	badCases := map[string]string{
		"参数名非法":   strings.Replace(cfgYAML, "channel: stable", "'9bad': x", 1),
		"参数值超长":   strings.Replace(cfgYAML, "channel: stable", fmt.Sprintf("a: %q", strings.Repeat("x", 2049)), 1),
		"Token超长": strings.Replace(cfgYAML, "auth_token: token-xyz", "auth_token: "+strings.Repeat("t", 513), 1),
	}
	manyParams := make([]string, 33)
	for i := range manyParams {
		manyParams[i] = fmt.Sprintf("      k%d: v", i)
	}
	badCases["参数超32个"] = strings.Replace(cfgYAML, "      channel: stable", strings.Join(manyParams, "\n"), 1)
	for name, content := range badCases {
		p := filepath.Join(dir, "bad_"+name+".yml")
		writeFile(t, p, content, 0o600)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("预期 %q 配置被拒绝，但通过了", name)
		}
	}

	// cron 空白规范化
	normYAML := strings.Replace(cfgYAML, "    template_file: tpl.yaml", "    template_file: tpl.yaml\n    cron: \"  */15   * * * * \"", 1)
	p := filepath.Join(dir, "norm.yml")
	writeFile(t, p, normYAML, 0o600)
	ncfg, err := LoadConfig(p)
	if err != nil || ncfg.Tasks[0].Cron != "*/15 * * * *" {
		t.Fatalf("cron 规范化失败: %+v %v", ncfg, err)
	}
}
