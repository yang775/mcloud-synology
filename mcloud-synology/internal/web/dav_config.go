package web

import (
	"encoding/json"
	"net/http"
	"strings"

	"mcloudsnc/internal/config"
)

// handleDAVConfig 读取 / 保存 WebDAV 开关。账号密码就是页面访问账号，这里不再单独设。
func (s *Server) handleDAVConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		c := s.cfg.Snapshot()
		writeJSON(w, map[string]any{
			"enabled": c.DAVEnabled,
			"user":    c.AuthUser,
			"hasPass": c.AuthHash != "",
			"path":    "/dav",
			"listen":  c.Listen,
		})
		return
	}

	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	if body.Enabled != nil && *body.Enabled {
		if s.cfg.Snapshot().AuthHash == "" {
			writeErr(w, 400, "先设置页面访问账号密码，WebDAV 用的就是这套")
			return
		}
	}
	s.cfg.Update(func(cfg *config.Config) {
		if body.Enabled != nil {
			cfg.DAVEnabled = *body.Enabled
		}
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if c := s.cfg.Snapshot(); c.DAVEnabled {
		s.log.Printf("WebDAV 已启用：http://<NAS>:%s/dav（账号 %s，与页面登录同一套）", portOf(c.Listen), c.AuthUser)
	} else {
		s.log.Printf("WebDAV 已关闭")
	}
	writeJSON(w, map[string]any{"ok": true})
}

func portOf(listen string) string {
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		return listen[i+1:]
	}
	return listen
}