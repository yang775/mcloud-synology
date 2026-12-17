package web

import (
	"strings"
	"sync"
	"time"

	"mcloudsnc/internal/api"
)

// davCache 是 WebDAV 的热点缓存。挂载后客户端的行为很有规律：
// 打开目录先 PROPFIND 拿一遍列表，双击文件又 HEAD + GET 两次，
// 播放视频几十个 Range 请求打到同一个文件上。
// 每个请求都去云端走一遍「逐段解析路径 + 列目录 + 取下载直链」，一次就是 4–5 个串行往返，
// 所以点一下文件要等好几秒。这里把三样东西缓存住：
//
//	dirs  目录列表（fileId -> 条目），TTL 短，挂载后浏览最受益
//	paths 路径 -> (fileId, 条目)，TTL 长一些，省掉「逐段 List」
//	urls  文件下载直链，签名地址，TTL 更短；过期由调用方重取
//
// 写入类操作（PUT/MKCOL/DELETE/MOVE/COPY）直接整体清空——DAV 的写操作本来就不多，
// 用清空换「绝不会因为缓存给出错的列表」，比精细失效划算。
type davCache struct {
	mu    sync.Mutex
	dirs  map[string]davDirEntry
	paths map[string]davPathEntry
	urls  map[string]davURLEntry

	dirTTL  time.Duration
	pathTTL time.Duration
	urlTTL  time.Duration
}

type davDirEntry struct {
	items []api.Entry
	at    time.Time
}

type davPathEntry struct {
	id string
	ent api.Entry
	at  time.Time
}

type davURLEntry struct {
	url string
	at  time.Time
}

func newDAVCache() *davCache {
	return &davCache{
		dirs:    make(map[string]davDirEntry),
		paths:   make(map[string]davPathEntry),
		urls:    make(map[string]davURLEntry),
		dirTTL:  20 * time.Second,
		pathTTL: 5 * time.Minute,
		urlTTL:  2 * time.Minute,
	}
}

func (c *davCache) dir(id string) ([]api.Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.dirs[id]
	if !ok || time.Since(e.at) > c.dirTTL {
		return nil, false
	}
	return e.items, true
}

func (c *davCache) putDir(id string, items []api.Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.dirs) > 512 {
		c.dirs = make(map[string]davDirEntry)
	}
	c.dirs[id] = davDirEntry{items: items, at: time.Now()}
}

func (c *davCache) path(p string) (string, api.Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.paths[p]
	if !ok || time.Since(e.at) > c.pathTTL {
		return "", api.Entry{}, false
	}
	return e.id, e.ent, true
}

func (c *davCache) putPath(p, id string, ent api.Entry) {
	// 只缓存「解析成功」的结果：不存在的路径不缓存，免得刚建好目录还看不到。
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.paths) > 4096 {
		c.paths = make(map[string]davPathEntry)
	}
	c.paths[p] = davPathEntry{id: id, ent: ent, at: time.Now()}
}

// 子路径前缀失效：PUT/DELETE 一个文件后，它的祖先目录列表也脏了，
// 但整体清空代价更小，所以这里只给「精确删一条」的场景用。
func (c *davCache) dropPath(p string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.paths, p)
}

func (c *davCache) url(fileID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.urls[fileID]
	if !ok || time.Since(e.at) > c.urlTTL {
		return "", false
	}
	return e.url, true
}

func (c *davCache) putURL(fileID, u string) {
	if u == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.urls) > 512 {
		c.urls = make(map[string]davURLEntry)
	}
	c.urls[fileID] = davURLEntry{url: u, at: time.Now()}
}

func (c *davCache) dropURL(fileID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.urls, fileID)
}

// Flush 清空全部缓存（任何写操作之后调用）。
func (c *davCache) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dirs = make(map[string]davDirEntry)
	c.paths = make(map[string]davPathEntry)
	c.urls = make(map[string]davURLEntry)
}

// pathPrefix 判断 p 是否在 dir 之下，供失效逻辑使用。
func pathPrefix(dir, p string) bool {
	if dir == "/" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}