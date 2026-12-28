package pull

import (
	"net/http"
	"strings"
	"testing"
)

func TestRenderExtractRegexTemplateVars(t *testing.T) {
	yml := `
name: apk 通用
request:
  url: "https://example.com"
extract:
  version: { json: tag_name }
  apk: { regex: "{{ params.pattern }}", from: urls }
  urls: { json: "assets.#.browser_download_url" }
output:
  title: t
`
	tpl, err := ParseTemplate(yml)
	if err != nil {
		t.Fatalf("含模板变量的正则应通过静态校验: %v", err)
	}

	// 模拟 engine.go 中的渲染逻辑
	params := map[string]string{"pattern": `https://[^\s"]+/v2rayNG_[0-9.]+_arm64-v8a\.apk`}
	renderedExtract := make(map[string]ExtractSpec, len(tpl.Extract))
	for k, s := range tpl.Extract {
		if s.Regex != "" && strings.Contains(s.Regex, "{{") {
			v, err := tpl.renderTemplate(s.Regex, params, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			s.Regex = v
		}
		renderedExtract[k] = s
	}
	clone := *tpl
	clone.Extract = renderedExtract

	body := []byte(`{"tag_name":"v1.2.3","assets":[{"browser_download_url":"https://github.com/a/b/releases/download/v1.2.3/other.apk"},{"browser_download_url":"https://github.com/a/b/releases/download/v1.2.3/v2rayNG_1.2.3_arm64-v8a.apk"},{"browser_download_url":"https://github.com/a/b/releases/download/v1.2.3/v2rayNG_1.2.3_arm64-v8a-fdroid.apk"}]}`)
	got, err := applyExtract(&clone, body, http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	if got["version"] != "v1.2.3" || got["apk"] != "https://github.com/a/b/releases/download/v1.2.3/v2rayNG_1.2.3_arm64-v8a.apk" {
		t.Fatalf("参数化正则提取错误: %#v", got)
	}

	// 非法参数正则返回错误而非 panic
	badParams := map[string]string{"pattern": "([invalid"}
	v, _ := tpl.renderTemplate("{{ params.pattern }}", badParams, "", nil)
	clone.Extract = map[string]ExtractSpec{"version": {Regex: v}}
	if _, err := applyExtract(&clone, []byte(`x`), http.Header{}); err == nil {
		t.Fatal("非法参数正则应返回错误")
	}
}
