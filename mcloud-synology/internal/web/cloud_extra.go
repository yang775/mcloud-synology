package web

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"mcloudsnc/internal/api"
)

// 这一组是 2.0.29 新加的云端能力：回收站、收藏、全盘搜索。
// 三个接口把协议层已有的请求原样转发，字段见 internal/api/cloud_extra.go 顶部注释。

func itemsJSON(list []api.Entry) []map[string]any {
	out := make([]map[string]any, 0, len(list))
	for _, it := range list {
		out = append(out, map[string]any{
			"id":    it.ID,
			"name":  it.Name,
			"isDir": it.IsDir,
			"size":  it.Size,
			"mtime": it.UpdatedAt,
			"path":  it.Path,
		})
	}
	return out
}

func (s *Server) cloudClient(w http.ResponseWriter) (*api.Client, bool) {
	cl := s.client()
	if cl == nil || cl.Token == "" {
		writeErr(w, 401, "尚未登录")
		return nil, false
	}
	return cl, true
}

// handleRecycleList GET /api/cloud/recycle
func (s *Server) handleRecycleList(w http.ResponseWriter, r *http.Request) {
	cl, ok := s.cloudClient(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	cursor := r.URL.Query().Get("cursor")
	all := make([]api.Entry, 0, 100)
	for page := 0; page < 10; page++ {
		list, next, err := cl.RecycleList(ctx, cursor, 100)
		if err != nil {
			writeErr(w, 400, friendlyErr(err))
			return
		}
		all = append(all, list...)
		if next == "" || next == cursor {
			break
		}
		cursor = next
	}
	writeJSON(w, map[string]any{"ok": true, "items": itemsJSON(all), "count": len(all)})
}

// handleRecycleRestore POST /api/cloud/recycle/restore {ids:[...]}
func (s *Server) handleRecycleRestore(w http.ResponseWriter, r *http.Request) {
	cl, ok := s.cloudClient(w)
	if !ok {
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.IDs) == 0 {
		writeErr(w, 400, "参数错误")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := cl.RecycleRestore(ctx, body.IDs); err != nil {
		writeErr(w, 400, friendlyErr(err))
		return
	}
	s.log.Printf("回收站恢复 %d 项", len(body.IDs))
	writeJSON(w, map[string]any{"ok": true})
}

// handleRecycleClear POST /api/cloud/recycle/clear
func (s *Server) handleRecycleClear(w http.ResponseWriter, r *http.Request) {
	cl, ok := s.cloudClient(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if err := cl.RecycleClear(ctx); err != nil {
		writeErr(w, 400, friendlyErr(err))
		return
	}
	s.log.Printf("回收站已清空")
	writeJSON(w, map[string]any{"ok": true})
}

// handleBookmarkList GET /api/cloud/bookmark
func (s *Server) handleBookmarkList(w http.ResponseWriter, r *http.Request) {
	cl, ok := s.cloudClient(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	cursor := r.URL.Query().Get("cursor")
	all := make([]api.Entry, 0, 100)
	for page := 0; page < 10; page++ {
		list, next, err := cl.BookmarkList(ctx, cursor, 100)
		if err != nil {
			writeErr(w, 400, friendlyErr(err))
			return
		}
		all = append(all, list...)
		if next == "" || next == cursor {
			break
		}
		cursor = next
	}
	writeJSON(w, map[string]any{"ok": true, "items": itemsJSON(all), "count": len(all)})
}

// handleBookmarkSet POST /api/cloud/bookmark {ids:[...], add:bool}
func (s *Server) handleBookmarkSet(w http.ResponseWriter, r *http.Request) {
	cl, ok := s.cloudClient(w)
	if !ok {
		return
	}
	var body struct {
		IDs []string `json:"ids"`
		Add bool     `json:"add"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.IDs) == 0 {
		writeErr(w, 400, "参数错误")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	if err := cl.BookmarkSet(ctx, body.IDs, body.Add); err != nil {
		writeErr(w, 400, friendlyErr(err))
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleCloudSearch GET /api/cloud/search?q=关键字
func (s *Server) handleCloudSearch(w http.ResponseWriter, r *http.Request) {
	cl, ok := s.cloudClient(w)
	if !ok {
		return
	}
	q := r.URL.Query().Get("q")
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	list, total, err := cl.Search(ctx, q, 100)
	if err != nil {
		writeErr(w, 400, friendlyErr(err))
		return
	}
	writeJSON(w, map[string]any{"ok": true, "items": itemsJSON(list), "count": len(list), "total": total, "q": q})
}
