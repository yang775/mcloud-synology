package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"mcloudsnc/internal/config"
)

// 页面自身的访问账号：DSM 套件中心点「打开」后先要过这一关，
// WebDAV 也用同一套账号密码（Basic 认证），省得两处维护。
const (
	sessCookie = "mcsid"
	sessTTL    = 7 * 24 * time.Hour
	hashIter   = 60000 // 迭代 sha256 次数，故意慢一点，挡住离线爆破
	minPassLen = 6
)

// hashPassword 生成 v1$迭代次数$盐$摘要 形式的可存储串。
func hashPassword(pass string) string {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		// 极端情况下也不要用固定盐，退化成时间戳盐
		for i := range salt {
			salt[i] = byte(time.Now().UnixNano() >> (i % 8))
		}
	}
	sum := derive(pass, salt, hashIter)
	return "v1$" + strconv.Itoa(hashIter) + "$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(sum)
}

func derive(pass string, salt []byte, iter int) []byte {
	h := sha256.New()
	h.Write(salt)
	h.Write([]byte(pass))
	sum := h.Sum(nil)
	for i := 1; i < iter; i++ {
		h.Reset()
		h.Write(sum)
		h.Write(salt)
		h.Write([]byte(pass))
		sum = h.Sum(nil)
	}
	return sum
}

// checkPassword 校验明文密码与存储串是否匹配。
func checkPassword(stored, pass string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "v1" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 || iter > 1000000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil {
		return false
	}
	got := derive(pass, salt, iter)
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ---------- 会话：无状态签名 cookie，重启服务不用重新登录 ----------

func newSessionKey() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", 64)
	}
	return hex.EncodeToString(b)
}

func (s *Server) sessionKey() string {
	c := s.cfg.Snapshot()
	if c.SessionKey != "" {
		return c.SessionKey
	}
	key := newSessionKey()
	s.cfg.Update(func(cfg *config.Config) { cfg.SessionKey = key })
	_ = s.cfg.Save()
	return key
}

// makeToken 生成 user|过期时间|签名。
func (s *Server) makeToken(user string) string {
	exp := time.Now().Add(sessTTL).Unix()
	payload := user + "|" + strconv.FormatInt(exp, 10)
	mac := hmac.New(sha256.New, []byte(s.sessionKey()))
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + sig
}

// parseToken 校验签名与有效期，返回用户名。
func (s *Server) parseToken(tok string) (string, bool) {
	dot := strings.LastIndexByte(tok, '.')
	if dot <= 0 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(tok[:dot])
	if err != nil {
		return "", false
	}
	sig, err := base64.RawURLEncoding.DecodeString(tok[dot+1:])
	if err != nil {
		return "", false
	}
	payload := string(raw)
	mac := hmac.New(sha256.New, []byte(s.sessionKey()))
	mac.Write([]byte(payload))
	if subtle.ConstantTimeCompare(mac.Sum(nil), sig) != 1 {
		return "", false
	}
	bar := strings.LastIndexByte(payload, '|')
	if bar <= 0 {
		return "", false
	}
	exp, err := strconv.ParseInt(payload[bar+1:], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return "", false
	}
	return payload[:bar], true
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, user string) {
	ck := &http.Cookie{
		Name:     sessCookie,
		Value:    s.makeToken(user),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().Add(sessTTL),
		MaxAge:   int(sessTTL.Seconds()),
	}
	if r.TLS != nil {
		ck.Secure = true
	}
	http.SetCookie(w, ck)
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessCookie, Value: "", Path: "/", HttpOnly: true, MaxAge: -1})
}

// currentUser 返回当前请求已登录的账号，未登录返回空。
func (s *Server) currentUser(r *http.Request) string {
	ck, err := r.Cookie(sessCookie)
	if err != nil || ck.Value == "" {
		return ""
	}
	user, ok := s.parseToken(ck.Value)
	if !ok {
		return ""
	}
	c := s.cfg.Snapshot()
	if c.AuthUser == "" || !strings.EqualFold(user, c.AuthUser) {
		return ""
	}
	return user
}

// verifyAccount 同时用于页面登录与 WebDAV Basic 认证。
func (s *Server) verifyAccount(user, pass string) bool {
	c := s.cfg.Snapshot()
	if c.AuthHash == "" || c.AuthUser == "" {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(user), c.AuthUser) {
		// 用户名错了也跑一遍校验，避免用响应时间区分
		checkPassword(c.AuthHash, pass+"\x00x")
		return false
	}
	return checkPassword(c.AuthHash, pass)
}

// ---------- 登录失败限速 ----------

type failRec struct {
	count int
	until time.Time
}

var loginGuard = struct {
	mu sync.Mutex
	m  map[string]*failRec
}{m: map[string]*failRec{}}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// tooManyFails 五分钟内错 8 次就锁 5 分钟，够挡住脚本爆破又不烦人。
func tooManyFails(ip string) (bool, int) {
	loginGuard.mu.Lock()
	defer loginGuard.mu.Unlock()
	r := loginGuard.m[ip]
	if r == nil {
		return false, 0
	}
	if time.Now().Before(r.until) {
		return true, int(time.Until(r.until).Seconds()) + 1
	}
	return false, 0
}

func noteFail(ip string) {
	loginGuard.mu.Lock()
	defer loginGuard.mu.Unlock()
	r := loginGuard.m[ip]
	if r == nil {
		r = &failRec{}
		loginGuard.m[ip] = r
	}
	if time.Now().After(r.until) && r.count >= 8 {
		r.count = 0
	}
	r.count++
	if r.count >= 8 {
		r.until = time.Now().Add(5 * time.Minute)
		r.count = 0
	}
}

func clearFails(ip string) {
	loginGuard.mu.Lock()
	defer loginGuard.mu.Unlock()
	delete(loginGuard.m, ip)
}

// ---------- 中间件 ----------

// requireAuth 只拦 API：静态资源要能加载出登录页，/dav 自己走 Basic 认证。
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if !strings.HasPrefix(p, "/api/") || isOpenAPI(p) || strings.HasPrefix(p, davPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		if s.currentUser(r) == "" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":     "需要登录",
				"needLogin": true,
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isOpenAPI(p string) bool {
	switch p {
	case "/api/auth/state", "/api/auth/login", "/api/auth/setup", "/api/auth/logout":
		return true
	}
	return false
}

// ---------- handlers ----------

// handleAuthState 告诉前端：要不要先设密码、当前有没有登录。
func (s *Server) handleAuthState(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Snapshot()
	authed := s.currentUser(r) != ""
	user := ""
	if authed {
		user = c.AuthUser // 未登录时不暴露账号名
	}
	writeJSON(w, map[string]any{
		"initialized": c.AuthHash != "",
		"authed":      authed,
		"user":        user,
		"dataDir":     c.DataDir,
	})
}

type credBody struct {
	User     string `json:"user"`
	Pass     string `json:"pass"`
	OldPass  string `json:"oldPass"`
	NewPass  string `json:"newPass"`
	Username string `json:"username"`
}

// handleAuthSetup 首次初始化账号，只允许在还没设密码时调用。
func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	if s.cfg.Snapshot().AuthHash != "" {
		writeErr(w, http.StatusConflict, "账号已经初始化过，请直接登录")
		return
	}
	var b credBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	user := strings.TrimSpace(b.User)
	if user == "" {
		user = "admin"
	}
	if len([]rune(b.Pass)) < minPassLen {
		writeErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	hash := hashPassword(b.Pass)
	key := s.sessionKey()
	s.cfg.Update(func(cfg *config.Config) {
		cfg.AuthUser = user
		cfg.AuthHash = hash
		cfg.SessionKey = key
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, http.StatusInternalServerError, "写入配置失败："+err.Error())
		return
	}
	s.log.Printf("已设置页面访问账号：%s（WebDAV 使用同一账号）", user)
	s.setSessionCookie(w, r, user)
	writeJSON(w, map[string]any{"ok": true, "user": user})
}

// handleAuthLogin 页面登录。
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	ip := clientIP(r)
	if locked, wait := tooManyFails(ip); locked {
		writeErr(w, http.StatusTooManyRequests, "密码错太多次了，"+strconv.Itoa(wait)+" 秒后再试")
		return
	}
	var b credBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	if !s.verifyAccount(b.User, b.Pass) {
		noteFail(ip)
		s.log.Printf("页面登录失败：账号 %q 来自 %s", b.User, ip)
		writeErr(w, http.StatusUnauthorized, "用户名或密码不对")
		return
	}
	clearFails(ip)
	c := s.cfg.Snapshot()
	s.setSessionCookie(w, r, c.AuthUser)
	writeJSON(w, map[string]any{"ok": true, "user": c.AuthUser})
}

// handleAuthLogout 清 cookie（无状态会话，别的浏览器不受影响）。
func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	s.clearSessionCookie(w)
	writeJSON(w, map[string]any{"ok": true})
}

// handleAuthAccount 改用户名 / 改密码，都要验旧密码；改完换会话密钥，其他浏览器下线。
func (s *Server) handleAuthAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	cur := s.currentUser(r)
	if cur == "" {
		writeErr(w, http.StatusUnauthorized, "需要登录")
		return
	}
	var b credBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	c := s.cfg.Snapshot()
	if !checkPassword(c.AuthHash, b.OldPass) {
		writeErr(w, http.StatusForbidden, "当前密码不对")
		return
	}
	newUser := strings.TrimSpace(b.Username)
	newPass := b.NewPass
	if newUser == "" && newPass == "" {
		writeErr(w, http.StatusBadRequest, "没有要修改的内容")
		return
	}
	if newPass != "" && len([]rune(newPass)) < minPassLen {
		writeErr(w, http.StatusBadRequest, "新密码至少 6 位")
		return
	}
	hash := c.AuthHash
	if newPass != "" {
		hash = hashPassword(newPass)
	}
	if newUser == "" {
		newUser = c.AuthUser
	}
	key := newSessionKey()
	s.cfg.Update(func(cfg *config.Config) {
		cfg.AuthUser = newUser
		cfg.AuthHash = hash
		cfg.SessionKey = key
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, http.StatusInternalServerError, "写入配置失败："+err.Error())
		return
	}
	if newPass != "" {
		s.log.Printf("页面访问密码已修改（账号 %s），其他已登录浏览器将退出", newUser)
	} else {
		s.log.Printf("页面访问账号已改名为 %s", newUser)
	}
	s.setSessionCookie(w, r, newUser)
	writeJSON(w, map[string]any{"ok": true, "user": newUser})
}
