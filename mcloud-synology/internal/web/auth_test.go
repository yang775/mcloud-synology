package web

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"mcloudsnc/internal/config"
)

// newAuthTestServer 造一个还没初始化账号的服务。
func newAuthTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	return &Server{cfg: cfg, log: log.New(io.Discard, "", 0)}
}

func postJSON(t *testing.T, h http.Handler, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthSetupLoginFlow(t *testing.T) {
	s := newAuthTestServer(t)

	// 未初始化 + 未登录：state 要如实报告，保护接口要 401
	req := httptest.NewRequest("GET", "/api/auth/state", nil)
	rec := httptest.NewRecorder()
	s.handleAuthState(rec, req)
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st["initialized"] != false || st["authed"] != false {
		t.Fatalf("初始状态不对: %v", st)
	}

	// 密码太短要拒绝
	if r := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthSetup)), "/api/auth/setup", `{"user":"admin","pass":"123"}`, nil); r.Code != 400 {
		t.Fatalf("短密码应 400，实际 %d", r.Code)
	}

	// 正常初始化，回一个 cookie
	rec = postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthSetup)), "/api/auth/setup", `{"user":"admin","pass":"secret123"}`, nil)
	if rec.Code != 200 {
		t.Fatalf("初始化失败 %d: %s", rec.Code, rec.Body.String())
	}
	var ck *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessCookie {
			ck = c
		}
	}
	if ck == nil {
		t.Fatal("初始化后应下发会话 cookie")
	}
	if s.currentUser(&http.Request{Header: http.Header{"Cookie": []string{sessCookie + "=" + ck.Value}}}) != "admin" {
		t.Fatal("cookie 应被识别为 admin")
	}

	// 已初始化后再调 setup 应 409
	if r := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthSetup)), "/api/auth/setup", `{"user":"x","pass":"abcdef"}`, nil); r.Code != 409 {
		t.Fatalf("重复初始化应 409，实际 %d", r.Code)
	}

	// 保护接口：无 cookie 401，有 cookie 放行
	guard := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	if r := postJSON(t, guard, "/api/sync", `{}`, nil); r.Code != 401 {
		t.Fatalf("未登录访问 /api/sync 应 401，实际 %d", r.Code)
	}
	if r := postJSON(t, guard, "/api/sync", `{}`, ck); r.Code != 200 {
		t.Fatalf("带 cookie 应放行，实际 %d", r.Code)
	}
	// /api/auth/state 与静态资源不拦
	if r := postJSON(t, guard, "/api/auth/state", ``, nil); r.Code != 200 {
		t.Fatalf("auth/state 应免登录，实际 %d", r.Code)
	}

	// 登录：密码错 401，对了给 cookie
	if r := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthLogin)), "/api/auth/login", `{"user":"admin","pass":"nope"}`, nil); r.Code != 401 {
		t.Fatalf("错密码应 401，实际 %d", r.Code)
	}
	if r := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthLogin)), "/api/auth/login", `{"user":"admin","pass":"secret123"}`, nil); r.Code != 200 {
		t.Fatalf("正确密码应 200，实际 %d: %s", r.Code, r.Body.String())
	}
}

func TestAuthChangePasswordKicksOthers(t *testing.T) {
	s := newAuthTestServer(t)
	rec := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthSetup)), "/api/auth/setup", `{"user":"admin","pass":"secret123"}`, nil)
	var ck *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessCookie {
			ck = c
		}
	}
	oldKey := s.cfg.Snapshot().SessionKey

	// 旧密码不对不能改
	if r := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthAccount)), "/api/auth/account", `{"oldPass":"bad","newPass":"newsecret"}`, ck); r.Code != 403 {
		t.Fatalf("旧密码错应 403，实际 %d", r.Code)
	}

	rec = postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthAccount)), "/api/auth/account", `{"oldPass":"secret123","newPass":"newsecret"}`, ck)
	if rec.Code != 200 {
		t.Fatalf("改密码失败 %d: %s", rec.Code, rec.Body.String())
	}
	if s.cfg.Snapshot().SessionKey == oldKey {
		t.Fatal("改密码后应换会话密钥，让其他浏览器下线")
	}
	// 老 cookie 失效，新密码可登录
	hdr := &http.Request{Header: http.Header{"Cookie": []string{sessCookie + "=" + ck.Value}}}
	if s.currentUser(hdr) != "" {
		t.Fatal("旧 cookie 应该失效")
	}
	if r := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthLogin)), "/api/auth/login", `{"user":"admin","pass":"newsecret"}`, nil); r.Code != 200 {
		t.Fatalf("新密码应能登录，实际 %d", r.Code)
	}
	if r := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthLogin)), "/api/auth/login", `{"user":"admin","pass":"secret123"}`, nil); r.Code != 401 {
		t.Fatalf("旧密码应失效，实际 %d", r.Code)
	}
}

func TestAuthRenameUser(t *testing.T) {
	s := newAuthTestServer(t)
	rec := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthSetup)), "/api/auth/setup", `{"user":"admin","pass":"secret123"}`, nil)
	var ck *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessCookie {
			ck = c
		}
	}
	r := postJSON(t, s.requireAuth(http.HandlerFunc(s.handleAuthAccount)), "/api/auth/account", `{"oldPass":"secret123","username":"ops"}`, ck)
	if r.Code != 200 {
		t.Fatalf("改用户名失败 %d: %s", r.Code, r.Body.String())
	}
	if s.cfg.Snapshot().AuthUser != "ops" {
		t.Fatal("用户名应已更新")
	}
	if s.verifyAccount("admin", "secret123") {
		t.Fatal("旧用户名不应再能登录")
	}
	if !s.verifyAccount("ops", "secret123") {
		t.Fatal("新用户名应能登录")
	}
}

func TestAuthStateUnauthorizedJSON(t *testing.T) {
	s := newAuthTestServer(t)
	s.cfg.Update(func(c *config.Config) { c.AuthHash = hashPassword("secret123") })
	guard := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	rec := postJSON(t, guard, "/api/tasks", `{}`, nil)
	if rec.Code != 401 {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "needLogin") {
		t.Fatalf("401 响应要带 needLogin 标记，前端才知道弹登录框: %s", rec.Body.String())
	}
}