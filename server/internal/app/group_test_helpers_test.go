package app

import (
	"net/http"
	"testing"
)

func defaultGroupFromList(t *testing.T, admin *testClient, prefix string) int64 {
	t.Helper()
	res := admin.mustOK("GET", prefix+"/admin/api/groups", nil, http.StatusOK)
	items, ok := res["items"].([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("分组列表为空: %v", res)
	}
	for _, it := range items {
		m, _ := it.(map[string]any)
		if m["is_default"] == true {
			return int64(m["id"].(float64))
		}
	}
	m, _ := items[0].(map[string]any)
	return int64(m["id"].(float64))
}

func srvDefaultGroupID(t *testing.T, srv *Server) int64 {
	t.Helper()
	id := srv.defaultGroupID()
	if id == 0 {
		t.Fatal("默认分组不存在")
	}
	return id
}
