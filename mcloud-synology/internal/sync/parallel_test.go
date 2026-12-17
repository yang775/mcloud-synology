package sync

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
)

func newEngineWithClient(t *testing.T, parallel int, cl *api.Client) *Engine {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) { c.MaxParallel = parallel })
	if cl == nil {
		cl = &api.Client{}
	}
	return New(cfg, cl, dir, log.New(os.Stderr, "", 0))
}

func TestMaxParallelClamp(t *testing.T) {
	// 0 = 没配，退回旧行为 2；超过 10 一律夹到 10
	cases := map[int]int{0: 2, 1: 1, 3: 3, 10: 10, 20: 10}
	for in, want := range cases {
		e := newEngineWithClient(t, in, nil)
		if got := e.maxParallel(); got != want {
			t.Fatalf("MaxParallel=%d 应得到 %d，实际 %d", in, want, got)
		}
	}
}

// 走真实的 runJobs：假云端每次下载慢 120ms，看同时在跑的数量是否等于配置值。
func TestRunJobsHonoursParallelism(t *testing.T) {
	for _, want := range []int{1, 3} {
		want := want
		t.Run(fmt.Sprintf("parallel=%d", want), func(t *testing.T) {
			var cur, peak int32
			base := ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"code":"0000","success":true,"data":{"downloadUrl":"` + base + `/dl"}}`))
					return
				}
				n := atomic.AddInt32(&cur, 1)
				for {
					p := atomic.LoadInt32(&peak)
					if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
						break
					}
				}
				time.Sleep(120 * time.Millisecond)
				atomic.AddInt32(&cur, -1)
				_, _ = w.Write([]byte("data"))
			}))
			defer srv.Close()
			base = srv.URL

			cl := api.New("", "tkn", "", srv.URL)
			cl.Router = map[string]string{"personal": srv.URL, "user": srv.URL}

			dir := t.TempDir()
			realCfg, err := config.Load(filepath.Join(dir, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			realCfg.Update(func(c *config.Config) {
				c.MaxParallel = want
				c.Token = "tkn"
				c.BaseURL = srv.URL
				c.Router = map[string]string{"personal": srv.URL, "user": srv.URL}
			})
			e := New(realCfg, cl, dir, log.New(os.Stderr, "", 0))

			jobs := make([]job, 0, 6)
			for i := 0; i < 6; i++ {
				jobs = append(jobs, job{
					kind: jobDownload,
					rel:  fmt.Sprintf("f%d.bin", i),
					abs:  filepath.Join(dir, fmt.Sprintf("f%d.bin", i)),
					rf:   api.Entry{ID: fmt.Sprintf("id%d", i), Size: 4},
				})
			}
			st := &stateFile{Files: map[string]record{}}
			var stMu sync.Mutex
			e.runJobs(context.Background(), jobs, func(string) (string, error) { return "/", nil }, st, &stMu)

			if int(peak) != want {
				t.Fatalf("并发峰值应为 %d，实际 %d", want, peak)
			}
			if len(st.Files) != len(jobs) {
				t.Fatalf("应有 %d 条基线，实际 %d", len(jobs), len(st.Files))
			}
			for _, j := range jobs {
				if b, err := os.ReadFile(j.abs); err != nil || string(b) != "data" {
					t.Fatalf("%s 内容不对: %q %v", j.abs, b, err)
				}
			}
		})
	}
}
