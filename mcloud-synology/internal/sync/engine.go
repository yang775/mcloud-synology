package sync

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
)

// localFile 是本地扫描结果。
type localFile struct {
	Size  int64
	MTime int64
	IsDir bool
}

// record 是上一次同步完成后的基线，用于判断「谁改了/谁删了」。
type record struct {
	Size      int64  `json:"size"`
	MTime     int64  `json:"mtime"`
	MD5       string `json:"md5,omitempty"`
	CloudID   string `json:"cloudId"`
	IsDir     bool   `json:"isDir"`
	UpdatedAt int64  `json:"updatedAt"`
}

type stateFile struct {
	Version int   `json:"version"`
	Updated int64 `json:"updated"`
	// PairKey 是「云端账号 + 本地目录 + 云端目录」的摘要，不包含明文账号。
	// 用来防止目录对调序、换账号后误用另一套增量基线。
	PairKey string            `json:"pairKey,omitempty"`
	Local   string            `json:"local,omitempty"`
	Remote  string            `json:"remote,omitempty"`
	Files   map[string]record `json:"files"`
}

// Stats 是给 Web 界面看的运行状态。
type Stats struct {
	Running    bool   `json:"running"`
	LastRun    int64  `json:"lastRun"`
	LastResult string `json:"lastResult"`
	Uploaded   int    `json:"uploaded"`
	Downloaded int    `json:"downloaded"`
	Deleted    int    `json:"deleted"`
	Skipped    int    `json:"skipped"`
	Errors     int    `json:"errors"`
	Message    string `json:"message"`
}

// TaskItem 是任务页里的一行（一个待上传文件）。
type TaskItem struct {
	Rel       string `json:"rel"`
	Size      int64  `json:"size"`
	Done      int64  `json:"done"`
	Status    string `json:"status"` // pending | uploading | done | failed
	Error     string `json:"error,omitempty"`
	StartedAt int64  `json:"startedAt,omitempty"`
	EndedAt   int64  `json:"endedAt,omitempty"`
}

// TaskState 是「上传状态」页要展示的整体快照。
type TaskState struct {
	Running    bool   `json:"running"`
	Pair       int    `json:"pair"`
	StartedAt  int64  `json:"startedAt"`
	FinishedAt int64  `json:"finishedAt"`
	Total      int    `json:"total"`
	Done       int    `json:"done"`
	Failed     int    `json:"failed"`
	Pending    int    `json:"pending"`
	BytesTotal int64  `json:"bytesTotal"`
	BytesDone  int64  `json:"bytesDone"`
	Current    string `json:"current"`
	Speed      int64  `json:"speed"`
	// 超过单文件上限被跳过的文件，任务页会单独提示，不计入「失败」
	SkippedBig   int        `json:"skippedBig"`
	SkippedLimit int64      `json:"skippedLimit"`
	BigFiles     []string   `json:"bigFiles"`
	Items        []TaskItem `json:"items"`
}

// job 是一个待执行的上传/下载动作。先在本轮扫描里把动作全判定出来，
// 再交给固定数量的 worker 跑，这样「同时几个文件」才可控，判定逻辑也不用并发。
type jobKind int

const (
	jobUpload jobKind = iota
	jobDownload
)

type job struct {
	kind jobKind
	rel  string
	abs  string
	dir  string // 上传用：云端父目录（相对路径）
	size int64
	rf   api.Entry
}

// Engine 负责把本地目录与云端目录对齐。
type Engine struct {
	cfg      *config.Config
	cl       *api.Client
	stateDir string
	log      *log.Logger

	mu    sync.Mutex
	stats Stats
	tasks TaskState
	// 每轮「为什么重传」的日志配额，避免几十个文件把日志刷满
	reupNotes int

	// 防止两轮同步叠在一起跑（手动「立即同步」和定时循环会撞车，
	// 撞车时两个 goroutine 抢写同一个 state.tmp，rename 就会 ENOENT）。
	guardMu     sync.Mutex
	running     bool
	lastBusyLog time.Time
	lastNoLogin time.Time
	runCancel   context.CancelFunc

	// clientFactory 在每轮同步开始前取最新凭据；RefreshFrom 只更新凭据，
	// 不替换客户端实例，避免丢失大文件摘要缓存与已探明的上传参数。
	clientFactory func() *api.Client
	// 目录创建缓存：并发的多个文件可能属于同一个云端目录，串行化避免重复建目录
	dirMu sync.Mutex
}

// New 构造同步引擎。
func New(cfg *config.Config, cl *api.Client, stateDir string, lg *log.Logger) *Engine {
	return &Engine{cfg: cfg, cl: cl, stateDir: stateDir, log: lg}
}

// Cancel 请求停止当前这一轮同步。正在上传的分片会立刻中断，
// 未完成的文件不写记录，下一轮继续；已完成的文件记录照常保留。
func (e *Engine) Cancel() bool {
	e.guardMu.Lock()
	cancel := e.runCancel
	running := e.running
	e.guardMu.Unlock()
	if !running || cancel == nil {
		return false
	}
	cancel()
	e.log.Printf("收到取消请求，正在停止本轮同步…")
	return true
}

// SetClientFactory 注册客户端工厂，每轮同步前调用一次。
func (e *Engine) SetClientFactory(fn func() *api.Client) { e.clientFactory = fn }

// Stats 返回当前状态快照。
func (e *Engine) Stats() Stats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stats
}

func (e *Engine) setStats(fn func(*Stats)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fn(&e.stats)
}

// Tasks 返回任务页快照（附带实时速度）。
func (e *Engine) Tasks() TaskState {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.tasks
	t.Items = append([]TaskItem(nil), e.tasks.Items...)
	if t.Running && t.StartedAt > 0 {
		el := time.Now().Unix() - t.StartedAt
		if el < 1 {
			el = 1
		}
		t.Speed = t.BytesDone / el
	}
	return t
}

func (e *Engine) taskReset(pair int, plan []TaskItem) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var bytes int64
	for _, it := range plan {
		bytes += it.Size
	}
	e.tasks = TaskState{
		Running:    true,
		Pair:       pair,
		StartedAt:  time.Now().Unix(),
		Total:      len(plan),
		Pending:    len(plan),
		BytesTotal: bytes,
		Items:      plan,
	}
}

func (e *Engine) taskFinish() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tasks.Running = false
	e.tasks.FinishedAt = time.Now().Unix()
	e.tasks.Current = ""
}

func (e *Engine) taskBegin(rel string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tasks.Current = rel
	for i := range e.tasks.Items {
		if e.tasks.Items[i].Rel == rel {
			e.tasks.Items[i].Status = "uploading"
			e.tasks.Items[i].StartedAt = time.Now().Unix()
			e.tasks.Pending--
			return
		}
	}
}

func (e *Engine) taskProgress(rel string, done int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range e.tasks.Items {
		it := &e.tasks.Items[i]
		if it.Rel != rel {
			continue
		}
		if done > it.Done {
			e.tasks.BytesDone += done - it.Done
			it.Done = done
		}
		return
	}
}

func (e *Engine) taskDone(rel string, size int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range e.tasks.Items {
		it := &e.tasks.Items[i]
		if it.Rel != rel {
			continue
		}
		if it.Done < size {
			e.tasks.BytesDone += size - it.Done
			it.Done = size
		}
		it.Status = "done"
		it.EndedAt = time.Now().Unix()
		e.tasks.Done++
		if e.tasks.Current == rel {
			e.tasks.Current = ""
		}
		return
	}
}

func (e *Engine) taskFail(rel string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range e.tasks.Items {
		it := &e.tasks.Items[i]
		if it.Rel != rel {
			continue
		}
		if it.Status != "pending" && it.Status != "uploading" {
			return
		}
		if it.Status == "pending" {
			e.tasks.Pending--
		}
		it.Status = "failed"
		it.Error = err.Error()
		it.EndedAt = time.Now().Unix()
		e.tasks.Failed++
		if e.tasks.Current == rel {
			e.tasks.Current = ""
		}
		return
	}
}

// Loop 按间隔循环同步，直到 ctx 取消。
func (e *Engine) Loop(ctx context.Context) {
	// 启动后先等 15 秒，避免和 DSM 启动争抢 IO
	select {
	case <-ctx.Done():
		return
	case <-time.After(15 * time.Second):
	}
	for {
		e.RunOnce(ctx)
		interval := e.cfg.Interval
		if interval <= 0 {
			interval = 300
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(interval) * time.Second):
		}
	}
}

// RunOnce 同步所有启用的目录对。
func (e *Engine) RunOnce(ctx context.Context) {
	e.guardMu.Lock()
	if e.running {
		// 大文件一轮要跑很久，定时器每 5 分钟就撞一次；只每 30 分钟提示一次，
		// 否则日志里全是这行，把真正有用的报错顶掉了。
		last := e.lastBusyLog
		e.lastBusyLog = time.Now()
		e.guardMu.Unlock()
		if last.IsZero() || time.Since(last) > 30*time.Minute {
			e.log.Printf("上一轮同步还在进行，本次定时触发跳过（大文件上传耗时较长属正常）")
		}
		return
	}
	e.running = true
	// 本轮可取消：右上角「取消同步」就是调这个 cancel
	ctx, cancel := context.WithCancel(ctx)
	e.runCancel = cancel
	e.guardMu.Unlock()
	defer func() {
		cancel()
		e.guardMu.Lock()
		e.runCancel = nil
		e.guardMu.Unlock()
	}()

	// 登录/注销/导入令牌后立即生效，同时保留现有客户端实例里的摘要缓存。
	if e.clientFactory != nil {
		next := e.clientFactory()
		if e.cl == nil {
			e.cl = next
		} else {
			e.cl.RefreshFrom(next)
		}
	}
	// 没登录就别去撞接口了：每 5 分钟刷一屏 401 只会把有用的日志顶掉。
	if snap := e.cfg.Snapshot(); snap.Account == "" || snap.Token == "" {
		e.guardMu.Lock()
		last := e.lastNoLogin
		e.lastNoLogin = time.Now()
		e.guardMu.Unlock()
		if last.IsZero() || time.Since(last) > 30*time.Minute {
			e.log.Printf("尚未登录移动云盘，本轮同步跳过（在概览页登录或导入令牌后自动恢复）")
		}
		e.setStats(func(s *Stats) {
			s.Running = false
			s.LastRun = time.Now().Unix()
			s.LastResult = "skip"
			s.Message = "尚未登录"
		})
		return
	}

	e.setStats(func(s *Stats) {
		s.Running = true
		s.Uploaded, s.Downloaded, s.Deleted, s.Skipped, s.Errors = 0, 0, 0, 0, 0
		s.Message = ""
	})
	e.mu.Lock()
	e.reupNotes = 0
	e.mu.Unlock()
	defer func() {
		e.guardMu.Lock()
		e.running = false
		e.guardMu.Unlock()
		e.setStats(func(s *Stats) {
			s.Running = false
			s.LastRun = time.Now().Unix()
		})
	}()

	e.cfg.RLock()
	pairs := append([]config.SyncPair(nil), e.cfg.Pairs...)
	e.cfg.RUnlock()

	for i, p := range pairs {
		if !p.Enabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		if err := e.runPair(ctx, i, p); err != nil {
			e.log.Printf("[pair %d] 同步失败: %v", i, err)
			e.setStats(func(s *Stats) {
				s.Errors++
				s.LastResult = "fail"
				s.Message = err.Error()
			})
		}
	}
	if ctx.Err() != nil {
		e.setStats(func(s *Stats) {
			s.LastResult = "canceled"
			s.Message = "已取消"
		})
		e.log.Printf("本轮同步已取消")
		return
	}
	e.setStats(func(s *Stats) {
		if s.Errors == 0 {
			s.LastResult = "ok"
		}
	})
}

// pairIdentity 规范化目录对身份。模式（上传/下载/双向）不参与：
// 用户切换同步方向不应该丢掉已经建立的文件基线。
func pairIdentity(p config.SyncPair) (local, remote string) {
	local = filepath.Clean(strings.TrimSpace(p.Local))
	remote = strings.TrimSpace(p.Remote)
	if remote == "" {
		remote = "/"
	}
	if strings.HasPrefix(remote, "/") {
		remote = "/" + strings.Trim(strings.TrimSpace(remote), "/")
		if remote == "" {
			remote = "/"
		}
	}
	return local, remote
}

// pairKey 把账号也纳入身份：换云盘账号后即使目录同名，也不能沿用旧账号的记录。
func (e *Engine) pairKey(p config.SyncPair) string {
	local, remote := pairIdentity(p)
	account := strings.TrimSpace(e.cfg.Snapshot().Account)
	sum := sha256.Sum256([]byte(account + "\x00" + local + "\x00" + remote))
	return hex.EncodeToString(sum[:])
}

// statePath 使用稳定身份，不再使用目录对在页面里的序号。
func (e *Engine) statePath(p config.SyncPair) string {
	return filepath.Join(e.stateDir, "state-"+e.pairKey(p)[:16]+".json")
}

func (e *Engine) legacyStatePath(idx int) string {
	return filepath.Join(e.stateDir, fmt.Sprintf("state-%d.json", idx))
}

func (e *Engine) emptyState(p config.SyncPair) *stateFile {
	local, remote := pairIdentity(p)
	return &stateFile{Version: 2, PairKey: e.pairKey(p), Local: local, Remote: remote, Files: map[string]record{}}
}

// loadState 优先读稳定路径；不存在时才读旧版 state-N.json。
// 旧文件保留不删，既可以回滚，也不会因为一次同步失败就丢掉唯一基线。
func (e *Engine) loadState(idx int, p config.SyncPair) *stateFile {
	fresh := e.emptyState(p)
	path := e.statePath(p)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		raw, err = os.ReadFile(e.legacyStatePath(idx))
	}
	if err != nil {
		return fresh
	}
	st := fresh
	if err := json.Unmarshal(raw, st); err != nil || st.Files == nil {
		return fresh
	}
	// 稳定文件若带有身份，必须完全匹配；损坏或错放的文件宁可重建也不能乱跳过。
	if st.PairKey != "" && st.PairKey != fresh.PairKey {
		return fresh
	}
	st.PairKey = fresh.PairKey
	st.Local, st.Remote = fresh.Local, fresh.Remote
	if st.Version < 2 {
		st.Version = 2
	}
	return st
}

func (e *Engine) saveState(p config.SyncPair, st *stateFile) error {
	st.Updated = time.Now().Unix()
	local, remote := pairIdentity(p)
	st.Version = 2
	st.PairKey = e.pairKey(p)
	st.Local, st.Remote = local, remote
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dst := e.statePath(p)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", dst, time.Now().UnixNano())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (e *Engine) runPair(ctx context.Context, idx int, p config.SyncPair) error {
	if p.Local == "" {
		return nil
	}
	// 目录不存在就建出来：套件用户对自己的目录有写权限时，这一步总是成立的。
	if err := os.MkdirAll(p.Local, 0o2775); err != nil {
		return fmt.Errorf("本地目录不可用: %s (%v)", p.Local, err)
	}
	start := time.Now()
	e.log.Printf("[pair %d] 开始同步 %s <-> %s (%s)", idx, p.Local, p.Remote, p.Mode)

	local, err := scanLocal(p.Local)
	if err != nil {
		return err
	}
	// 远端支持两种写法：直接写 fileId，或写 /a/b 这样的路径（会自动查名换 id）
	remoteRoot, rerr := e.cl.ResolveRemote(ctx, p.Remote)
	if rerr != nil {
		return fmt.Errorf("定位云端目录失败: %w", rerr)
	}
	remote, err := e.cl.ListTree(ctx, remoteRoot)
	if err != nil {
		return fmt.Errorf("拉取云端目录失败: %w", err)
	}
	st := e.loadState(idx, p)

	keys := make([]string, 0, len(local)+len(remote))
	seen := map[string]bool{}
	for k := range local {
		keys = append(keys, k)
		seen[k] = true
	}
	for k := range remote {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	keys = e.orderRels(keys, local)

	e.taskReset(idx, e.planUploads(p, keys, local, remote, st))

	dirCache := map[string]string{}
	resolveDir := func(relDir string) (string, error) {
		e.dirMu.Lock()
		defer e.dirMu.Unlock()
		if id, ok := dirCache[relDir]; ok {
			return id, nil
		}
		id, err := e.cl.EnsureFolder(ctx, remoteRoot, relDir)
		if err != nil {
			return "", err
		}
		dirCache[relDir] = id
		return id, nil
	}

	// 先把本轮要做的上传/下载收集起来，循环结束后并发跑
	jobs := make([]job, 0, 32)
	var stMu sync.Mutex

	for _, rel := range keys {
		if ctx.Err() != nil {
			// 取消后仍然往下走，把已完成的文件记录落盘，下一轮不用重传
			break
		}
		lf, hasLocal := local[rel]
		rf, hasRemote := remote[rel]
		base, hasBase := st.Files[rel]
		abs := filepath.Join(p.Local, filepath.FromSlash(rel))
		dir := parentDir(rel)

		switch {
		case hasLocal && hasRemote:
			if rf.IsDir || lf.IsDir {
				continue
			}
			if sameSize(lf, rf, base) {
				st.Files[rel] = mergeRecord(base, lf, rf)
				e.inc(&e.stats.Skipped)
				continue
			}
			// 没有任何基线（首次运行 / 状态丢了），但云端已有同名同大小的文件：
			// 视为已同步，别把整批老文件重传一遍。本地改过且大小不变的情况靠 mtime 兜底。
			if !hasBase && lf.Size == rf.Size {
				st.Files[rel] = mergeRecord(base, lf, rf)
				e.inc(&e.stats.Skipped)
				continue
			}
			if p.Mode == "upload" {
				// 仅上传：判据只看本地是否变过。云端的 updateTime 每次拉列表都可能变，
				// 拿它当依据会让同一个大文件每轮都被重传。
				if hasBase && lf.Size == base.Size && lf.MTime == base.MTime {
					st.Files[rel] = mergeRecord(base, lf, rf)
					e.inc(&e.stats.Skipped)
					continue
				}
				e.noteReupload(rel, lf, rf, base, hasBase)
				jobs = append(jobs, job{kind: jobUpload, rel: rel, abs: abs, dir: dir, size: lf.Size})
				continue
			}
			if p.Mode == "download" {
				jobs = append(jobs, job{kind: jobDownload, rel: rel, abs: abs, rf: rf})
				continue
			}
			// 双向：判断哪边发生了变化
			localChanged := !hasBase || lf.Size != base.Size || lf.MTime != base.MTime
			remoteChanged := !hasBase || rf.Size != base.Size || rf.UpdatedAt != base.UpdatedAt
			switch {
			case localChanged && !remoteChanged:
				jobs = append(jobs, job{kind: jobUpload, rel: rel, abs: abs, dir: dir, size: lf.Size})
			case remoteChanged && !localChanged:
				jobs = append(jobs, job{kind: jobDownload, rel: rel, abs: abs, rf: rf})
			default:
				// 两边都变了或没有基线：按冲突策略
				if e.localWins(e.cfg.Conflict, lf, rf) {
					jobs = append(jobs, job{kind: jobUpload, rel: rel, abs: abs, dir: dir, size: lf.Size})
				} else {
					jobs = append(jobs, job{kind: jobDownload, rel: rel, abs: abs, rf: rf})
				}
			}

		case hasLocal && !hasRemote:
			if lf.IsDir {
				continue
			}
			if p.Mode == "download" {
				continue
			}
			if hasBase && p.DeletePropagate {
				e.log.Printf("云端已删除，删除本地 %s", rel)
				if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
					e.bumpErr(err, rel)
					continue
				}
				delete(st.Files, rel)
				e.inc(&e.stats.Deleted)
				continue
			}
			jobs = append(jobs, job{kind: jobUpload, rel: rel, abs: abs, dir: dir, size: lf.Size})

		case !hasLocal && hasRemote:
			if p.Mode == "upload" {
				continue
			}
			if hasBase && p.DeletePropagate {
				e.log.Printf("本地已删除，删除云端 %s", rel)
				if err := e.cl.Delete(ctx, []string{rf.ID}); err != nil {
					e.bumpErr(err, rel)
					continue
				}
				delete(st.Files, rel)
				e.inc(&e.stats.Deleted)
				continue
			}
			if rf.IsDir {
				if err := os.MkdirAll(abs, 0o755); err != nil {
					e.bumpErr(err, rel)
				}
				continue
			}
			// 云端有、本地无、且没有基线：仅在双向/下载模式下补齐
			jobs = append(jobs, job{kind: jobDownload, rel: rel, abs: abs, rf: rf})
		}
	}

	e.runJobs(ctx, jobs, resolveDir, st, &stMu)
	e.taskFinish()

	if t := e.Tasks(); t.SkippedBig > 0 {
		e.log.Printf("本轮 %d 个文件超过单文件上限 %s 被跳过（可在「设置 → 单文件上限」里调整）",
			t.SkippedBig, humanSize(t.SkippedLimit))
	}

	if err := e.saveState(p, st); err != nil {
		return err
	}
	s := e.Stats()
	e.log.Printf("[pair %d] 完成: 上传 %d, 下载 %d, 删除 %d, 跳过 %d, 失败 %d, 耗时 %s",
		idx, s.Uploaded, s.Downloaded, s.Deleted, s.Skipped, s.Errors, time.Since(start).Round(time.Second))
	return nil
}

// orderRels 统一「上传顺序」：任务页展示的顺序就是真正上传的顺序。
// 以前只有 sort.Strings，碰上大小混排/失败重试，看起来就像随机跳。
func (e *Engine) orderRels(keys []string, local map[string]localFile) []string {
	out := append([]string(nil), keys...)
	order := e.cfg.Snapshot().UploadOrder
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		la, lb := local[a], local[b]
		// 目录排前面，避免文件与目录交叉
		if la.IsDir != lb.IsDir {
			return la.IsDir
		}
		switch order {
		case "time":
			if la.MTime != lb.MTime {
				return la.MTime < lb.MTime
			}
		case "size":
			if la.Size != lb.Size {
				return la.Size < lb.Size
			}
		}
		return a < b
	})
	return out
}

// planUploads 预扫描本轮要上传的文件，供任务页展示「排队 / 剩余」。
// 判定条件与下面的主循环保持一致，只统计上传。
func (e *Engine) planUploads(p config.SyncPair, keys []string, local map[string]localFile, remote map[string]api.Entry, st *stateFile) []TaskItem {
	if p.Mode == "download" {
		return nil
	}
	out := make([]TaskItem, 0, 32)
	for _, rel := range keys {
		lf, hasLocal := local[rel]
		rf, hasRemote := remote[rel]
		base, hasBase := st.Files[rel]
		if !hasLocal || lf.IsDir {
			continue
		}
		if limit := e.maxUpload(); limit > 0 && lf.Size > limit {
			continue // 超限文件不排队，任务页会单独提示
		}
		want := false
		switch {
		case hasRemote:
			if rf.IsDir || sameSize(lf, rf, base) {
				continue
			}
			if p.Mode == "upload" {
				want = !(hasBase && lf.Size == base.Size && lf.MTime == base.MTime)
			} else if p.Mode == "both" {
				localChanged := !hasBase || lf.Size != base.Size || lf.MTime != base.MTime
				remoteChanged := !hasBase || rf.Size != base.Size || rf.UpdatedAt != base.UpdatedAt
				if localChanged && !remoteChanged {
					want = true
				} else if !(remoteChanged && !localChanged) {
					want = e.localWins(e.cfg.Conflict, lf, rf)
				}
			}
		default:
			if hasBase && p.DeletePropagate {
				continue
			}
			want = true
		}
		if want {
			out = append(out, TaskItem{Rel: rel, Size: lf.Size, Status: "pending"})
		}
	}
	return out
}

// maxUpload 返回单文件上传上限（字节），0 表示不限。
func (e *Engine) maxUpload() int64 {
	return e.cfg.Snapshot().MaxUploadSize
}

// maxParallel 返回本轮并发数（1–10）。配置文件里手改也能生效，越界就夹紧。
func (e *Engine) maxParallel() int {
	n := e.cfg.Snapshot().MaxParallel
	if n <= 0 {
		n = 2
	}
	if n > 10 {
		n = 10
	}
	return n
}

// runJobs 用固定大小的 worker 池跑本轮的上传/下载。
// 同一个同步目录内，多个文件会同时进行；不同目录对之间仍是串行（runPair 逐对调用）。
func (e *Engine) runJobs(ctx context.Context, jobs []job, resolveDir func(string) (string, error), st *stateFile, stMu *sync.Mutex) {
	if len(jobs) == 0 {
		return
	}
	n := e.maxParallel()
	if n > len(jobs) {
		n = len(jobs)
	}
	if n > 1 {
		e.log.Printf("本轮 %d 个文件，并发 %d", len(jobs), n)
	}
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	for _, j := range jobs {
		if err := ctx.Err(); err != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			e.doJob(ctx, j, resolveDir, st, stMu)
		}(j)
	}
	wg.Wait()
}

func (e *Engine) doJob(ctx context.Context, j job, resolveDir func(string) (string, error), st *stateFile, stMu *sync.Mutex) {
	switch j.kind {
	case jobUpload:
		// 单文件上限在 worker 里再判一次：超限就跳过，不排队、不占额度
		if limit := e.maxUpload(); limit > 0 && j.size > limit {
			e.markBigSkip(j.rel, j.size, limit)
			return
		}
		rec, err := e.uploadFile(ctx, resolveDir, j.dir, j.abs, j.rel)
		if err != nil {
			e.bumpErr(err, j.rel)
			return
		}
		stMu.Lock()
		st.Files[j.rel] = rec
		stMu.Unlock()
	case jobDownload:
		rec, err := e.downloadFile(ctx, j.abs, j.rel, j.rf)
		if err != nil {
			e.bumpErr(err, j.rel)
			return
		}
		stMu.Lock()
		st.Files[j.rel] = rec
		stMu.Unlock()
	}
}

func (e *Engine) markBigSkip(rel string, size, limit int64) {
	e.inc(&e.stats.Skipped)
	e.mu.Lock()
	e.tasks.SkippedBig++
	e.tasks.SkippedLimit = limit
	if len(e.tasks.BigFiles) < 40 {
		e.tasks.BigFiles = append(e.tasks.BigFiles, rel)
	}
	n := e.tasks.SkippedBig
	e.mu.Unlock()
	// 大文件往往几十个，只在头 3 个逐条记，避免日志被刷屏
	if n <= 3 {
		e.log.Printf("跳过 %s（%s，超过单文件上限 %s）", rel, humanSize(size), humanSize(limit))
	}
}

func humanSize(n int64) string {
	const gb = 1 << 30
	const mb = 1 << 20
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.0f MB", float64(n)/float64(mb))
	default:
		return fmt.Sprintf("%d KB", n>>10)
	}
}

func (e *Engine) uploadFile(ctx context.Context, resolveDir func(string) (string, error), dir, abs, rel string) (record, error) {
	parentID, err := resolveDir(dir)
	if err != nil {
		return record{}, err
	}
	e.taskBegin(rel)
	res, err := e.cl.UploadWithProgress(ctx, parentID, abs, func(done, total int64) {
		e.taskProgress(rel, done)
	})
	if err != nil {
		return record{}, fmt.Errorf("上传 %s: %w", rel, err)
	}
	info, _ := os.Stat(abs)
	rec := record{CloudID: res.FileID, UpdatedAt: res.RemoteUpdatedAt}
	if res.RemoteSize > 0 {
		rec.Size = res.RemoteSize
	}
	if info != nil {
		if rec.Size == 0 {
			rec.Size = info.Size()
		}
		rec.MTime = info.ModTime().Unix()
	}
	e.inc(&e.stats.Uploaded)
	e.taskDone(rel, rec.Size)
	e.log.Printf("↑ %s (%s)", rel, res.Strategy)
	return rec, nil
}

func (e *Engine) downloadFile(ctx context.Context, abs, rel string, rf api.Entry) (record, error) {
	if err := e.cl.Download(ctx, rf.ID, abs); err != nil {
		return record{}, fmt.Errorf("下载 %s: %w", rel, err)
	}
	rec := record{Size: rf.Size, CloudID: rf.ID, UpdatedAt: rf.UpdatedAt}
	if info, err := os.Stat(abs); err == nil {
		rec.MTime = info.ModTime().Unix()
		rec.Size = info.Size()
	}
	e.inc(&e.stats.Downloaded)
	e.log.Printf("↓ %s", rel)
	return rec, nil
}

func (e *Engine) bumpErr(err error, rel string) {
	e.log.Printf("! %s: %v", rel, err)
	e.taskFail(rel, err)
	e.setStats(func(s *Stats) {
		s.Errors++
		s.Message = err.Error()
	})
}

func (e *Engine) inc(f *int) {
	e.mu.Lock()
	*f++
	e.mu.Unlock()
}

func (e *Engine) localWins(policy string, lf localFile, rf api.Entry) bool {
	switch policy {
	case "local":
		return true
	case "remote":
		return false
	default: // newest
		return lf.MTime >= rf.UpdatedAt
	}
}

func scanLocal(root string) (map[string]localFile, error) {
	out := map[string]localFile{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		name := d.Name()
		if strings.HasPrefix(name, ".mcloud-") || strings.HasSuffix(name, ".part") ||
			name == ".DS_Store" || name == "@eaDir" || name == "#recycle" || name == "@tmp" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		out[rel] = localFile{Size: info.Size(), MTime: info.ModTime().Unix(), IsDir: d.IsDir()}
		return nil
	})
	return out, err
}

// sameSize 判断两侧是否「都和上次同步基线一致」，一致才跳过。
// 只要任一侧的元数据相对基线有变化，就交给上游按冲突策略处理，避免漏同步。
func sameSize(lf localFile, rf api.Entry, base record) bool {
	if base.Size == 0 || lf.Size != base.Size || rf.Size != base.Size || lf.MTime != base.MTime {
		return false
	}
	// 记录里的云端时间戳为 0，说明上传那次没拿到（秒传/接口没回 updateTime）。
	// 这时按大小+mtime 认已同步，等到下一次比对再用真实时间戳补齐，避免永远重传。
	if base.UpdatedAt == 0 {
		return true
	}
	return rf.UpdatedAt == base.UpdatedAt
}

// noteReupload 在「本地没改却要重传」时打一行带数值的日志，每轮最多 3 条。
// 这类问题（同名副本、时间戳抖动、状态丢失）光看「↑ 文件名」根本查不出来。
func (e *Engine) noteReupload(rel string, lf localFile, rf api.Entry, base record, hasBase bool) {
	if !hasBase {
		if e.tooManyNotes() {
			return
		}
		e.log.Printf("上传 %s：没有同步记录（首次同步或状态被清），云端同名 %s", rel, humanSize(rf.Size))
		return
	}
	if e.tooManyNotes() {
		return
	}
	e.log.Printf("重新上传 %s：记录 size=%s mtime=%d，本地 size=%s mtime=%d", rel,
		humanSize(base.Size), base.MTime, humanSize(lf.Size), lf.MTime)
}

func (e *Engine) tooManyNotes() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reupNotes >= 3 {
		return true
	}
	e.reupNotes++
	return false
}

func mergeRecord(base record, lf localFile, rf api.Entry) record {
	base.Size = lf.Size
	base.MTime = lf.MTime
	base.CloudID = rf.ID
	base.UpdatedAt = rf.UpdatedAt
	return base
}

func orRoot(s string) string {
	if s == "" {
		return "/"
	}
	return s
}

func parentDir(rel string) string {
	i := strings.LastIndex(rel, "/")
	if i < 0 {
		return ""
	}
	return rel[:i]
}

// FileMD5 供 Web 端做完整性校验用。
func FileMD5(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
