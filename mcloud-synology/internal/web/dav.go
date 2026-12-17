package web

import (
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"mcloudsnc/internal/api"
)

// WebDAV：把云端网盘直接挂出来，给群晖 Cloud Sync、Windows 网络位置、macOS Finder、
// RaiDrive 这类客户端用。路径 1:1 映射到云盘根目录。
//
// 只实现客户端真正会用到的那部分：OPTIONS / PROPFIND / GET / HEAD / PUT / MKCOL /
// DELETE / MOVE / COPY / PROPPATCH / LOCK / UNLOCK。不支持 Range 之外的锁语义，
// LOCK 仅回一个 token，够 Windows / Finder 建文件用。

const davPrefix = "/dav"

type davHandler struct {
	s     *Server
	cache *davCache
}

func newDAV(s *Server) http.Handler {
	// 测试里会直接构造 Server，缓存可能还没建，这里补上。
	if s.davCache == nil {
		s.davCache = newDAVCache()
	}
	return &davHandler{s: s, cache: s.davCache}
}

func (d *davHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := d.s.cfg.Snapshot()
	if !c.DAVEnabled {
		http.Error(w, "WebDAV 未启用，请到「设置 → WebDAV 挂载」打开", http.StatusServiceUnavailable)
		return
	}
	if c.AuthHash == "" {
		http.Error(w, "还没设置页面访问账号，请先打开套件页面完成初始化", http.StatusServiceUnavailable)
		return
	}
	// OPTIONS 免认证：Finder / 资源管理器探测能力时还没带上凭据，
	// 这里先点头，后续请求再验账号（用的就是页面那套账号密码）。
	if r.Method != http.MethodOptions && !davAuthOK(r, c.AuthUser, c.AuthHash, d.s) {
		w.Header().Set("WWW-Authenticate", `Basic realm="mcloud-sync WebDAV"`)
		http.Error(w, "认证失败", http.StatusUnauthorized)
		return
	}

	cl := d.s.client()
	if cl == nil || cl.Token == "" {
		http.Error(w, "网盘未登录，请先在套件页面登录", http.StatusServiceUnavailable)
		return
	}

	// /dav 与 /dav/ 都当根
	p := strings.TrimPrefix(r.URL.Path, davPrefix)
	if p == "" {
		p = "/"
	}
	cloudPath, err := url.PathUnescape(p)
	if err != nil {
		http.Error(w, "路径编码有误", http.StatusBadRequest)
		return
	}
	cloudPath = cleanPath(cloudPath)

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()

	switch r.Method {
	case http.MethodOptions:
		d.options(w)
	case "PROPFIND":
		d.propfind(ctx, w, r, cl, cloudPath)
	case http.MethodGet, http.MethodHead:
		d.get(ctx, w, r, cl, cloudPath)
	case http.MethodPut:
		d.put(ctx, w, r, cl, cloudPath)
	case "MKCOL":
		d.mkcol(ctx, w, r, cl, cloudPath)
	case http.MethodDelete:
		d.del(ctx, w, r, cl, cloudPath)
	case "MOVE":
		d.moveCopy(ctx, w, r, cl, cloudPath, false)
	case "COPY":
		d.moveCopy(ctx, w, r, cl, cloudPath, true)
	case "PROPPATCH":
		// 不改属性，但必须回 207，否则 Finder / Windows 会认为属性设置失败
		d.proppatch(w)
	case "LOCK":
		d.lock(w)
	case "UNLOCK":
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", davAllow)
		http.Error(w, "不支持的方法", http.StatusMethodNotAllowed)
	}
}

const davAllow = "OPTIONS, GET, HEAD, PUT, DELETE, PROPFIND, PROPPATCH, MKCOL, COPY, MOVE, LOCK, UNLOCK"

// davAuthOK 用页面访问账号做 Basic 认证；pass 参数是已存好的密码摘要。
// 成功结果短暂缓存，避免一个目录页几十次请求反复跑 60,000 次迭代。
func davAuthOK(r *http.Request, user, hash string, s *Server) bool {
	u, p, ok := r.BasicAuth()
	if !ok || hash == "" {
		return false
	}
	if !strings.EqualFold(u, user) {
		// 用户名错也走一遍哈希，避免靠响应时间试探账号；不写缓存
		checkPassword(hash, p+"\x00x")
		return false
	}
	keySum := sha256.Sum256([]byte(hash + "\x00" + strings.ToLower(u) + "\x00" + p))
	key := string(keySum[:])
	now := time.Now()
	if s != nil {
		s.authMu.Lock()
		if exp, hit := s.authOK[key]; hit && now.Before(exp) {
			s.authMu.Unlock()
			return true
		}
		s.authMu.Unlock()
	}
	if !checkPassword(hash, p) {
		return false
	}
	if s != nil {
		s.authMu.Lock()
		if s.authOK == nil || len(s.authOK) > 256 {
			s.authOK = make(map[string]time.Time)
		}
		s.authOK[key] = now.Add(5 * time.Minute)
		s.authMu.Unlock()
	}
	return true
}

func cleanPath(p string) string {
	p = path.Clean("/" + strings.TrimPrefix(p, "/"))
	if p == "" || p == "." {
		return "/"
	}
	return p
}

func (d *davHandler) options(w http.ResponseWriter) {
	w.Header().Set("DAV", "1, 2")
	w.Header().Set("MS-Author-Via", "DAV")
	w.Header().Set("Allow", davAllow)
	w.Header().Set("Accept-Ranges", "bytes")
	w.WriteHeader(http.StatusOK)
}

// ---- 路径解析 ----

// davResolve 把云端路径解析成 (fileId, 条目)。根目录返回 "/" 且条目为目录。
// 带缓存：同一路径 5 分钟内不再走「逐段 List」。
func (d *davHandler) davResolve(ctx context.Context, cl *api.Client, p string) (string, api.Entry, error) {
	if p == "/" {
		return "/", api.Entry{ID: "/", Name: "", IsDir: true, UpdatedAt: time.Now().Unix()}, nil
	}
	if id, ent, ok := d.cache.path(p); ok {
		return id, ent, nil
	}
	pid, err := d.davResolveDir(ctx, cl, path.Dir(p))
	if err != nil {
		return "", api.Entry{}, err
	}
	items, err := d.davListDir(ctx, cl, pid)
	if err != nil {
		return "", api.Entry{}, err
	}
	name := path.Base(p)
	for _, it := range items {
		if it.Name == name {
			d.cache.putPath(p, it.ID, it)
			return it.ID, it, nil
		}
	}
	for _, it := range items {
		if strings.EqualFold(it.Name, name) {
			d.cache.putPath(p, it.ID, it)
			return it.ID, it, nil
		}
	}
	return "", api.Entry{}, os.ErrNotExist
}

// davResolveDir 只解析目录：优先用「路径缓存里的 fileId」，
// 没有再逐段走 ResolvePath，并把每一段的结果都塞进路径缓存。
func (d *davHandler) davResolveDir(ctx context.Context, cl *api.Client, dir string) (string, error) {
	dir = cleanPath(dir)
	if dir == "/" {
		return "/", nil
	}
	if id, _, ok := d.cache.path(dir); ok {
		return id, nil
	}
	// 逐段解析，但每段都先查缓存：同一目录树里连续点文件时，只有第一下会真的请求云端。
	segs := strings.Split(strings.Trim(dir, "/"), "/")
	parent := "/"
	cur := ""
	for _, seg := range segs {
		cur += "/" + seg
		if id, _, ok := d.cache.path(cur); ok {
			parent = id
			continue
		}
		items, err := d.davListDir(ctx, cl, parent)
		if err != nil {
			return "", err
		}
		found := ""
		var hit api.Entry
		for _, it := range items {
			if it.Name == seg {
				found, hit = it.ID, it
				break
			}
		}
		if found == "" {
			for _, it := range items {
				if strings.EqualFold(it.Name, seg) {
					found, hit = it.ID, it
					break
				}
			}
		}
		if found == "" {
			return "", os.ErrNotExist
		}
		d.cache.putPath(cur, found, hit)
		parent = found
	}
	return parent, nil
}

// davListDir 列目录，带短 TTL 缓存：客户端打开一个文件夹常会连发好几次 PROPFIND。
func (d *davHandler) davListDir(ctx context.Context, cl *api.Client, dirID string) ([]api.Entry, error) {
	if items, ok := d.cache.dir(dirID); ok {
		return items, nil
	}
	items, _, err := cl.List(ctx, dirID, "", 1000)
	if err != nil {
		return nil, err
	}
	d.cache.putDir(dirID, items)
	return items, nil
}

func davHref(p string, isDir bool) string {
	u := davPrefix + p
	if u == davPrefix {
		u = davPrefix + "/"
	}
	segs := strings.Split(u, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	out := strings.Join(segs, "/")
	if isDir && !strings.HasSuffix(out, "/") {
		out += "/"
	}
	return out
}

func davTime(ts int64) string {
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	return time.Unix(ts, 0).UTC().Format(http.TimeFormat)
}

// davHTTP 下载用长连接客户端：几十 GB 的 iso 可能走很久，不能设总超时。
// 连接池放宽 + 长空闲复用，避免每个 Range 请求都重做一次 TLS 握手（视频拖动时特别明显）。
var davHTTP = &http.Client{
	Timeout: 0,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       120 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		ForceAttemptHTTP2:     true,
	},
}

func (d *davHandler) propfind(ctx context.Context, w http.ResponseWriter, r *http.Request, cl *api.Client, p string) {
	depth := strings.TrimSpace(r.Header.Get("Depth"))
	if depth == "" {
		depth = "1"
	}
	id, ent, err := d.davResolve(ctx, cl, p)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	type node struct {
		Path string
		Ent  api.Entry
	}
	nodes := []node{{Path: p, Ent: ent}}
	if depth != "0" && ent.IsDir {
		items, err := d.davListDir(ctx, cl, id)
		if err != nil {
			http.Error(w, "列目录失败: "+err.Error(), http.StatusBadGateway)
			return
		}
		for _, it := range items {
			child := strings.TrimSuffix(p, "/") + "/" + it.Name
			if p == "/" {
				child = "/" + it.Name
			}
			nodes = append(nodes, node{Path: child, Ent: it})
		}
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	b.WriteString(`<D:multistatus xmlns:D="DAV:">`)
	for _, n := range nodes {
		name := n.Ent.Name
		if n.Path == "/" {
			name = "网盘"
		}
		b.WriteString(`<D:response><D:href>`)
		b.WriteString(xmlEscape(davHref(n.Path, n.Ent.IsDir)))
		b.WriteString(`</D:href><D:propstat><D:prop>`)
		b.WriteString(`<D:displayname>` + xmlEscape(name) + `</D:displayname>`)
		if n.Ent.IsDir {
			b.WriteString(`<D:resourcetype><D:collection/></D:resourcetype>`)
			b.WriteString(`<D:getcontentlength>0</D:getcontentlength>`)
		} else {
			b.WriteString(`<D:resourcetype/>`)
			b.WriteString(`<D:getcontentlength>` + strconv.FormatInt(n.Ent.Size, 10) + `</D:getcontentlength>`)
			b.WriteString(`<D:getcontenttype>` + xmlEscape(davMIME(name)) + `</D:getcontenttype>`)
			b.WriteString(`<D:getetag>"` + xmlEscape(n.Ent.ID) + `"</D:getetag>`)
		}
		b.WriteString(`<D:getlastmodified>` + davTime(n.Ent.UpdatedAt) + `</D:getlastmodified>`)
		b.WriteString(`<D:creationdate>` + time.Unix(n.Ent.UpdatedAt, 0).UTC().Format(time.RFC3339) + `</D:creationdate>`)
		if n.Ent.IsDir {
			b.WriteString(`<D:supportedlock><D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry></D:supportedlock>`)
		}
		b.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
	}
	b.WriteString(`</D:multistatus>`)

	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, b.String())
}

func (d *davHandler) proppatch(w http.ResponseWriter) {
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
}

// LOCK 只回一个假 token：文字处理软件 / Finder 靠它才肯写文件。
func (d *davHandler) lock(w http.ResponseWriter) {
	token := "opaquelocktoken:" + fmt.Sprintf("%x", time.Now().UnixNano())
	w.Header().Set("Lock-Token", "<"+token+">")
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock>`+
		`<D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>infinity</D:depth>`+
		`<D:timeout>Second-3600</D:timeout><D:locktoken><D:href>`+token+`</D:href></D:locktoken>`+
		`</D:activelock></D:lockdiscovery></D:prop>`)
}

// ---- 读 ----

func (d *davHandler) get(ctx context.Context, w http.ResponseWriter, r *http.Request, cl *api.Client, p string) {
	_, ent, err := d.davResolve(ctx, cl, p)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if ent.IsDir {
		http.Error(w, "这是一个目录，不是文件", http.StatusMethodNotAllowed)
		return
	}

	// HEAD 只需要元数据：直接回，省掉「取直链 + 连存储」两次往返。
	// 资源管理器/预览器打开文件前几乎都会先来一发 HEAD，这一下能省 0.5–1 秒。
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", davMIME(ent.Name))
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Last-Modified", davTime(ent.UpdatedAt))
		w.Header().Set("ETag", `"`+ent.ID+`"`)
		if ent.Size > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(ent.Size, 10))
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	rng := r.Header.Get("Range")
	u, cached := d.cache.url(ent.ID)
	if !cached {
		u, err = cl.DownloadURL(ctx, ent.ID)
		if err != nil {
			http.Error(w, "取下载地址失败: "+err.Error(), http.StatusBadGateway)
			return
		}
		d.cache.putURL(ent.ID, u)
	}

	resp, err := davOpen(ctx, u, rng)
	// 直链带签名，过一段时间会失效（403/404）。这时丢掉缓存换一条新的重试一次，
	// 客户端完全无感。
	if (err != nil || resp.StatusCode >= 400) && cached {
		if resp != nil {
			resp.Body.Close()
		}
		d.cache.dropURL(ent.ID)
		if u2, e2 := cl.DownloadURL(ctx, ent.ID); e2 == nil {
			d.cache.putURL(ent.ID, u2)
			resp, err = davOpen(ctx, u2, rng)
		}
	}
	if err != nil {
		http.Error(w, "下载失败: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		http.Error(w, fmt.Sprintf("云端返回 HTTP %d", resp.StatusCode), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", davMIME(ent.Name))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Last-Modified", davTime(ent.UpdatedAt))
	w.Header().Set("ETag", `"`+ent.ID+`"`)
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		w.Header().Set("Content-Range", cr)
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	} else if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	w.WriteHeader(resp.StatusCode)

	// 256 KB 缓冲：默认 32 KB 在千兆网下会成为瓶颈，大文件尤其明显。
	buf := make([]byte, 256<<10)
	_, _ = io.CopyBuffer(w, resp.Body, buf)
}

// davOpen 向上游存储要一段数据（带 Range 时只取需要的部分）。
func davOpen(ctx context.Context, u, rng string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	return davHTTP.Do(req)
}

// ---- 写 ----

func (d *davHandler) put(ctx context.Context, w http.ResponseWriter, r *http.Request, cl *api.Client, p string) {
	if p == "/" {
		http.Error(w, "不能往根目录写文件", http.StatusForbidden)
		return
	}
	parent := path.Dir(p)
	name := path.Base(p)
	pid, err := d.davResolveDir(ctx, cl, parent)
	if err != nil {
		http.Error(w, "上级目录不存在: "+err.Error(), http.StatusConflict)
		return
	}

	// 套件自己的单文件上限（云端权益限制）在这里也拦一道，免得客户端重试到天亮
	if limit := d.s.cfg.Snapshot().MaxUploadSize; limit > 0 && r.ContentLength > 0 && r.ContentLength > limit {
		http.Error(w, "文件超过单文件上限", http.StatusInsufficientStorage)
		return
	}

	existed := false
	if _, _, err := d.davResolve(ctx, cl, p); err == nil {
		existed = true
	}

	tmpDir, err := os.MkdirTemp("", "dav-put-")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.RemoveAll(tmpDir)
	tmp := path.Join(tmpDir, name)
	f, err := os.Create(tmp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	n, err := io.Copy(f, r.Body)
	cerr := f.Close()
	if err != nil || cerr != nil {
		http.Error(w, "接收上传内容失败", http.StatusBadRequest)
		return
	}
	// 客户端用 chunked 上传时拿不到 Content-Length，这里用实际字节数再拦一次
	if limit := d.s.cfg.Snapshot().MaxUploadSize; limit > 0 && n > limit {
		http.Error(w, "文件超过单文件上限", http.StatusInsufficientStorage)
		return
	}
	if _, err := cl.Upload(ctx, pid, tmp); err != nil {
		http.Error(w, "上传到网盘失败: "+err.Error(), http.StatusBadGateway)
		return
	}
	d.s.log.Printf("[dav] 上传 %s（%d 字节）", p, n)
	d.cache.Flush()

	// 覆盖已有文件时 204，新建时 201
	if existed {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (d *davHandler) mkcol(ctx context.Context, w http.ResponseWriter, r *http.Request, cl *api.Client, p string) {
	if p == "/" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, _, err := d.davResolve(ctx, cl, p); err == nil {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	pid, err := d.davResolveDir(ctx, cl, path.Dir(p))
	if err != nil {
		http.Error(w, "上级目录不存在", http.StatusConflict)
		return
	}
	if _, err := cl.CreateFolder(ctx, pid, path.Base(p)); err != nil {
		http.Error(w, "建目录失败: "+err.Error(), http.StatusBadGateway)
		return
	}
	d.cache.Flush()
	w.WriteHeader(http.StatusCreated)
}

func (d *davHandler) del(ctx context.Context, w http.ResponseWriter, r *http.Request, cl *api.Client, p string) {
	if p == "/" {
		http.Error(w, "不能删除根目录", http.StatusForbidden)
		return
	}
	id, _, err := d.davResolve(ctx, cl, p)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err := cl.Delete(ctx, []string{id}); err != nil {
		http.Error(w, "删除失败: "+err.Error(), http.StatusBadGateway)
		return
	}
	d.cache.Flush()
	w.WriteHeader(http.StatusNoContent)
}

func (d *davHandler) moveCopy(ctx context.Context, w http.ResponseWriter, r *http.Request, cl *api.Client, src string, isCopy bool) {
	destHdr := r.Header.Get("Destination")
	if destHdr == "" {
		http.Error(w, "缺少 Destination 头", http.StatusBadRequest)
		return
	}
	var destPath string
	if u, err := url.Parse(destHdr); err == nil {
		destPath = u.Path
	} else {
		destPath = destHdr
	}
	destPath = strings.TrimPrefix(destPath, davPrefix)
	if dp, err := url.PathUnescape(destPath); err == nil {
		destPath = dp
	}
	destPath = cleanPath(destPath)

	if src == "/" || destPath == "/" {
		http.Error(w, "不支持移动/复制根目录", http.StatusForbidden)
		return
	}

	srcID, _, err := d.davResolve(ctx, cl, src)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	destParentID, err := d.davResolveDir(ctx, cl, path.Dir(destPath))
	if err != nil {
		http.Error(w, "目标目录不存在", http.StatusConflict)
		return
	}
	destName := path.Base(destPath)

	existed := false
	if _, _, err := d.davResolve(ctx, cl, destPath); err == nil {
		existed = true
		if r.Header.Get("Overwrite") == "F" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
	}
	if err := cl.Transfer(ctx, []string{srcID}, destParentID, isCopy); err != nil {
		http.Error(w, "操作失败: "+err.Error(), http.StatusBadGateway)
		return
	}
	// 名字变了要再改一次名
	if oldName := path.Base(src); oldName != destName {
		if newID, _, err := d.davResolve(ctx, cl, destPath); err == nil {
			_ = cl.Rename(ctx, newID, destName)
		} else if items, _, e2 := cl.List(ctx, destParentID, "", 500); e2 == nil {
			for _, it := range items {
				if it.Name == oldName {
					_ = cl.Rename(ctx, it.ID, destName)
					break
				}
			}
		}
	}
	d.cache.Flush()
	if existed {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// ---- 小工具 ----

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func davMIME(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".iso":
		return "application/octet-stream"
	case ".txt", ".log":
		return "text/plain; charset=utf-8"
	case ".json":
		return "application/json"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".mp4":
		return "video/mp4"
	}
	return "application/octet-stream"
}
