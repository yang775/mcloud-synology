package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// Entry 是云端的一个文件/目录条目。
type Entry struct {
	ID        string
	Name      string
	ParentID  string
	IsDir     bool
	Size      int64
	UpdatedAt int64  // Unix 秒
	Hash      string // MD5（若服务端返回）
	Path      string // 所在路径（搜索/回收站才有，形如 /a/b）
}

// List 取一页目录内容。parent 为 "/" 表示根目录。
func (c *Client) List(ctx context.Context, parent, cursor string, pageSize int) ([]Entry, string, error) {
	if pageSize <= 0 {
		pageSize = 200
	}
	req := map[string]any{
		"parentFileId": parent,
		"pageInfo": map[string]any{
			"pageSize":   pageSize,
			"pageCursor": cursor,
		},
		"orderBy":                 "name",
		"orderDirection":          "ASC",
		"imageThumbnailStyleList": []string{"Small", "Middle", "Big", "Large"},
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/file/list", req)
	if err != nil {
		return nil, "", err
	}
	if !okCode(out) {
		return nil, "", fmt.Errorf("列目录失败: %s", snippet(raw))
	}
	items := extractItems(out)
	entries := make([]Entry, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		entries = append(entries, parseEntry(m))
	}
	next := str(dig(out, "nextPageCursor", "pageCursor", "nextCursor"))
	return entries, next, nil
}

// extractItems 取目录条目数组。
// 割接接口的真实结构是 {code:"0000", data:{data:{items:[...], nextPageCursor:"..."}}}，
// 条目字段为 fileId / name / size / type(folder|file) / updatedAt。
func extractItems(out map[string]any) []any {
	if d, ok := out["data"].(map[string]any); ok {
		if inner, ok := d["data"].(map[string]any); ok {
			if it, ok := inner["items"].([]any); ok {
				return it
			}
		}
		if it, ok := d["items"].([]any); ok {
			return it
		}
	}
	for _, k := range []string{"items", "fileList", "files", "list", "contentList"} {
		if it, ok := out[k].([]any); ok {
			return it
		}
	}
	if it, ok := dig(out, "items", "fileList", "files", "list").([]any); ok {
		return it
	}
	return nil
}

func parseEntry(m map[string]any) Entry {
	e := Entry{
		ID:       firstStr(m, "fileId", "id", "contentID", "catalogID"),
		Name:     firstStr(m, "name", "fileName", "contentName"),
		ParentID: firstStr(m, "parentFileId", "parentId", "pFileId"),
	}
	// 不同接口对同一含义的字段命名不一致（列目录是 size，搜索是 fileSize），都认一遍
	for _, k := range []string{"size", "fileSize", "contentSize", "fileLength"} {
		if v, ok := m[k].(float64); ok {
			e.Size = int64(v)
			break
		}
		if s := str(m[k]); s != "" {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				e.Size = n
				break
			}
		}
	}
	e.IsDir = isDirType(m)
	for _, k := range []string{"updatedAt", "updateTime", "modifyTime", "updTm"} {
		if v, ok := m[k].(float64); ok {
			e.UpdatedAt = int64(v) / 1000
			break
		}
		s := str(m[k])
		if s == "" {
			continue
		}
		if ts, err := time.Parse(time.RFC3339, s); err == nil {
			e.UpdatedAt = ts.Unix()
			break
		}
		for _, layout := range []string{"2006-01-02 15:04:05", "2006/01/02 15:04:05", "2006-01-02"} {
			if ts, err := time.ParseInLocation(layout, s, time.Local); err == nil {
				e.UpdatedAt = ts.Unix()
				break
			}
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			e.UpdatedAt = n / 1000
		}
		if e.UpdatedAt > 0 {
			break
		}
	}
	e.Hash = firstStr(m, "contentHash", "md5", "digest", "MD5")
	return e
}

func isDirType(m map[string]any) bool {
	if s, ok := m["type"].(string); ok {
		switch strings.ToLower(s) {
		case "folder", "dir", "directory", "catalog":
			return true
		case "file":
			return false
		}
	}
	if v, ok := m["type"].(float64); ok {
		return int(v) == 1
	}
	if b, ok := m["isFolder"].(bool); ok {
		return b
	}
	if b, ok := m["dir"].(bool); ok {
		return b
	}
	// 无 size 又有子节点标记的，按目录处理
	if _, has := m["fileCount"]; has {
		if v, ok := m["fileCount"].(float64); ok && v >= 0 {
			return true
		}
	}
	return false
}

// VerifyRemote 在云端目录里找同名条目，核对大小。
// 秒传/complete 之后必须过这一关，否则服务端说"已有"而实际没有，就会假同步。
func (c *Client) VerifyRemote(ctx context.Context, parent, name string, size int64) (Entry, error) {
	cursor := ""
	for page := 0; page < 5; page++ {
		entries, next, err := c.List(ctx, parent, cursor, 200)
		if err != nil {
			return Entry{}, err
		}
		for _, e := range entries {
			if e.Name == name && !e.IsDir {
				if e.Size != size {
					return e, fmt.Errorf("云端 %s 大小 %d，本地 %d", name, e.Size, size)
				}
				return e, nil
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	return Entry{}, fmt.Errorf("云端 %s 不存在", name)
}

// ListTree 递归拉取整棵子树，返回 相对路径 -> Entry。
// 相对路径统一用 "/" 分隔，不含前导斜杠。
func (c *Client) ListTree(ctx context.Context, root string) (map[string]Entry, error) {
	tree := make(map[string]Entry)
	var walk func(parent, prefix string, depth int) error
	walk = func(parent, prefix string, depth int) error {
		if depth > 32 {
			return errors.New("目录层级过深")
		}
		cursor := ""
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			items, next, err := c.List(ctx, parent, cursor, 200)
			if err != nil {
				return err
			}
			for _, it := range items {
				rel := it.Name
				if prefix != "" {
					rel = prefix + "/" + it.Name
				}
				tree[rel] = it
				if it.IsDir {
					if err := walk(it.ID, rel, depth+1); err != nil {
						return err
					}
				}
			}
			if next == "" {
				break
			}
			cursor = next
		}
		return nil
	}
	if err := walk(root, "", 0); err != nil {
		return nil, err
	}
	return tree, nil
}

// DownloadURL 取单个文件的下载直链。
func (c *Client) DownloadURL(ctx context.Context, fileID string) (string, error) {
	candidates := []any{
		map[string]any{"fileId": fileID},
		map[string]any{"fileIds": []string{fileID}},
	}
	var lastErr error
	for _, in := range candidates {
		out, raw, err := c.PostJSON(ctx, "/hcy/file/getDownloadUrl", in)
		if err != nil {
			lastErr = err
			continue
		}
		if !okCode(out) {
			lastErr = fmt.Errorf("取下载地址失败: %s", snippet(raw))
			continue
		}
		if u := str(dig(out, "downloadUrl", "url", "cdnUrl")); u != "" {
			return u, nil
		}
		lastErr = fmt.Errorf("响应无 downloadUrl: %s", snippet(raw))
	}
	if lastErr == nil {
		lastErr = errors.New("取下载地址失败")
	}
	return "", lastErr
}

// Download 把云端文件下载到本地 dest（先写 .part 再改名）。
func (c *Client) Download(ctx context.Context, fileID, dest string) error {
	url, err := c.DownloadURL(ctx, fileID)
	if err != nil {
		return err
	}
	resp, err := c.GetRaw(ctx, url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("下载 HTTP %d", resp.StatusCode)
	}
	if err := os.MkdirAll(path.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}

// CreateFolder 在 parent 下建目录，返回 fileId。
func (c *Client) CreateFolder(ctx context.Context, parent, name string) (string, error) {
	req := map[string]any{
		"parentFileId": parent,
		"name":         name,
		"type":         "folder",
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/file/create", req)
	if err != nil {
		return "", err
	}
	if !okCode(out) {
		return "", fmt.Errorf("建目录失败: %s", snippet(raw))
	}
	id := str(dig(out, "fileId", "id"))
	if id == "" {
		return "", fmt.Errorf("建目录成功但无 fileId: %s", snippet(raw))
	}
	return id, nil
}

// EnsureFolder 按相对路径逐级创建目录，返回末端 fileId。
func (c *Client) EnsureFolder(ctx context.Context, root, rel string) (string, error) {
	if rel == "" || rel == "." {
		return root, nil
	}
	cur := root
	for _, seg := range strings.Split(strings.Trim(rel, "/"), "/") {
		if seg == "" {
			continue
		}
		items, _, err := c.List(ctx, cur, "", 200)
		if err != nil {
			return "", err
		}
		found := ""
		for _, it := range items {
			if it.IsDir && it.Name == seg {
				found = it.ID
				break
			}
		}
		if found == "" {
			found, err = c.CreateFolder(ctx, cur, seg)
			if err != nil {
				return "", err
			}
		}
		cur = found
	}
	return cur, nil
}

// Delete 批量删除（进回收站）。
func (c *Client) Delete(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/recyclebin/batchTrash", map[string]any{"fileIds": ids})
	if err != nil {
		return err
	}
	if !okCode(out) {
		return fmt.Errorf("删除失败: %s", snippet(raw))
	}
	return nil
}

func okCode(m map[string]any) bool {
	code := str(m["code"])
	if code == "" {
		if rc := str(m["resultCode"]); rc != "" {
			code = rc
		}
	}
	switch code {
	case "0000", "200", "0", "S_OK":
		return true
	}
	if b, ok := m["success"].(bool); ok {
		return b
	}
	return false
}
