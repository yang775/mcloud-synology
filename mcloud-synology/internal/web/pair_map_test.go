package web

import (
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mcloudsnc/internal/config"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) { c.BaseDir = dir })
	// 让 /volume 校验落到临时目录，方便在本机跑
	old := fsRoots
	fsRoots = []string{dir}
	t.Cleanup(func() { fsRoots = old })
	return &Server{cfg: cfg, log: log.New(io.Discard, "", 0)}
}

func postMap(t *testing.T, s *Server, body string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/pair/map", strings.NewReader(body))
	s.handlePairMap(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

// 映射云端目录后，本地目录要被创建，配置里要出现这条 pair；再调一次不重复添加。
func TestPairMapAddAndDedup(t *testing.T) {
	s := newTestServer(t)
	local := filepath.Join(s.cfg.Snapshot().BaseDir, "NAS", "backup")
	out := postMap(t, s, `{"local":"`+local+`","remote":"/backup","mode":"download"}`)
	if out["ok"] != true || out["added"] != true {
		t.Fatalf("应成功添加: %v", out)
	}
	if st, err := os.Stat(local); err != nil || !st.IsDir() {
		t.Fatalf("本地目录没建出来: %v", err)
	}
	pairs := s.cfg.Snapshot().Pairs
	if len(pairs) != 1 || pairs[0].Remote != "/backup" || pairs[0].Mode != "download" {
		t.Fatalf("配置不对: %+v", pairs)
	}
	out = postMap(t, s, `{"local":"`+local+`","remote":"/backup"}`)
	if out["added"] != false || len(s.cfg.Snapshot().Pairs) != 1 {
		t.Fatalf("重复映射不该再加一条: %v", out)
	}
}

// 取消映射只删这条关系，别的映射不受影响。
func TestPairMapRemove(t *testing.T) {
	s := newTestServer(t)
	root := s.cfg.Snapshot().BaseDir
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	postMap(t, s, `{"local":"`+a+`","remote":"/A"}`)
	postMap(t, s, `{"local":"`+b+`","remote":"/B"}`)
	out := postMap(t, s, `{"local":"`+a+`","remote":"/A","remove":true}`)
	if out["ok"] != true {
		t.Fatalf("删除失败: %v", out)
	}
	pairs := s.cfg.Snapshot().Pairs
	if len(pairs) != 1 || pairs[0].Remote != "/B" {
		t.Fatalf("剩下应只有 /B: %+v", pairs)
	}
}

// /volume 之外的路径必须拒绝。
func TestPairMapRejectsOutsideRoot(t *testing.T) {
	s := newTestServer(t)
	out := postMap(t, s, `{"local":"/etc/passwd","remote":"/x"}`)
	if out["ok"] == true {
		t.Fatalf("不该允许 /etc: %v", out)
	}
	if len(s.cfg.Snapshot().Pairs) != 0 {
		t.Fatal("拒绝时不该写配置")
	}
}
