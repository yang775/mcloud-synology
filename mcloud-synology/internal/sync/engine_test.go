package sync

import (
	"log"
	"os"
	"path/filepath"
	"testing"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
)

func newTestEngine(t *testing.T, limit int64) *Engine {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) { c.MaxUploadSize = limit })
	return New(cfg, &api.Client{}, dir, log.New(os.Stderr, "", 0))
}

// 超过单文件上限的文件不该进上传队列，否则每轮都白试一遍 create。
func TestPlanUploadsSkipsOversize(t *testing.T) {
	e := newTestEngine(t, 20<<30)
	p := config.SyncPair{Local: "/x", Remote: "/r", Mode: "upload", Enabled: true}
	local := map[string]localFile{
		"small.iso": {Size: 1 << 30},
		"huge.vma":  {Size: 44 << 30},
	}
	st := &stateFile{Files: map[string]record{}}
	plan := e.planUploads(p, []string{"huge.vma", "small.iso"}, local, map[string]api.Entry{}, st)
	if len(plan) != 1 || plan[0].Rel != "small.iso" {
		t.Fatalf("应只排队 small.iso，实际 %+v", plan)
	}
}

// 取消上限后，大文件要重新进入队列（而不是被悄悄忽略）。
func TestPlanUploadsNoLimit(t *testing.T) {
	e := newTestEngine(t, 0)
	p := config.SyncPair{Local: "/x", Remote: "/r", Mode: "upload", Enabled: true}
	local := map[string]localFile{"huge.vma": {Size: 44 << 30}}
	st := &stateFile{Files: map[string]record{}}
	plan := e.planUploads(p, []string{"huge.vma"}, local, map[string]api.Entry{}, st)
	if len(plan) != 1 {
		t.Fatalf("不限上限时应排队，实际 %+v", plan)
	}
}

func TestMarkBigSkipCounts(t *testing.T) {
	e := newTestEngine(t, 20<<30)
	e.markBigSkip("a.vma", 30<<30, 20<<30)
	e.markBigSkip("b.vma", 40<<30, 20<<30)
	s := e.Tasks()
	if s.SkippedBig != 2 || len(s.BigFiles) != 2 || s.SkippedLimit != 20<<30 {
		t.Fatalf("跳过统计不对: %+v", s)
	}
	if e.Stats().Skipped != 2 {
		t.Fatalf("Skipped 计数不对: %+v", e.Stats())
	}
}

// 回归：仅上传模式下，本地没改、云端 updateTime 却变了，不能重传。
// 线上表现就是一个 20 GB 的 .vma 文件每 5 分钟「上传」一次（秒传，但日志和额度都遭罪）。
func TestUploadModeSkipsWhenLocalUnchanged(t *testing.T) {
	e := newTestEngine(t, 0)
	p := config.SyncPair{Local: "/x", Remote: "/r", Mode: "upload", Enabled: true}
	local := map[string]localFile{"dump/a.vma": {Size: 20 << 30, MTime: 1765000000}}
	remote := map[string]api.Entry{"dump/a.vma": {Size: 20 << 30, UpdatedAt: 1765999999}}
	st := &stateFile{Files: map[string]record{
		"dump/a.vma": {Size: 20 << 30, MTime: 1765000000, UpdatedAt: 1765000001},
	}}
	plan := e.planUploads(p, []string{"dump/a.vma"}, local, remote, st)
	if len(plan) != 0 {
		t.Fatalf("本地未变不应重传，实际排队 %+v", plan)
	}

	// 本地真改了（mtime 变）就必须重传
	local["dump/a.vma"] = localFile{Size: 20 << 30, MTime: 1766000000}
	if plan := e.planUploads(p, []string{"dump/a.vma"}, local, remote, st); len(plan) != 1 {
		t.Fatalf("本地改动后应排队，实际 %+v", plan)
	}
}

// 记录里云端时间戳为 0（秒传没回 updateTime）时，按大小+mtime 认已同步，不再每轮重传。
func TestSameSizeToleratesZeroRemoteTime(t *testing.T) {
	lf := localFile{Size: 100, MTime: 10}
	rf := api.Entry{Size: 100, UpdatedAt: 999}
	if !sameSize(lf, rf, record{Size: 100, MTime: 10, UpdatedAt: 0}) {
		t.Fatal("云端时间戳缺失时应视为已同步")
	}
	if sameSize(lf, rf, record{Size: 100, MTime: 10, UpdatedAt: 111}) {
		t.Fatal("云端时间戳不一致时不应视为已同步")
	}
	if sameSize(lf, api.Entry{Size: 101, UpdatedAt: 999}, record{Size: 100, MTime: 10}) {
		t.Fatal("大小不一致时不应视为已同步")
	}
}

// 空闲时取消应返回 false，避免页面点了没反应还以为卡住。
func TestCancelWhenIdle(t *testing.T) {
	e := newTestEngine(t, 0)
	if e.Cancel() {
		t.Fatal("空闲时 Cancel 应为 false")
	}
}
