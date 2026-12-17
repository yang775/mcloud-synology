package web

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"mcloudsnc/internal/config"
)

// fakeCloud 是个极简的「云端」：只实现 WebDAV 这几条路会用到的接口，
// 文件内容放内存，够验证 PROPFIND/GET/PUT/MKCOL/DELETE/MOVE 的行为。
type fakeCloud struct {
	mu    sync.Mutex
	nodes map[string]*fakeNode // key: "/a/b"
	body  map[string][]byte    // fileId -> 内容
	seq   int
	// 调用计数：用来验证缓存真的省掉了云端往返
	listCalls int
	urlCalls  int
}

type fakeNode struct {
	id   string
	name string
	dir  bool
	size int
}

func newFakeCloud() *fakeCloud {
	f := &fakeCloud{nodes: map[string]*fakeNode{}, body: map[string][]byte{}}
	f.nodes["/"] = &fakeNode{id: "/", name: "", dir: true}
	return f
}

func (f *fakeCloud) id() string { f.seq++; return "id" + itoa(f.seq) }

func itoa(n int) string { return strconv.Itoa(n) }

func (f *fakeCloud) put(p string, n *fakeNode) { f.nodes[p] = n }

func (f *fakeCloud) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/hcy/file/list", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.listCalls++
		f.mu.Unlock()
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		parent := strOf(in["parentFileId"])
		f.mu.Lock()
		items := []map[string]any{}
		for p, n := range f.nodes {
			if p == "/" || parentOf(p) != parent {
				continue
			}
			typ := "file"
			if n.dir {
				typ = "folder"
			}
			items = append(items, map[string]any{
				"fileId": n.id, "name": n.name, "size": n.size,
				"type": typ, "updatedAt": 1765000000000,
			})
		}
		f.mu.Unlock()
		writeJSON(w, map[string]any{"code": "0000", "data": map[string]any{
			"data": map[string]any{"items": items, "nextPageCursor": ""}}})
	})
	mux.HandleFunc("/hcy/file/create", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		name := strOf(in["name"])
		parent := strOf(in["parentFileId"])
		dir := strOf(in["type"]) == "folder"
		f.mu.Lock()
		full := join(parent, name)
		n := &fakeNode{id: f.id(), name: name, dir: dir}
		if !dir {
			n.size = int(numOfAny(in["size"]))
			f.body[n.id] = []byte(strings.Repeat("x", n.size))
		}
		f.put(full, n)
		f.mu.Unlock()
		// 一律走「秒传」：客户端随后会 VerifyRemote，能看到同名同大小即算成功
		writeJSON(w, map[string]any{"code": "0000", "data": map[string]any{
			"fileId": n.id, "rapidUpload": true}})
	})
	mux.HandleFunc("/hcy/file/getDownloadUrl", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.urlCalls++
		f.mu.Unlock()
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		writeJSON(w, map[string]any{"code": "0000", "data": map[string]any{
			"downloadUrl": "http://" + r.Host + "/dl/" + strOf(in["fileId"])}})
	})
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/dl/")
		f.mu.Lock()
		b := f.body[id]
		f.mu.Unlock()
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.WriteHeader(200)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/hcy/recyclebin/batchTrash", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			FileIDs []string `json:"fileIds"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		for p, n := range f.nodes {
			for _, id := range in.FileIDs {
				if n.id == id {
					delete(f.nodes, p)
				}
			}
		}
		f.mu.Unlock()
		writeJSON(w, map[string]any{"code": "0000"})
	})
	mux.HandleFunc("/hcy/file/batchMove", func(w http.ResponseWriter, r *http.Request) { f.transfer(w, r) })
	mux.HandleFunc("/hcy/file/batchCopy", func(w http.ResponseWriter, r *http.Request) { f.transfer(w, r) })
	mux.HandleFunc("/hcy/file/update", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		id := strOf(in["fileId"])
		name := strOf(in["name"])
		f.mu.Lock()
		for p, n := range f.nodes {
			if n.id == id {
				n.name = name
				delete(f.nodes, p)
				f.nodes[join(parentOf(p), name)] = n
			}
		}
		f.mu.Unlock()
		writeJSON(w, map[string]any{"code": "0000"})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": "0000", "data": map[string]any{}})
	})
	return mux
}

func (f *fakeCloud) transfer(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	to := strOf(in["toParentId"])
	ids := []string{}
	if arr, ok := in["fileIds"].([]any); ok {
		for _, x := range arr {
			ids = append(ids, strOf(x))
		}
	}
	f.mu.Lock()
	for p, n := range f.nodes {
		for _, id := range ids {
			if n.id != id {
				continue
			}
			delete(f.nodes, p)
			cp := *n
			cp.id = f.id()
			f.nodes[join(to, n.name)] = &cp
		}
	}
	f.mu.Unlock()
	writeJSON(w, map[string]any{"code": "0000"})
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}

func numOfAny(v any) float64 {
	f, _ := v.(float64)
	return f
}

func parentOf(p string) string {
	if p == "/" {
		return ""
	}
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

func join(a, b string) string {
	if a == "/" {
		return "/" + b
	}
	return a + "/" + b
}

func newDAVTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.BaseURL = "http://placeholder"
		c.Token = "tkn"
		c.DAVEnabled = true
		c.AuthUser = "u"
		c.AuthHash = hashPassword("p")
		c.MaxUploadSize = 0
	})
	return &Server{cfg: cfg, log: log.New(io.Discard, "", 0)}, nil
}

func TestDAVAuth(t *testing.T) {
	s, _ := newDAVTestServer(t)
	h := newDAV(s)
	req := httptest.NewRequest("PROPFIND", "/dav/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("没带认证应该 401，实际 %d", rec.Code)
	}
	req.SetBasicAuth("u", "wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("密码错应该 401，实际 %d", rec.Code)
	}
}

func TestDAVDisabled(t *testing.T) {
	s, _ := newDAVTestServer(t)
	s.cfg.Update(func(c *config.Config) { c.DAVEnabled = false })
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("OPTIONS", "/dav/", nil)
	newDAV(s).ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("未启用应该 503，实际 %d", rec.Code)
	}
}

// 起一个完整链路：假云端 + 真 Client + WebDAV handler
func davE2E(t *testing.T) (*Server, *fakeCloud, *httptest.Server) {
	t.Helper()
	fc := newFakeCloud()
	cloud := httptest.NewServer(fc.handler())
	t.Cleanup(cloud.Close)
	s, _ := newDAVTestServer(t)
	// 客户端对 /hcy/* 会优先用 routerInfo 里的 personal 域名，测试里指到假云端
	s.cfg.Update(func(c *config.Config) {
		c.BaseURL = cloud.URL
		c.Router = map[string]string{"personal": cloud.URL, "user": cloud.URL}
	})
	fc.nodes["/"] = &fakeNode{id: "/", name: "", dir: true}
	return s, fc, cloud
}

func davDo(t *testing.T, h http.Handler, method, target string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	req.SetBasicAuth("u", "p")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDAVPropfindAndMkcol(t *testing.T) {
	s, _, _ := davE2E(t)
	h := newDAV(s)

	rec := davDo(t, h, "MKCOL", "/dav/备份", nil, nil)
	if rec.Code != 201 {
		t.Fatalf("MKCOL 应 201，实际 %d: %s", rec.Code, rec.Body.String())
	}
	// 再建一次应 405
	if rec := davDo(t, h, "MKCOL", "/dav/备份", nil, nil); rec.Code != 405 {
		t.Fatalf("重复 MKCOL 应 405，实际 %d", rec.Code)
	}

	rec = davDo(t, h, "PROPFIND", "/dav/", nil, map[string]string{"Depth": "1"})
	if rec.Code != 207 {
		t.Fatalf("PROPFIND 应 207，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "备份") || !strings.Contains(rec.Body.String(), "multistatus") {
		t.Fatalf("PROPFIND 内容不对: %s", rec.Body.String())
	}
	var ms struct {
		Responses []struct {
			Href string `xml:"href"`
		} `xml:"response"`
	}
	if err := xml.Unmarshal(rec.Body.Bytes(), &ms); err != nil {
		t.Fatalf("返回的不是合法 XML: %v", err)
	}
	if len(ms.Responses) != 2 {
		t.Fatalf("根 + 1 个子目录应有 2 条 response，实际 %d", len(ms.Responses))
	}
}

func TestDAVPutGetDelete(t *testing.T) {
	s, fc, _ := davE2E(t)
	h := newDAV(s)

	body := strings.NewReader("hello dav")
	rec := davDo(t, h, "PUT", "/dav/a.txt", body, map[string]string{"Content-Length": "9"})
	if rec.Code != 201 {
		t.Fatalf("新建文件 PUT 应 201，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var id string
	for _, n := range fc.nodes {
		if n.name == "a.txt" {
			id = n.id
		}
	}
	if id == "" {
		t.Fatal("假云端里没生成 a.txt")
	}
	fc.mu.Lock()
	fc.body[id] = []byte("hello dav")
	fc.mu.Unlock()

	rec = davDo(t, h, "GET", "/dav/a.txt", nil, nil)
	if rec.Code != 200 || rec.Body.String() != "hello dav" {
		t.Fatalf("GET 失败: %d %q", rec.Code, rec.Body.String())
	}

	if rec := davDo(t, h, "DELETE", "/dav/a.txt", nil, nil); rec.Code != 204 {
		t.Fatalf("DELETE 应 204，实际 %d", rec.Code)
	}
	if rec := davDo(t, h, "GET", "/dav/a.txt", nil, nil); rec.Code != 404 {
		t.Fatalf("删除后 GET 应 404，实际 %d", rec.Code)
	}
}

func TestDAVMove(t *testing.T) {
	s, fc, cloud := davE2E(t)
	h := newDAV(s)
	fc.nodes["/x.txt"] = &fakeNode{id: "f1", name: "x.txt", size: 3}
	fc.body["f1"] = []byte("abc")

	rec := davDo(t, h, "MOVE", "/dav/x.txt", nil, map[string]string{
		"Destination": cloud.URL + "/dav/y.txt",
		"Overwrite":   "T",
	})
	if rec.Code != 201 {
		t.Fatalf("MOVE 应 201，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := fc.nodes["/y.txt"]; !ok {
		t.Fatalf("移动后应有 /y.txt，实际 %v", keysOf(fc.nodes))
	}
}

func keysOf(m map[string]*fakeNode) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

// WebDAV 慢的根因是「点一个文件＝解析路径 N 次 + 取直链 1 次 + 连存储 1 次」，
// 每次都串行往返云端。这个用例锁住优化后的形态：
// 第二次 GET 不再列目录、不再取直链；HEAD 完全不碰云端存储。
func TestDAVGetUsesCache(t *testing.T) {
	s, fc, _ := davE2E(t)
	fc.mu.Lock()
	fc.nodes["/big.iso"] = &fakeNode{id: "f-big", name: "big.iso", size: 6}
	fc.body["f-big"] = []byte("abcdef")
	fc.mu.Unlock()

	h := newDAV(s)
	// 第一次：会解析路径 + 取直链
	rec := davDo(t, h, "GET", "/dav/big.iso", nil, nil)
	if rec.Code != 200 || rec.Body.String() != "abcdef" {
		t.Fatalf("首次 GET 应 200 且内容正确，实际 %d %q", rec.Code, rec.Body.String())
	}
	fc.mu.Lock()
	listAfterFirst, urlAfterFirst := fc.listCalls, fc.urlCalls
	fc.mu.Unlock()

	// 第二次（模拟播放器的下一个 Range 请求）：目录和直链都该命中缓存
	rec = davDo(t, h, "GET", "/dav/big.iso", nil, map[string]string{"Range": "bytes=2-3"})
	if rec.Code != 200 && rec.Code != 206 {
		t.Fatalf("再次 GET 不该失败，实际 %d", rec.Code)
	}
	fc.mu.Lock()
	listAfterSecond, urlAfterSecond := fc.listCalls, fc.urlCalls
	fc.mu.Unlock()
	if listAfterSecond != listAfterFirst {
		t.Fatalf("第二次 GET 仍在列目录：%d -> %d", listAfterFirst, listAfterSecond)
	}
	if urlAfterSecond != urlAfterFirst {
		t.Fatalf("第二次 GET 仍在取直链：%d -> %d", urlAfterFirst, urlAfterSecond)
	}

	// HEAD 只回元数据，不该去取直链
	rec = davDo(t, h, "HEAD", "/dav/big.iso", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("HEAD 应 200，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Length"); got != "6" {
		t.Fatalf("HEAD 应从列表里给出 Content-Length=6，实际 %q", got)
	}
	fc.mu.Lock()
	urlAfterHead := fc.urlCalls
	fc.mu.Unlock()
	if urlAfterHead != urlAfterSecond {
		t.Fatalf("HEAD 不该取直链：%d -> %d", urlAfterSecond, urlAfterHead)
	}
}

// 写操作之后缓存必须失效，否则新传的文件在列表里看不到。
func TestDAVWriteFlushesCache(t *testing.T) {
	s, _, _ := davE2E(t)
	h := newDAV(s)
	if rec := davDo(t, h, "PROPFIND", "/dav/", nil, map[string]string{"Depth": "1"}); rec.Code != 207 {
		t.Fatalf("PROPFIND 应 207，实际 %d", rec.Code)
	}
	if rec := davDo(t, h, "MKCOL", "/dav/新目录", nil, nil); rec.Code != 201 {
		t.Fatalf("MKCOL 应 201，实际 %d: %s", rec.Code, rec.Body.String())
	}
	rec := davDo(t, h, "PROPFIND", "/dav/", nil, map[string]string{"Depth": "1"})
	if !strings.Contains(rec.Body.String(), "新目录") {
		t.Fatalf("新建目录后 PROPFIND 应立刻看得到: %s", rec.Body.String())
	}
}
