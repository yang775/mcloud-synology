package api

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Mkdir 在云端创建文件夹（复用 files.go 里的 CreateFolder）。
func (c *Client) Mkdir(ctx context.Context, parentID, name string) (Entry, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Entry{}, errors.New("文件夹名不能为空")
	}
	if parentID == "" {
		parentID = "/"
	}
	id, err := c.CreateFolder(ctx, parentID, name)
	if err != nil {
		return Entry{}, err
	}
	return Entry{ID: id, Name: name, ParentID: parentID, IsDir: true}, nil
}

// Rename 重命名云端文件或文件夹。
func (c *Client) Rename(ctx context.Context, fileID, name string) error {
	if fileID == "" {
		return errors.New("缺少 fileId")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("名称不能为空")
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/file/update", map[string]any{
		"fileId": fileID,
		"name":   name,
	})
	if err != nil {
		return err
	}
	if !okCode(out) {
		return fmt.Errorf("重命名失败: %s", firstStr(out, "message", "desc", "resultMsg")+" "+snippet(raw))
	}
	return nil
}

// DeleteOne 删除云端单个文件或文件夹（进回收站）。
func (c *Client) DeleteOne(ctx context.Context, fileID string) error {
	if fileID == "" {
		return errors.New("缺少 fileId")
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/recyclebin/batchTrash", map[string]any{
		"fileIds": []string{fileID},
	})
	if err != nil {
		return err
	}
	if !okCode(out) {
		return fmt.Errorf("删除失败: %s", firstStr(out, "message", "desc", "resultMsg")+" "+snippet(raw))
	}
	return nil
}

// Quota 查询个人云空间用量。接口在不同账号上字段名不完全一致，这里多认几种。
func (c *Client) Quota(ctx context.Context) (total, used int64, raw map[string]any, err error) {
	body := map[string]any{}
	if c.UserDomainID != "" {
		body["userDomainId"] = c.UserDomainID
	}
	out, rawBytes, err := c.PostJSON(ctx, "/user/disk/quota/detail", body)
	if err != nil {
		return 0, 0, nil, err
	}
	if !okCode(out) {
		return 0, 0, out, fmt.Errorf("查询空间失败: %s", firstStr(out, "message", "desc", "resultMsg"))
	}
	data, _ := out["data"].(map[string]any)
	if data == nil {
		data = out
	}
	// 割接接口常见多包一层 data
	if inner, ok := data["data"].(map[string]any); ok {
		data = inner
	}
	total = pickBytes(data,
		"totalSize", "totalSpace", "totalCapacity", "capacity", "total", "allSize", "diskTotal")
	used = pickBytes(data,
		"usedSize", "usedSpace", "usedCapacity", "used", "useSize", "diskUsed", "occupiedSize")
	if total == 0 {
		// 有些返回把总量塞在嵌套对象里
		for _, k := range []string{"diskInfo", "spaceInfo", "quotaInfo", "info"} {
			if m, ok := data[k].(map[string]any); ok {
				if total == 0 {
					total = pickBytes(m, "totalSize", "totalSpace", "capacity", "total")
				}
				if used == 0 {
					used = pickBytes(m, "usedSize", "usedSpace", "used", "useSize")
				}
			}
		}
	}
	// 割接接口用 MB 单位的 diskSize / freeDiskSize：总量 = diskSize，已用 = diskSize - freeDiskSize
	if total == 0 {
		if mb := pickBytes(data, "diskSize", "totalDiskSize", "diskTotalSize"); mb > 0 {
			total = mb * 1024 * 1024
			if free := pickBytes(data, "freeDiskSize", "freeSize", "remainSize", "freeSpace"); free > 0 {
				used = (mb - free) * 1024 * 1024
			}
		}
	}
	if used == 0 && total > 0 {
		if free := pickBytes(data, "freeDiskSize", "freeSize", "remainSize", "freeSpace"); free > 0 {
			used = total - free*1024*1024
			if used < 0 {
				used = 0
			}
		}
	}
	_ = rawBytes
	return total, used, data, nil
}

func pickBytes(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case float64:
			return int64(t)
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64); err == nil {
				return n
			}
			if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
				return int64(f)
			}
		}
	}
	return 0
}

// ResolvePath 把 "/a/b" 这样的云端路径解析成 fileId。
// 若某一段没匹配到，返回 matched=false 和已解析到的上一层 id，调用方可据此报错。
func (c *Client) ResolvePath(ctx context.Context, p string) (fileID string, err error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "/", nil
	}
	segs := strings.Split(strings.Trim(p, "/"), "/")
	parent := "/"
	var lastCount int
	var lastNames []string
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		items, _, err := c.List(ctx, parent, "", 200)
		if err != nil {
			return "", err
		}
		lastCount = len(items)
		lastNames = lastNames[:0]
		for j, it := range items {
			if j >= 8 {
				break
			}
			lastNames = append(lastNames, it.Name)
		}
		found := ""
		for _, it := range items {
			if it.Name == seg {
				found = it.ID
				break
			}
		}
		if found == "" {
			// 大小写不敏感兜底
			for _, it := range items {
				if strings.EqualFold(it.Name, seg) {
					found = it.ID
					break
				}
			}
		}
		if found == "" {
			where := "/"
			if i > 0 {
				where = "上一级目录"
			}
			return "", fmt.Errorf("云端路径不存在：/%s（%s返回 %d 个条目：%s）",
				strings.Join(segs[:i+1], "/"), where, lastCount, strings.Join(lastNames, "、"))
		}
		parent = found
	}
	return parent, nil
}

// ResolveRemote 兼容两种写法：直接写 fileId，或写 /a/b 这样的路径。
func (c *Client) ResolveRemote(ctx context.Context, remote string) (string, error) {
	remote = strings.TrimSpace(remote)
	if remote == "" || remote == "/" {
		return "/", nil
	}
	if !strings.HasPrefix(remote, "/") {
		// 不是路径写法，当作 fileId 直接使用
		return remote, nil
	}
	return c.ResolvePath(ctx, remote)
}

// Transfer 把一批文件/文件夹移动或复制到目标目录（云端是异步任务，这里等到结束）。
func (c *Client) Transfer(ctx context.Context, ids []string, toParent string, copyMode bool) error {
	if len(ids) == 0 {
		return errors.New("没有选中文件")
	}
	if toParent == "" {
		toParent = "/"
	}
	endpoint := "/hcy/file/batchMove"
	if copyMode {
		endpoint = "/hcy/file/batchCopy"
	}
	body := map[string]any{
		"userId":         c.UserDomainID,
		"userDomainId":   c.UserDomainID,
		"fileIds":        ids,
		"toParentFileId": toParent,
	}
	out, raw, err := c.PostJSON(ctx, endpoint, body)
	if err != nil {
		return err
	}
	if !okCode(out) {
		return fmt.Errorf("操作失败: %s", firstStr(out, "message", "desc", "resultMsg")+" "+snippet(raw))
	}
	if taskID := str(dig(out, "taskId", "taskID")); taskID != "" {
		return c.waitTask(ctx, taskID)
	}
	return nil
}

// waitTask 轮询 /hcy/task/get，最多等 40 秒。任务报表里的完成态字段各版本不同，这里只判断明显的失败。
func (c *Client) waitTask(ctx context.Context, taskID string) error {
	deadline := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
		out, _, err := c.PostJSON(ctx, "/hcy/task/get", map[string]any{
			"taskId": taskID,
			"taskID": taskID,
			"accountInfo": map[string]any{
				"userDomainId": c.UserDomainID,
				"accountType":  "1",
			},
		})
		if err != nil {
			continue
		}
		if !okCode(out) {
			continue
		}
		status := str(dig(out, "taskStatus", "status", "taskState"))
		switch status {
		case "3", "4", "FAIL", "fail", "FAILED", "failed":
			return fmt.Errorf("云端任务失败（状态 %s）", status)
		}
		done := false
		for _, k := range []string{"finished", "taskFinished", "complete"} {
			if b, ok := dig(out, k).(bool); ok && b {
				done = true
			}
		}
		if p := dig(out, "progress", "taskProgress"); p != nil {
			if f, ok := p.(float64); ok && f >= 100 {
				done = true
			}
		}
		if done {
			// 有些账号靠 successCount/totalCount 判断
			if total := dig(out, "totalCount"); total != nil {
				if f, ok := total.(float64); ok && f > 0 {
					if succ := dig(out, "successCount"); succ != nil {
						if fs, ok := succ.(float64); ok && fs < f {
							return fmt.Errorf("云端任务部分失败（%v/%v）", fs, f)
						}
					}
				}
			}
			return nil
		}
	}
	return nil
}
