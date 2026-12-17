package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
)

// fsEntry 是本地目录浏览的一行。
type fsEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// fsRoots 限定界面能读写的本地根目录（群晖的 /volume1、/volume2…）。
// 允许用 MCLOUD_FS_ROOTS 覆盖，方便本地测试。
var fsRoots = func() []string {
	if v := os.Getenv("MCLOUD_FS_ROOTS"); v != "" {
		out := []string{}
		for _, x := range strings.Split(v, ",") {
			if x = strings.TrimSpace(x); x != "" {
				out = append(out, filepath.Clean(x))
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{"/volume"}
}()

// underFSRoot 判断路径是否落在允许的本地根目录下。
func underFSRoot(p string) bool {
	p = filepath.Clean(p)
	for _, root := range fsRoots {
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
	}
	return false
}

// handleFSList 列出群晖卷下的目录，供界面里的「浏览」使用。
// 只允许 /volume 起始路径（/volume1、/volume2、/volumeUSB1…），避免变成任意文件系统浏览器。
func (s *Server) handleFSList(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" {
		p = "/volume1"
	}
	p = filepath.Clean(p)
	if p != "/volume1" && !strings.HasPrefix(p, "/volume") {
		writeErr(w, 400, "只允许浏览 /volume 下的目录")
		return
	}
	ents, err := os.ReadDir(p)
	if err != nil {
		writeErr(w, 400, "读取失败: "+err.Error())
		return
	}
	dirs := make([]fsEntry, 0, len(ents))
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "@") || strings.HasPrefix(name, "#") || strings.HasPrefix(name, ".") {
			continue
		}
		dirs = append(dirs, fsEntry{Name: name, Path: filepath.Join(p, name)})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	parent := filepath.Dir(p)
	if parent == "/" || parent == "." {
		parent = ""
	}
	ok, _ := writable(p)
	writeJSON(w, map[string]any{
		"path":     p,
		"parent":   parent,
		"dirs":     dirs,
		"writable": ok,
	})
}

// handleCloudList 列出云端某个目录下的子项，供界面里选云端目录。
func (s *Server) handleProvision(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Snapshot()
	base := c.BaseDir
	if base == "" {
		base = detectBaseDir()
	}
	if base == "" {
		writeErr(w, 400, "找不到可用的共享文件夹，请先在「控制面板 → 共享文件夹」建一个，或给套件用户授权")
		return
	}
	dir := filepath.Join(base, dirNameFor(c.Account))
	if err := os.MkdirAll(dir, 0o2775); err != nil {
		writeErr(w, 400, "创建目录失败: "+err.Error()+"（请给套件用户对该共享文件夹的读写权限）")
		return
	}
	_ = os.Chmod(dir, 0o2775)

	s.cfg.Update(func(cfg *config.Config) {
		cfg.BaseDir = base
		if len(cfg.Pairs) == 0 {
			cfg.Pairs = []config.SyncPair{{
				Local:   dir,
				Remote:  "/",
				Mode:    "two-way",
				Enabled: true,
			}}
		}
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, 500, "保存配置失败: "+err.Error())
		return
	}
	s.log.Printf("已准备同步目录: %s", dir)
	writeJSON(w, map[string]any{"ok": true, "path": dir, "baseDir": base})
}

// NewAPIClient 对外暴露的客户端构造，同步引擎每轮调用它拿最新凭据。
func (s *Server) NewAPIClient() *api.Client { return s.client() }

func (s *Server) client() *api.Client {
	c := s.cfg.Snapshot()
	cl := api.New(c.Account, c.Token, c.UserDomainID, c.BaseURL)
	cl.ClientType = c.ClientType
	cl.CPID = c.CPID
	cl.Version = c.AppVersion
	cl.Channel = c.Channel
	cl.DeviceID = c.DeviceID
	cl.Router = c.Router
	cl.RouterHash = c.RouterHash
	return cl
}

// dirNameFor 生成账号目录名，避免手机号完整暴露在共享目录里。
func dirNameFor(account string) string {
	if account == "" {
		return "我的移动云盘"
	}
	a := account
	if len(a) > 7 {
		a = a[:3] + "****" + a[len(a)-4:]
	}
	return "移动云盘-" + a
}

// detectBaseDir 在 /volume1 下找一个可写的共享文件夹。
func detectBaseDir() string {
	for _, guess := range []string{"homes", "home", "photo", "video", "music", "docker", "web"} {
		p := filepath.Join("/volume1", guess)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			if ok, _ := writable(p); ok {
				return p
			}
		}
	}
	ents, err := os.ReadDir("/volume1")
	if err != nil {
		return ""
	}
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "@") || strings.HasPrefix(e.Name(), "#") {
			continue
		}
		p := filepath.Join("/volume1", e.Name())
		if ok, _ := writable(p); ok {
			return p
		}
	}
	return ""
}

// handleStatusExtra 提供界面需要的补充信息（根目录、账号目录）。
func (s *Server) handleStatusExtra(c *config.Config) map[string]any {
	base := c.BaseDir
	acctDir := ""
	if base != "" {
		acctDir = filepath.Join(base, dirNameFor(c.Account))
	}
	out := map[string]any{"baseDir": base, "accountDir": acctDir}
	if acctDir != "" {
		if st, err := os.Stat(acctDir); err == nil && st.IsDir() {
			out["accountDirExists"] = true
		} else {
			out["accountDirExists"] = false
		}
	}
	return out
}

// parseBool 是给查询参数用的小工具。
func parseBool(s string) bool {
	b, _ := strconv.ParseBool(s)
	return b
}

// jsonBody 读取并解析请求体。
func jsonBody(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	return dec.Decode(v)
}

// handleDiag 返回排障用的只读信息：套件 UI 是否就位、软链是否存在、nginx 片段、DSM 版本。
// 界面不出问题时它就是一段自检文本，出问题时截图即可定位。
func (s *Server) handleDiag(w http.ResponseWriter, r *http.Request) {
	const pkg = "mcloud-sync"
	target := "/var/packages/" + pkg + "/target/ui"
	link := "/usr/syno/synoman/webman/3rdparty/" + pkg
	out := map[string]any{
		"targetUi":    target,
		"targetOk":    false,
		"targetFiles": []string{},
		"link":        link,
		"linkOk":      false,
		"linkTarget":  "",
		"nginxConf":   "/var/packages/" + pkg + "/conf/nginx.conf",
		"nginxOk":     false,
		"dsmVersion":  dsmVersion(),
	}
	if ents, err := os.ReadDir(target); err == nil {
		out["targetOk"] = true
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		out["targetFiles"] = names
	}
	if dst, err := os.Readlink(link); err == nil {
		out["linkOk"] = true
		out["linkTarget"] = dst
	}
	if _, err := os.Stat(out["nginxConf"].(string)); err == nil {
		out["nginxOk"] = true
	}
	// 顺带把账号真实的 hashName（上传时用的 contentHashAlgorithm）打出来，
	// 这个值只能从 /route/qryRoutePolicy 拿，和登录态一起存在配置里。
	c := s.cfg.Snapshot()
	out["routerHashSaved"] = c.RouterHash
	if c.Token != "" && len(c.RouterHash) == 0 {
		cl := s.client()
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		cl.EnsureRouterHash(ctx)
		cancel()
		out["routerHashLive"] = cl.RouterHash
	}
	if h, ok := out["routerHashSaved"].(map[string]string); ok && len(h) > 0 {
		out["hashName"] = h["personal"]
	}
	writeJSON(w, out)
}

// dsmVersion 读 /etc/VERSION 的 productversion / buildnumber。
func dsmVersion() string {
	raw, err := os.ReadFile("/etc/VERSION")
	if err != nil {
		return ""
	}
	var major, minor, build string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "majorversion="):
			major = strings.Trim(strings.TrimPrefix(line, "majorversion="), "\"")
		case strings.HasPrefix(line, "minorversion="):
			minor = strings.Trim(strings.TrimPrefix(line, "minorversion="), "\"")
		case strings.HasPrefix(line, "buildnumber="):
			build = strings.Trim(strings.TrimPrefix(line, "buildnumber="), "\"")
		}
	}
	return major + "." + minor + "-" + build
}

// resetCloudSessionCaches 在云盘账号切换、注销或导入新令牌后调用：
// 清空 WebDAV 热点缓存和待验证的短信会话，防止短时间看到上一个账号的目录。
func (s *Server) resetCloudSessionCaches() {
	if s.davCache != nil {
		s.davCache.Flush()
	}
	s.smsMu.Lock()
	if s.smsSess != nil {
		s.smsSess = make(map[string]*smsSession)
	}
	s.smsMu.Unlock()
	s.authMu.Lock()
	s.authOK = make(map[string]time.Time)
	s.authMu.Unlock()
}
