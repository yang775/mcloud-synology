package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
	syncer "mcloudsnc/internal/sync"
)

//go:embed assets
var assets embed.FS

// StatePath 是运行期实际使用的状态目录（可能因权限问题回退过），由 main 写入。
var StatePath = ""

// Version 由 main 在启动时写入，页面页脚与 /api/status 会显示。
var Version = "dev"

// RingBuffer 保存最近的日志，供页面轮询展示。
type RingBuffer struct {
	mu    sync.Mutex
	lines []string
	max   int
	subs  []chan string
}

// NewRing 创建日志环。
func NewRing(max int) *RingBuffer { return &RingBuffer{max: max} }

// Write 实现 io.Writer。
func (r *RingBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line == "" {
			continue
		}
		r.lines = append(r.lines, time.Now().Format("01-02 15:04:05")+"  "+line)
	}
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
	return len(p), nil
}

// Lines 返回最近 n 行。
func (r *RingBuffer) Lines(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n <= 0 || n > len(r.lines) {
		n = len(r.lines)
	}
	out := make([]string, n)
	copy(out, r.lines[len(r.lines)-n:])
	return out
}

// Server 提供配置与状态页面。
type Server struct {
	cfg  *config.Config
	eng  *syncer.Engine
	ring *RingBuffer
	log  *log.Logger
	mu   sync.Mutex
	last time.Time
	busy bool

	tlsMu  sync.Mutex
	tlsSrv *http.Server

	// 短信验证码会话：登录被拦下后暂存 random / recordID / 密码，校验时取回。
	smsMu   sync.Mutex
	smsSess map[string]*smsSession

	// WebDAV 热点缓存：目录列表 / 路径解析 / 下载直链
	davCache *davCache

	// WebDAV Basic 认证成功缓存：60,000 次迭代的密码校验太贵，
	// 连续 PROPFIND/HEAD/GET 不应每次重算；键里包含密码摘要，改密后自然失效。
	authMu sync.Mutex
	authOK map[string]time.Time
}

type smsSession struct {
	Account    string
	Random     string
	RecordID   string
	ProtectTyp int
	ExpireAt   time.Time
}

// NewServer 构造 HTTP 服务。
func NewServer(cfg *config.Config, eng *syncer.Engine, ring *RingBuffer, lg *log.Logger) *Server {
	return &Server{
		cfg: cfg, eng: eng, ring: ring, log: lg,
		smsSess:  make(map[string]*smsSession),
		davCache: newDAVCache(),
		authOK:   make(map[string]time.Time),
	}
}

// Handler 返回路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// 页面访问账号：DSM 点「打开」后先过这一关；WebDAV 复用同一套
	mux.HandleFunc("/api/auth/state", s.handleAuthState)
	mux.HandleFunc("/api/auth/setup", s.handleAuthSetup)
	mux.HandleFunc("/api/auth/login", s.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("/api/auth/account", s.handleAuthAccount)
	mux.HandleFunc("/api/status", s.status)
	mux.HandleFunc("/api/login", s.login)
	mux.HandleFunc("/api/captcha", s.captcha)
	mux.HandleFunc("/api/sms/send", s.smsSend)
	mux.HandleFunc("/api/sms/verify", s.smsVerify)
	mux.HandleFunc("/api/token", s.setToken)
	mux.HandleFunc("/api/token/export", s.handleTokenExport)
	mux.HandleFunc("/api/token/import", s.handleTokenImport)
	mux.HandleFunc("/api/logout", s.handleCloudLogout)
	mux.HandleFunc("/api/config", s.saveConfig)
	mux.HandleFunc("/api/sync", s.triggerSync)
	mux.HandleFunc("/api/sync/cancel", s.cancelSync)
	mux.HandleFunc("/api/logs", s.logs)
	mux.HandleFunc("/api/tasks", s.handleTasks)
	mux.HandleFunc("/api/fs/list", s.handleFSList)
	mux.HandleFunc("/api/account", s.handleAccount)
	mux.HandleFunc("/api/pair/map", s.handlePairMap)
	mux.HandleFunc("/api/dav", s.handleDAVConfig)
	// WebDAV 挂在 /dav 下：群晖 Cloud Sync 填 http://NAS:8199/dav 即可
	mux.Handle("/dav", newDAV(s))
	mux.Handle("/dav/", newDAV(s))
	mux.HandleFunc("/api/cloud/list", s.handleCloudList)
	mux.HandleFunc("/api/cloud/mkdir", s.handleCloudMkdir)
	mux.HandleFunc("/api/cloud/rename", s.handleCloudRename)
	mux.HandleFunc("/api/cloud/delete", s.handleCloudDelete)
	mux.HandleFunc("/api/cloud/resolve", s.handleCloudResolve)
	mux.HandleFunc("/api/cloud/move", s.handleCloudTransfer)
	mux.HandleFunc("/api/cloud/copy", s.handleCloudTransfer)
	mux.HandleFunc("/api/cloud/upload", s.handleCloudUpload)
	mux.HandleFunc("/api/cloud/download", s.handleCloudDownload)
	mux.HandleFunc("/api/cloud/recycle", s.handleRecycleList)
	mux.HandleFunc("/api/cloud/recycle/restore", s.handleRecycleRestore)
	mux.HandleFunc("/api/cloud/recycle/clear", s.handleRecycleClear)
	mux.HandleFunc("/api/cloud/bookmark", s.handleBookmarkList)
	mux.HandleFunc("/api/cloud/bookmark/set", s.handleBookmarkSet)
	mux.HandleFunc("/api/cloud/search", s.handleCloudSearch)
	mux.HandleFunc("/api/provision", s.handleProvision)
	mux.HandleFunc("/api/diag", s.handleDiag)
	mux.HandleFunc("/api/probe/upload", s.handleProbeUpload)
	mux.HandleFunc("/api/tls", s.handleTLSInfo)
	mux.HandleFunc("/api/tls/selfsigned", s.handleTLSSelfSigned)
	mux.HandleFunc("/api/tls/upload", s.handleTLSUpload)
	mux.HandleFunc("/api/tls/off", s.handleTLSOff)
	mux.HandleFunc("/api/tls/cert", s.handleTLSCert)

	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", http.FileServer(http.FS(sub)))
	// 先验登录，再过 CORS：未登录时 CORS 头也一并给上，前端能读懂 401
	return cors(s.requireAuth(mux))
}

// cors 允许 DSM 页面（:5000）跨端口调用本服务（:8199）。
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		// /dav 的 OPTIONS 是 WebDAV 能力探测，必须交给 dav handler 回 DAV 头，
		// 不能被这里的 CORS 预检直接吃掉。
		if r.Method == http.MethodOptions && !strings.HasPrefix(r.URL.Path, davPrefix) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// dirWritable 试写一个探针文件，判断数据目录是否真的能落盘。
func dirWritable(dir string) bool {
	if dir == "" {
		return false
	}
	if err := os.MkdirAll(dir, 0o775); err != nil {
		return false
	}
	p := filepath.Join(dir, ".write-probe")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(p)
	return true
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Snapshot()
	pairs := make([]map[string]any, 0, len(c.Pairs))
	for _, p := range c.Pairs {
		ok, issue := writable(p.Local)
		pairs = append(pairs, map[string]any{
			"local":           p.Local,
			"remote":          p.Remote,
			"mode":            p.Mode,
			"enabled":         p.Enabled,
			"deletePropagate": p.DeletePropagate,
			"writable":        ok,
			"issue":           issue,
		})
	}
	extra := s.handleStatusExtra(&c)
	writeJSON(w, map[string]any{
		"version":          Version,
		"loggedIn":         c.Token != "",
		"account":          c.Account,
		"baseUrl":          c.BaseURL,
		"interval":         c.Interval,
		"conflict":         c.Conflict,
		"maxUploadGB":      int(c.MaxUploadSize >> 30),
		"maxUploadOn":      c.MaxUploadSize > 0,
		"uploadOrder":      c.UploadOrder,
		"maxParallel":      c.MaxParallel,
		"davEnabled":       c.DAVEnabled,
		"davUser":          c.AuthUser,
		"authUser":         c.AuthUser,
		"authOn":           c.AuthHash != "",
		"dataDir":          c.DataDir,
		"dataDirOK":        dirWritable(c.DataDir),
		"statePath":        StatePath,
		"pairs":            pairs,
		"runAs":            runtimeIdentity(),
		"stats":            s.eng.Stats(),
		"baseDir":          extra["baseDir"],
		"accountDir":       extra["accountDir"],
		"accountDirExists": extra["accountDirExists"],
	})
}

// ensureAccountDir 是 handleProvision 的无 HTTP 版本，登录后直接调用。
func (s *Server) ensureAccountDir() (string, error) {
	c := s.cfg.Snapshot()
	base := c.BaseDir
	if base == "" {
		base = detectBaseDir()
	}
	if base == "" {
		return "", os.ErrPermission
	}
	dir := filepath.Join(base, dirNameFor(c.Account))
	if err := os.MkdirAll(dir, 0o2775); err != nil {
		return "", err
	}
	s.cfg.Update(func(cfg *config.Config) {
		cfg.BaseDir = base
		if len(cfg.Pairs) == 0 {
			cfg.Pairs = []config.SyncPair{{Local: dir, Remote: "/", Mode: "two-way", Enabled: true}}
		}
	})
	if err := s.cfg.Save(); err != nil {
		return dir, err
	}
	return dir, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// runtimeIdentity 返回套件的运行身份，用来排查文件权限问题。
func runtimeIdentity() map[string]any {
	u, err := user.Current()
	out := map[string]any{"uid": os.Getuid(), "gid": os.Getgid()}
	if err == nil {
		out["user"] = u.Username
		out["home"] = u.HomeDir
	}
	return out
}

// writable 探测目录是否可写（会创建一个探针文件并立即删除）。
func writable(dir string) (bool, string) {
	if dir == "" {
		return false, "未填写本地目录"
	}
	target := dir
	for {
		if st, err := os.Stat(target); err == nil {
			if !st.IsDir() {
				return false, "路径不是目录: " + target
			}
			break
		}
		parent := filepath.Dir(target)
		if parent == target {
			return false, "目录不存在: " + dir
		}
		target = parent
	}
	probe := filepath.Join(target, ".mcloud-perm-probe")
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false, "无写入权限（" + target + "）：" + err.Error()
	}
	f.Close()
	_ = os.Remove(probe)
	return true, ""
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account   string `json:"account"`
		Password  string `json:"password"`
		ImageCode string `json:"imageCode"` // 滑块答案（原图坐标），为空表示本次不带验证码
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	if body.Account == "" || body.Password == "" {
		writeErr(w, 400, "账号和密码不能为空")
		return
	}
	c := s.cfg.Snapshot()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, err := api.LoginEx(ctx, body.Account, body.Password, strings.TrimSpace(body.ImageCode), c.ClientType, c.CPID, c.AppVersion)
	if err != nil {
		var le *api.LoginError
		if errors.As(err, &le) && le.NeedCaptcha() {
			// 风控要滑块：返回 200 + needCaptcha，让页面直接把验证码拉到界面上，而不是弹一个报错。
			s.log.Printf("登录需要滑块验证: %s", le.Code)
			writeJSON(w, map[string]any{
				"ok":          false,
				"needCaptcha": true,
				"errorCode":   le.Code,
				"message":     "请输入验证码完成安全校验",
			})
			return
		}
		if errors.As(err, &le) && le.NeedSMS() {
			// 安全登录：账号登录保护 / 异地登录保护，后台已经给手机发了短信验证码，
			// 这里把会话记下来，等页面把 6 位码填回来再校验。
			s.putSMSSession(body.Account, le)
			s.log.Printf("登录需要短信验证: code=%s protectType=%d", le.Code, le.ProtectType)
			writeJSON(w, map[string]any{
				"ok":          false,
				"needSms":     true,
				"errorCode":   le.Code,
				"protectType": le.ProtectType,
				"phone":       maskPhone(body.Account),
				"message":     "需要短信验证码：" + maskPhone(body.Account),
			})
			return
		}
		if errors.As(err, &le) {
			s.log.Printf("登录失败: %v", err)
			writeErr(w, 401, le.Error())
			return
		}
		s.log.Printf("登录失败: %v", err)
		writeErr(w, 401, err.Error())
		return
	}
	s.persistLogin(w, res.Account, res.Token, res.UserDomainID, res.Router, res.RouterHash)
}

// captcha 取滑块验证码素材，转发给页面直接显示。不需要已登录。
func (s *Server) captcha(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account string `json:"account"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	account := strings.TrimSpace(body.Account)
	if account == "" {
		account = s.cfg.Snapshot().Account
	}
	if account == "" {
		writeErr(w, 400, "请先填手机号")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	info, err := api.GetVerifyCode(ctx, account)
	if err != nil {
		s.log.Printf("取验证码失败: %v", err)
		writeErr(w, 502, "取验证码失败："+err.Error())
		return
	}
	writeJSON(w, map[string]any{
		"ok":          true,
		"background":  info.Background,
		"puzzle":      info.Puzzle,
		"puzzleWidth": info.PuzzleWidth,
		"picWidth":    info.PicWidth,
	})
}

func (s *Server) setToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account      string `json:"account"`
		Token        string `json:"token"`
		UserDomainID string `json:"userDomainId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Token == "" {
		writeErr(w, 400, "token 不能为空")
		return
	}
	s.cfg.Update(func(cfg *config.Config) {
		if body.Account != "" {
			cfg.Account = body.Account
		}
		cfg.Token = body.Token
		cfg.Password = ""
		if body.UserDomainID != "" {
			cfg.UserDomainID = body.UserDomainID
		}
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.resetCloudSessionCaches()
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) saveConfig(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Interval    *int              `json:"interval"`
		Conflict    *string           `json:"conflict"`
		BaseURL     *string           `json:"baseUrl"`
		Pairs       []config.SyncPair `json:"pairs"`
		MaxParallel *int              `json:"maxParallel"`
		// maxUploadOn=true 时按 maxUploadGB 卡单文件大小；maxUploadOn=false 表示不限
		MaxUploadOn *bool   `json:"maxUploadOn"`
		MaxUploadGB *int    `json:"maxUploadGB"`
		UploadOrder *string `json:"uploadOrder"`
		DataDir     *string `json:"dataDir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	s.cfg.Update(func(cfg *config.Config) {
		if body.Interval != nil && *body.Interval >= 30 {
			cfg.Interval = *body.Interval
		}
		if body.Conflict != nil && *body.Conflict != "" {
			cfg.Conflict = *body.Conflict
		}
		if body.BaseURL != nil && *body.BaseURL != "" {
			cfg.BaseURL = strings.TrimRight(*body.BaseURL, "/")
		}
		if body.Pairs != nil {
			cfg.Pairs = body.Pairs
		}
		if body.MaxParallel != nil {
			n := *body.MaxParallel
			if n < 1 {
				n = 1
			}
			if n > 10 {
				n = 10 // 界面上限 10，手改请求也夹住
			}
			cfg.MaxParallel = n
		}
		if body.UploadOrder != nil {
			switch *body.UploadOrder {
			case "name", "time", "size":
				cfg.UploadOrder = *body.UploadOrder
			}
		}
		if body.MaxUploadOn != nil {
			if *body.MaxUploadOn {
				gb := 20
				if body.MaxUploadGB != nil && *body.MaxUploadGB > 0 {
					gb = *body.MaxUploadGB
				}
				cfg.MaxUploadSize = int64(gb) << 30
			} else {
				cfg.MaxUploadSize = 0
			}
		} else if body.MaxUploadGB != nil {
			// 只改数值、不改开关
			if *body.MaxUploadGB > 0 {
				cfg.MaxUploadSize = int64(*body.MaxUploadGB) << 30
			}
		}
	})
	if body.DataDir != nil {
		dir := strings.TrimRight(strings.TrimSpace(*body.DataDir), "/")
		if dir == "" {
			writeErr(w, 400, "数据目录不能为空")
			return
		}
		if !strings.HasPrefix(dir, "/volume") {
			writeErr(w, 400, "数据目录要放在 /volume 下的共享文件夹里")
			return
		}
		if err := os.MkdirAll(filepath.Join(dir, "state"), 0o775); err != nil {
			writeErr(w, 400, "这个目录现在写不进去："+err.Error()+"（先在 File Station 里建好目录并给套件用户权限）")
			return
		}
		s.cfg.Update(func(cfg *config.Config) { cfg.DataDir = dir })
		s.log.Printf("数据目录已改为 %s（重启套件后生效）", dir)
	}
	if err := s.cfg.Save(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "dataDir": s.cfg.Snapshot().DataDir})
}

func (s *Server) triggerSync(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		writeErr(w, 429, "已有同步任务在跑")
		return
	}
	s.busy = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			s.busy = false
			s.mu.Unlock()
		}()
		s.eng.RunOnce(context.Background())
	}()
	writeJSON(w, map[string]any{"ok": true})
}

// cancelSync 停止当前这一轮同步（页面右上角「取消同步」）。
func (s *Server) cancelSync(w http.ResponseWriter, r *http.Request) {
	if s.eng == nil {
		writeErr(w, 500, "同步引擎未就绪")
		return
	}
	if !s.eng.Cancel() {
		writeJSON(w, map[string]any{"ok": false, "message": "当前没有正在进行的同步"})
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"lines": s.ring.Lines(200)})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
}

// MultiWriter 把日志同时写到文件与环形缓冲。
func MultiWriter(ws ...io.Writer) io.Writer { return io.MultiWriter(ws...) }

// handleTasks 返回本轮同步的上传队列 / 进度快照。
func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	st := s.eng.Stats()
	t := s.eng.Tasks()
	writeJSON(w, map[string]any{
		"loggedIn":  s.cfg.Snapshot().Token != "",
		"running":   st.Running,
		"lastRun":   st.LastRun,
		"lastError": st.Message,
		"tasks":     t,
	})
}
