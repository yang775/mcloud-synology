package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
)

// resolveTarget 把「目标目录」解析成 fileId：以 / 开头按路径解析，否则当作 fileId。
func (s *Server) resolveTarget(ctx context.Context, cl *api.Client, to string) (string, error) {
	to = strings.TrimSpace(to)
	if to == "" {
		return "/", nil
	}
	if strings.HasPrefix(to, "/") {
		return cl.ResolvePath(ctx, to)
	}
	return to, nil
}

// handleCloudTransfer 移动/复制。
func (s *Server) handleCloudTransfer(w http.ResponseWriter, r *http.Request) {
	clip := strings.HasSuffix(r.URL.Path, "/copy")
	var body struct {
		IDs []string `json:"ids"`
		ID  string   `json:"id"`
		To  string   `json:"to"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	if body.ID != "" {
		body.IDs = append(body.IDs, body.ID)
	}
	if len(body.IDs) == 0 {
		writeErr(w, 400, "没有选中文件")
		return
	}
	cl := s.client()
	if cl == nil || cl.Token == "" {
		writeErr(w, 401, "尚未登录")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	to, err := s.resolveTarget(ctx, cl, body.To)
	if err != nil {
		writeErr(w, 400, "目标目录不可用: "+friendlyErr(err))
		return
	}
	if err := cl.Transfer(ctx, body.IDs, to, clip); err != nil {
		writeErr(w, 400, map[bool]string{true: "复制失败: ", false: "移动失败: "}[clip]+friendlyErr(err))
		return
	}
	s.log.Printf("云端%s %d 项 -> %s", map[bool]string{true: "复制", false: "移动"}[clip], len(body.IDs), body.To)
	writeJSON(w, map[string]any{"ok": true, "count": len(body.IDs)})
}

// handleCloudUpload 浏览器上传：收 multipart 落临时文件，再走与移动云盘一致的上传通道。
func (s *Server) handleCloudUpload(w http.ResponseWriter, r *http.Request) {
	cl := s.client()
	if cl == nil || cl.Token == "" {
		writeErr(w, 401, "尚未登录")
		return
	}
	// 限制 4GB，避免误传超大文件把 NAS 撑爆
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErr(w, 400, "表单解析失败（文件过大？）: "+err.Error())
		return
	}
	parent := r.FormValue("parent")
	if parent == "" {
		parent = "/"
	}
	parentID, err := s.resolveTarget(r.Context(), cl, parent)
	if err != nil {
		writeErr(w, 400, "目标目录不可用: "+friendlyErr(err))
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "没有收到文件")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	done := make([]string, 0, len(files))
	for _, fh := range files {
		src, err := fh.Open()
		if err != nil {
			writeErr(w, 400, "读取上传文件失败: "+err.Error())
			return
		}
		tmp, err := os.CreateTemp("", "mcloud-up-*"+filepath.Ext(fh.Filename))
		if err != nil {
			src.Close()
			writeErr(w, 500, "创建临时文件失败: "+err.Error())
			return
		}
		if _, err := io.Copy(tmp, src); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			src.Close()
			writeErr(w, 500, "写入临时文件失败: "+err.Error())
			return
		}
		tmp.Close()
		src.Close()
		res, uerr := cl.Upload(ctx, parentID, tmp.Name())
		os.Remove(tmp.Name())
		if uerr != nil {
			writeErr(w, 400, fmt.Sprintf("上传 %s 失败: %s", fh.Filename, friendlyErr(uerr)))
			return
		}
		done = append(done, fh.Filename)
		s.log.Printf("云端上传: %s -> %s (%s)", fh.Filename, parent, res.Strategy)
	}
	writeJSON(w, map[string]any{"ok": true, "files": done})
}

// handleCloudDownload 直接 302 到云端直链，浏览器自己下载，不占 NAS 中转。
func (s *Server) handleCloudDownload(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, 400, "缺少 fileId")
		return
	}
	cl := s.client()
	if cl == nil || cl.Token == "" {
		writeErr(w, 401, "尚未登录")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	u, err := cl.DownloadURL(ctx, id)
	if err != nil {
		writeErr(w, 400, "取下载地址失败: "+friendlyErr(err))
		return
	}
	http.Redirect(w, r, u, http.StatusFound)
}

// handlePairMap 把云端某个文件夹「映射」成本地 NAS 目录：本质是往同步目录表里加一条，
// 但由云端文件页发起，省得用户去概览页手填两边的路径。
func (s *Server) handlePairMap(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Local  string `json:"local"`
		Remote string `json:"remote"`
		Mode   string `json:"mode"`
		Remove bool   `json:"remove"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	remote := strings.TrimSpace(body.Remote)
	if remote == "" {
		writeErr(w, 400, "缺少云端目录")
		return
	}
	if !strings.HasPrefix(remote, "/") {
		remote = "/" + remote
	}
	remote = strings.TrimRight(remote, "/")
	if remote == "" {
		remote = "/"
	}

	if body.Remove {
		s.cfg.Update(func(cfg *config.Config) {
			out := cfg.Pairs[:0]
			for _, p := range cfg.Pairs {
				if strings.TrimRight(p.Remote, "/") == remote && (body.Local == "" || p.Local == body.Local) {
					continue
				}
				out = append(out, p)
			}
			cfg.Pairs = out
		})
		if err := s.cfg.Save(); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true})
		return
	}

	local := strings.TrimSpace(body.Local)
	if local == "" || !underFSRoot(local) {
		writeErr(w, 400, "本地目录必须是 /volume 下的绝对路径")
		return
	}
	local = filepath.Clean(local)
	mode := body.Mode
	if mode != "two-way" && mode != "upload" && mode != "download" {
		mode = "download" // 映射的默认语义就是「把云端拉到本地」
	}
	if err := os.MkdirAll(local, 0o2775); err != nil {
		writeErr(w, 400, "创建本地目录失败: "+err.Error())
		return
	}
	_ = os.Chmod(local, 0o2775)

	added := false
	s.cfg.Update(func(cfg *config.Config) {
		for _, p := range cfg.Pairs {
			if p.Local == local && strings.TrimRight(p.Remote, "/") == remote {
				return
			}
		}
		cfg.Pairs = append(cfg.Pairs, config.SyncPair{
			Local: local, Remote: remote, Mode: mode, Enabled: true,
		})
		added = true
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if added {
		s.log.Printf("新增映射：云端 %s ↔ 本地 %s（%s）", remote, local, mode)
	}
	writeJSON(w, map[string]any{"ok": true, "local": local, "remote": remote, "mode": mode, "added": added})
}
