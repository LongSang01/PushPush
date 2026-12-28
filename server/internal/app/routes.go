package app

import "net/http"

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.handleHealthz)

	// 公开 API（密钥与设备严格分离）
	mux.Handle("POST /v1/send", s.requireAPIKey(http.HandlerFunc(s.handleSend)))
	mux.Handle("GET /v1/sync", s.requireDevice(http.HandlerFunc(s.handleSync)))
	mux.Handle("POST /v1/ack", s.requireDevice(http.HandlerFunc(s.handleHTTPAck)))
	mux.HandleFunc("POST /v1/pair", s.handlePair)
	mux.Handle("GET /v1/ws", s.requireDevice(s.hub))

	// 管理端公开接口（带速率限制与同源校验，无需会话 CSRF Token）
	mux.HandleFunc("GET /admin/api/setup/status", s.handleAdminSetupStatus)
	mux.Handle("POST /admin/api/setup", s.adminOriginCheck(http.HandlerFunc(s.handleAdminSetup)))
	mux.Handle("POST /admin/api/login", s.adminOriginCheck(http.HandlerFunc(s.handleAdminLogin)))

	// 管理端受保护接口（Session Cookie + CSRF）
	protected := http.NewServeMux()
	protected.HandleFunc("POST /admin/api/logout", s.handleAdminLogout)
	protected.HandleFunc("GET /admin/api/session", s.handleAdminSession)
	protected.HandleFunc("GET /admin/api/dashboard", s.handleDashboard)
	protected.HandleFunc("GET /admin/api/events", s.handleSSE)

	protected.HandleFunc("GET /admin/api/messages", s.handleListMessages)
	protected.HandleFunc("GET /admin/api/messages/{seq}", s.handleMessageDetail)
	protected.HandleFunc("POST /admin/api/test-send", s.handleTestSend)

	protected.HandleFunc("GET /admin/api/keys", s.handleListKeys)
	protected.HandleFunc("POST /admin/api/keys", s.handleCreateKey)
	protected.HandleFunc("POST /admin/api/keys/{id}/update", s.handleUpdateKey)
	protected.HandleFunc("POST /admin/api/keys/{id}/delete", s.handleDeleteKey)

	protected.HandleFunc("GET /admin/api/groups", s.handleListGroups)
	protected.HandleFunc("POST /admin/api/groups", s.handleCreateGroup)
	protected.HandleFunc("POST /admin/api/groups/{id}/update", s.handleUpdateGroup)
	protected.HandleFunc("POST /admin/api/groups/{id}/delete", s.handleDeleteGroup)

	protected.HandleFunc("GET /admin/api/devices", s.handleListDevices)
	protected.HandleFunc("POST /admin/api/devices/pairing", s.handleNewPairing)
	protected.HandleFunc("POST /admin/api/devices/{id}/update", s.handleUpdateDevice)
	protected.HandleFunc("POST /admin/api/devices/{id}/delete", s.handleDeleteDevice)

	protected.HandleFunc("GET /admin/api/settings", s.handleGetSettings)
	protected.HandleFunc("POST /admin/api/settings/save", s.handleSaveSettings)
	protected.HandleFunc("POST /admin/api/password", s.handleChangePassword)
	protected.HandleFunc("POST /admin/api/totp/start", s.handleTOTPStart)
	protected.HandleFunc("POST /admin/api/totp/enable", s.handleTOTPEnable)
	protected.HandleFunc("POST /admin/api/totp/disable", s.handleTOTPDisable)
	protected.HandleFunc("POST /admin/api/sessions/revoke-all", s.handleRevokeAllSessions)

	protected.HandleFunc("GET /admin/api/cert", s.handleCertInfo)
	protected.HandleFunc("POST /admin/api/cert/reload", s.handleCertReload)
	protected.HandleFunc("GET /admin/api/audit", s.handleAuditList)

	// 定时拉取订阅
	protected.HandleFunc("GET /admin/api/pull/tasks", s.handlePullListTasks)
	protected.HandleFunc("POST /admin/api/pull/tasks", s.handlePullCreateTask)
	protected.HandleFunc("POST /admin/api/pull/tasks/{id}/update", s.handlePullUpdateTask)
	protected.HandleFunc("POST /admin/api/pull/tasks/{id}/delete", s.handlePullDeleteTask)
	protected.HandleFunc("POST /admin/api/pull/tasks/{id}/run", s.handlePullRunTask)
	protected.HandleFunc("POST /admin/api/pull/tasks/{id}/test", s.handlePullTestTask)
	protected.HandleFunc("GET /admin/api/pull/tasks/{id}/runs", s.handlePullTaskRuns)

	protected.HandleFunc("GET /admin/api/pull/groups", s.handlePullListGroups)
	protected.HandleFunc("POST /admin/api/pull/groups", s.handlePullCreateGroup)
	protected.HandleFunc("POST /admin/api/pull/groups/{id}/update", s.handlePullUpdateGroup)
	protected.HandleFunc("POST /admin/api/pull/groups/{id}/delete", s.handlePullDeleteGroup)
	protected.HandleFunc("POST /admin/api/pull/groups/{id}/clear-cooldown", s.handlePullClearGroupCooldown)

	protected.HandleFunc("GET /admin/api/pull/sources", s.handlePullListSources)
	protected.HandleFunc("POST /admin/api/pull/sources", s.handlePullCreateSource)
	protected.HandleFunc("POST /admin/api/pull/sources/{id}/update", s.handlePullUpdateSource)
	protected.HandleFunc("POST /admin/api/pull/sources/{id}/delete", s.handlePullDeleteSource)
	protected.HandleFunc("POST /admin/api/pull/preview", s.handlePullPreview)

	mux.Handle("/admin/api/", s.adminOriginCheck(s.requireAdmin(protected)))

	// 管理端静态 SPA
	mux.HandleFunc("/admin", s.handleAdminStatic)
	mux.HandleFunc("/admin/", s.handleAdminStatic)

	return mux
}
