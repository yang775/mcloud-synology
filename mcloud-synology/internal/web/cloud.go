package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"mcloudsnc/internal/api"
)

// handleAccount 汇总账号信息：手机号、userDomainId、空间用量、昵称。
func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Snapshot()
	if c.Token == "" {
		writeErr(w, 401, "尚未登录")
		return
	}
	out := map[string]any{
		"ok":           true,
		"account":      c.Account,
		"accountMask":  maskPhone(c.Account),
		"userDomainId": c.UserDomainID,
		"loggedIn":     true,
		"nickname":     "",
		"avatar":       "",
	}
	cl := s.client()
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	// 昵称/头像：family openapi 接口，失败不影响其它信息
	if nick, avatar := fetchNickname(ctx, cl); nick != "" || avatar != "" {
		out["nickname"] = nick
		out["avatar"] = avatar
	}

	// 空间用量
	total, used, raw, err := cl.Quota(ctx)
	if err != nil {
		out["quotaError"] = err.Error()
		s.log.Printf("查询空间用量失败: %v", err)
	} else {
		out["quota"] = map[string]any{
			"total":   total,
			"used":    used,
			"percent": percentOf(used, total),
		}
		if total == 0 && used == 0 && raw != nil {
			// 字段没认出来时把原始键名回传，方便页面上提示排查
			keys := make([]string, 0, len(raw))
			for k := range raw {
				keys = append(keys, k)
			}
			out["quotaKeys"] = keys
		}
	}
	writeJSON(w, out)
}

func percentOf(used, total int64) float64 {
	if total <= 0 {
		return 0
	}
	p := float64(used) * 100 / float64(total)
	if p > 100 {
		p = 100
	}
	return float64(int(p*10)) / 10
}

// fetchNickname 用 family 的 getUserInfo 接口取昵称与头像。
// 该接口在不同版本上返回 JSON 或 XML，这里只做宽松提取，取不到就返回空。
func fetchNickname(ctx context.Context, cl *api.Client) (string, string) {
	body := map[string]any{
		"commonAccountInfoList": []map[string]any{
			{"userDomainId": cl.UserDomainID, "accountType": 1},
		},
	}
	raw, err := cl.PostRawJSON(ctx, "/hcy/family/adapter/andAlbum/openApi/getUserInfo", body)
	if err != nil {
		return "", ""
	}
	text := string(raw)
	nick := looseField(text, "nickname")
	avatar := looseField(text, "userImageURL")
	if avatar == "" {
		avatar = looseField(text, "portraitUrl")
	}
	return nick, avatar
}

// looseField 从 JSON 或 XML 文本里抓一个字段值，够用即可。
func looseField(text string, key string) string {
	for _, pat := range []string{`"` + key + `":"`, `"` + key + `": "`, `<` + key + `>`} {
		i := strings.Index(text, pat)
		if i < 0 {
			continue
		}
		rest := text[i+len(pat):]
		var end int
		if strings.HasPrefix(pat, "<") {
			end = strings.Index(rest, "</")
		} else {
			if j := strings.IndexAny(rest, `"`); j >= 0 {
				end = j
			} else {
				end = len(rest)
			}
		}
		if end < 0 {
			continue
		}
		v := strings.TrimSpace(rest[:end])
		if v != "" {
			return v
		}
	}
	return ""
}

// handleCloudList 列云端目录。parent 可为 "/" 或 fileId；withFiles=1 时连文件一起返回。
func (s *Server) handleCloudList(w http.ResponseWriter, r *http.Request) {
	parent := r.URL.Query().Get("parent")
	if parent == "" {
		parent = "/"
	}
	withFiles := r.URL.Query().Get("withFiles") == "1"
	cl := s.client()
	if cl == nil || cl.Token == "" {
		writeErr(w, 401, "尚未登录")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cursor := ""
	items := make([]map[string]any, 0, 64)
	for page := 0; page < 20; page++ {
		list, next, err := cl.List(ctx, parent, cursor, 200)
		if err != nil {
			writeErr(w, 400, "读取云端目录失败: "+friendlyErr(err))
			return
		}
		for _, it := range list {
			if !withFiles && !it.IsDir {
				continue
			}
			items = append(items, map[string]any{
				"id":    it.ID,
				"name":  it.Name,
				"isDir": it.IsDir,
				"size":  it.Size,
				"mtime": it.UpdatedAt,
			})
		}
		if next == "" {
			break
		}
		cursor = next
	}
	writeJSON(w, map[string]any{"ok": true, "parent": parent, "items": items, "count": len(items)})
}

// handleCloudMkdir 新建云端文件夹。
func (s *Server) handleCloudMkdir(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeErr(w, 400, "请填写文件夹名")
		return
	}
	if utf8.RuneCountInString(name) > 255 {
		writeErr(w, 400, "文件夹名太长")
		return
	}
	cl := s.client()
	if cl == nil || cl.Token == "" {
		writeErr(w, 401, "尚未登录")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	e, err := cl.Mkdir(ctx, body.Parent, name)
	if err != nil {
		writeErr(w, 400, friendlyErr(err))
		return
	}
	s.log.Printf("云端新建文件夹: %s (%s)", e.Name, e.ID)
	writeJSON(w, map[string]any{"ok": true, "id": e.ID, "name": e.Name})
}

// handleCloudRename 重命名云端文件/文件夹。
func (s *Server) handleCloudRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeErr(w, 400, "参数错误")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeErr(w, 400, "请填写新名称")
		return
	}
	cl := s.client()
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if err := cl.Rename(ctx, body.ID, name); err != nil {
		writeErr(w, 400, friendlyErr(err))
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleCloudDelete 删除云端文件/文件夹（进回收站）。
func (s *Server) handleCloudDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID  string   `json:"id"`
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	if body.ID != "" {
		body.IDs = append(body.IDs, body.ID)
	}
	if len(body.IDs) == 0 {
		writeErr(w, 400, "参数错误")
		return
	}
	cl := s.client()
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	if err := cl.Delete(ctx, body.IDs); err != nil {
		writeErr(w, 400, friendlyErr(err))
		return
	}
	s.log.Printf("云端删除: %v", body.IDs)
	writeJSON(w, map[string]any{"ok": true})
}

// handleCloudResolve 把路径解析成 fileId，供"设为同步目录"用。
func (s *Server) handleCloudResolve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if p == "" {
		writeErr(w, 400, "缺少 path")
		return
	}
	cl := s.client()
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	id, err := cl.ResolvePath(ctx, p)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "path": p, "id": id})
}

// 防止 fmt 未使用（保留给后续调试输出）
var _ = fmt.Sprintf

// friendlyErr 把上游接口的原始报错翻译成看得懂的话，同时保留原文便于排查。
func friendlyErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "认证失败"), strings.Contains(msg, "04000005"):
		return "登录态失效或不完整，请重新登录（也可用「导入令牌」恢复）｜原始报错：" + msg
	case strings.Contains(msg, "x-yun-app-key"):
		return "空间接口的鉴权头被服务端拒绝｜原始报错：" + msg
	}
	return msg
}
