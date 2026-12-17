package api

import (
	"context"
	"fmt"
	"strings"
)

// 回收站、收藏、全盘搜索接口依据移动云盘相关接口文档整理，请求体字段如下：
//
//	/hcy/recyclebin/list         {pageInfo:{pageCursor,pageSize}}
//	/hcy/recyclebin/batchRestore {fileIds:[...]}
//	/hcy/recyclebin/clear        {}
//	/hcy/bookmark/listFiles      {pageInfo:{...},orderBy,orderDirection,imageThumbnailStyleList}
//	/hcy/bookmark/addFiles       {fileIds:[...]}
//	/hcy/bookmark/removeFiles    {fileIds:[...]}
//	/search/SearchFile           {conditions:{keyword,type},showInfo:{sortInfos:[],startNum,stopNum}}
//
// 返回结构各接口略有差异（data.data.items / data.items / rows），这里统一用宽松解析，
// 认不出来就返回空列表 + 原始报错，宁可少显示也不猜错。

// RecycleList 取回收站一页。
func (c *Client) RecycleList(ctx context.Context, cursor string, pageSize int) ([]Entry, string, error) {
	if pageSize <= 0 {
		pageSize = 100
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/recyclebin/list", map[string]any{
		"pageInfo": map[string]any{"pageCursor": cursor, "pageSize": pageSize},
	})
	if err != nil {
		return nil, "", err
	}
	if !okCode(out) {
		return nil, "", fmt.Errorf("读回收站失败: %s", snippet(raw))
	}
	return entriesFrom(out), str(dig(out, "nextPageCursor", "pageCursor", "nextCursor")), nil
}

// RecycleRestore 把回收站里的条目恢复到原位置。
func (c *Client) RecycleRestore(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return fmt.Errorf("没有选择条目")
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/recyclebin/batchRestore", map[string]any{"fileIds": ids})
	if err != nil {
		return err
	}
	if !okCode(out) {
		return fmt.Errorf("恢复失败: %s", snippet(raw))
	}
	return nil
}

// RecycleClear 清空回收站（不可恢复）。
func (c *Client) RecycleClear(ctx context.Context) error {
	out, raw, err := c.PostJSON(ctx, "/hcy/recyclebin/clear", map[string]any{})
	if err != nil {
		return err
	}
	if !okCode(out) {
		return fmt.Errorf("清空回收站失败: %s", snippet(raw))
	}
	return nil
}

// BookmarkList 取收藏夹一页。
func (c *Client) BookmarkList(ctx context.Context, cursor string, pageSize int) ([]Entry, string, error) {
	if pageSize <= 0 {
		pageSize = 100
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/bookmark/listFiles", map[string]any{
		"pageInfo":                map[string]any{"pageCursor": cursor, "pageSize": pageSize},
		"orderBy":                 "name",
		"orderDirection":          "ASC",
		"imageThumbnailStyleList": []string{"Small", "Middle", "Big", "Large"},
	})
	if err != nil {
		return nil, "", err
	}
	if !okCode(out) {
		return nil, "", fmt.Errorf("读收藏失败: %s", snippet(raw))
	}
	return entriesFrom(out), str(dig(out, "nextPageCursor", "pageCursor", "nextCursor")), nil
}

// BookmarkSet 批量加入（add=true）或取消收藏。
func (c *Client) BookmarkSet(ctx context.Context, ids []string, add bool) error {
	if len(ids) == 0 {
		return fmt.Errorf("没有选择条目")
	}
	p := "/hcy/bookmark/addFiles"
	if !add {
		p = "/hcy/bookmark/removeFiles"
	}
	out, raw, err := c.PostJSON(ctx, p, map[string]any{"fileIds": ids})
	if err != nil {
		return err
	}
	if !okCode(out) {
		if add {
			return fmt.Errorf("加入收藏失败: %s", snippet(raw))
		}
		return fmt.Errorf("取消收藏失败: %s", snippet(raw))
	}
	return nil
}

// Search 全盘按文件名搜索。keyword 为空时返回空结果。
func (c *Client) Search(ctx context.Context, keyword string, limit int) ([]Entry, int, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, 0, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out, raw, err := c.PostJSON(ctx, "/search/SearchFile", map[string]any{
		"conditions": map[string]any{
			"keyword": keyword,
			"type":    0,
		},
		"showInfo": map[string]any{
			"sortInfos": []any{},
			"startNum":  1,
			"stopNum":   limit,
		},
	})
	if err != nil {
		return nil, 0, err
	}
	if !okCode(out) {
		return nil, 0, fmt.Errorf("搜索失败: %s", snippet(raw))
	}
	total := 0
	if v := num(dig(out, "total", "totalSize", "totalCount")); v > 0 {
		total = int(v)
	}
	items := entriesFrom(out)
	return items, total, nil
}

// entriesFrom 把各种返回结构里的条目数组提取出来并转成 Entry。
// 搜索接口多一层 rows，回收站/收藏跟列目录同构。
func entriesFrom(out map[string]any) []Entry {
	var raw []any
	res := make([]Entry, 0, 16)
	if rows, ok := out["rows"].([]any); ok {
		raw = rows
	} else {
		raw = extractItems(out)
	}
	for _, it := range raw {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		e := parseEntry(m)
		if e.ID == "" {
			continue
		}
		// 搜索/回收站会把原路径放在 namePath（数组或字符串）里，方便原地定位
		switch v := m["namePath"].(type) {
		case string:
			e.Path = v
		case []any:
			var parts []string
			for _, p := range v {
				if s := str(p); s != "" {
					parts = append(parts, s)
				}
			}
			e.Path = "/" + strings.Join(parts, "/")
		}
		if e.Path == "" {
			e.Path = firstStr(m, "path", "parentPath")
		}
		res = append(res, e)
	}
	return res
}

// RecyclePreview 仅用于调试：把回收站首页原样返回，方便在页面上核对字段名。
func (c *Client) RecyclePreview(ctx context.Context) (map[string]any, error) {
	out, _, err := c.PostJSON(ctx, "/hcy/recyclebin/list", map[string]any{
		"pageInfo": map[string]any{"pageCursor": "", "pageSize": 3},
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
