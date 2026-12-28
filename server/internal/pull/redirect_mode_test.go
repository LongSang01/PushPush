package pull

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNoRedirectExtractsLocationHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases/latest" {
			w.Header().Set("Location", "/releases/tag/v1.2.3")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"tag_name":"v1.2.3"}`))
	}))
	defer srv.Close()

	yml := `
name: redirect check
request:
  method: HEAD
  url: "` + srv.URL + `/releases/latest"
  allow_http: true
  no_redirect: true
match:
  status: [302]
extract:
  location: { header: "Location" }
  version:
    from: location
    regex: '/releases/tag/([^"/?#]+)'
compare:
  mode: change
output:
  title: t
`
	tpl, err := ParseTemplate(yml)
	if err != nil {
		t.Fatal(err)
	}
	c := newSSRFClient(nil)
	defer c.close()

	res, err := c.fetch(context.Background(), tpl, nil, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != http.StatusFound {
		t.Fatalf("no_redirect 应返回 302，实际 %d", res.Status)
	}
	fields, err := applyExtract(tpl, res.Body, res.Headers)
	if err != nil {
		t.Fatal(err)
	}
	if fields["version"] != "v1.2.3" || fields["location"] != "/releases/tag/v1.2.3" {
		t.Fatalf("Location 提取错误: %#v", fields)
	}

	// 默认（no_redirect 未写）仍跟随重定向到 200
	followYML := "name: follow\nrequest:\n  method: GET\n  url: \"" + srv.URL + "/releases/latest\"\n  allow_http: true\nextract:\n  version: { json: tag_name }\n"
	ftpl, err := ParseTemplate(followYML)
	if err != nil {
		t.Fatal(err)
	}
	fres, err := c.fetch(context.Background(), ftpl, nil, "", "", "")
	if err != nil || fres.Status != http.StatusOK {
		t.Fatalf("默认应跟随 302 到 200: status=%v err=%v", fres, err)
	}
}
