package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
	syncer "mcloudsnc/internal/sync"
	"mcloudsnc/internal/web"
)

const version = "2.0.35"

func main() {
	var (
		cfgPath  = flag.String("config", "/var/packages/mcloud-sync/var/config.json", "配置文件路径")
		stateDir = flag.String("state", "/var/packages/mcloud-sync/var/state", "同步状态目录")
		dataDir  = flag.String("data-dir", "", "数据目录（日志/证书/临时文件），默认取配置里的 dataDir")
		listen   = flag.String("listen", "", "Web 监听地址，覆盖配置文件")
		account  = flag.String("account", "", "登录用手机号")
		password = flag.String("password", "", "登录用密码")
		remote   = flag.String("remote", "/", "云端目录 fileId（list 用）")
	)
	flag.Parse()
	cmd := "serve"
	if flag.NArg() > 0 {
		cmd = flag.Arg(0)
	}

	web.Version = version

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取配置失败: %v\n", err)
		os.Exit(1)
	}
	ring := web.NewRing(400)
	// 数据目录：命令行指定 > 配置里的 dataDir > 默认（安装时可选，装在 /volume1/web_packages 下）
	if *dataDir == "" {
		*dataDir = cfg.Snapshot().DataDir
	}
	if *dataDir == "" {
		*dataDir = config.DefaultDataDir
	}
	// 只补空值：运行时的临时回退目录绝不能写回配置，否则用户改好的路径会被覆盖掉
	if c := cfg.Snapshot(); c.DataDir == "" {
		cfg.Update(func(cc *config.Config) { cc.DataDir = *dataDir })
		_ = cfg.Save()
	}
	logDir := filepath.Join(*dataDir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		logDir = filepath.Dir(*cfgPath)
	}
	// WebDAV 上传的临时文件也落在数据目录，别把系统盘写满
	tmpDir := filepath.Join(*dataDir, "tmp")
	if err := os.MkdirAll(tmpDir, 0o775); err == nil {
		os.Setenv("TMPDIR", tmpDir)
	}
	logFile, _ := os.OpenFile(filepath.Join(logDir, "mcloud-syncd.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	var sink *log.Logger
	if logFile != nil {
		sink = log.New(web.MultiWriter(os.Stdout, logFile, ring), "", log.LstdFlags)
	} else {
		sink = log.New(web.MultiWriter(os.Stdout, ring), "", log.LstdFlags)
	}

	switch cmd {
	case "version":
		fmt.Println("mcloud-syncd", version)
		return
	case "login":
		doLogin(cfg, *account, *password)
		return
	case "list":
		doList(cfg, *remote)
		return
	case "sync":
		ensureDir(*stateDir)
		cl := newClient(cfg)
		eng := syncer.New(cfg, cl, *stateDir, sink)
		eng.RunOnce(context.Background())
		st := eng.Stats()
		fmt.Printf("完成：上传 %d，下载 %d，删除 %d，失败 %d\n", st.Uploaded, st.Downloaded, st.Deleted, st.Errors)
		return
	case "perm":
		doPerm(cfg)
		return
	case "serve":
		// 优先自己把数据目录建出来（安装脚本没跑或没权限时也能自愈），
		// 建不出来就退回 var 下的 state，保证 8199 一定能提供服务。
		os.MkdirAll(filepath.Join(*dataDir, "state"), 0o775)
		os.MkdirAll(filepath.Join(*dataDir, "logs"), 0o775)
		*stateDir = ensureStateDir(*stateDir, filepath.Join(filepath.Dir(*cfgPath), "state"))
		// 解析符号链接：DSM 的 var 目录常常是 /volumeX/web_packages/@appdata/<pkg> 的软链，
		// 页面上显示真实落点，用户才知道东西到底在哪。
		web.StatePath = *stateDir
		if real, err := filepath.EvalSymlinks(*stateDir); err == nil {
			web.StatePath = real
		}
		serve(cfg, *stateDir, *listen, ring, sink)
		return
	default:
		fmt.Fprintf(os.Stderr, "未知命令 %q，可用：serve|login|list|sync|perm|version\n", cmd)
		os.Exit(2)
	}
}

func ensureDir(p string) {
	if err := os.MkdirAll(p, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "创建目录 %s 失败: %v\n", p, err)
		os.Exit(1)
	}
}

// ensureStateDir 依次尝试主目录与回退目录，全都建不出来才放弃。
// 现实里最常见的失败是「数据目录在 /volume1 下，但套件用户没有父目录写权限，
// 而安装脚本没把目录建好」——这时候宁可降级到 var 目录继续跑，也不要整个服务起不来。
func ensureStateDir(want, fallback string) string {
	for _, p := range []string{want, fallback} {
		if p == "" {
			continue
		}
		if err := os.MkdirAll(p, 0o755); err == nil {
			if p != want {
				fmt.Fprintf(os.Stderr, "状态目录 %s 不可用，已回退到 %s\n", want, p)
			}
			return p
		}
	}
	tmp := filepath.Join(os.TempDir(), "mcloud-sync-state")
	if err := os.MkdirAll(tmp, 0o755); err == nil {
		fmt.Fprintf(os.Stderr, "状态目录 %s 与回退目录都不可用，临时改用 %s\n", want, tmp)
		return tmp
	}
	fmt.Fprintf(os.Stderr, "无法创建任何状态目录（%s），退出\n", want)
	os.Exit(1)
	return want
}

// doPerm 打印运行身份与各同步目录的权限情况，方便排查「装完同步失败」。
func doPerm(cfg *config.Config) {
	c := cfg.Snapshot()
	fmt.Printf("运行身份: uid=%d gid=%d user=%s\n", os.Getuid(), os.Getgid(), currentUser())
	fmt.Printf("配置目录: %s\n", filepath.Dir(cfg.Path()))
	for i, p := range c.Pairs {
		state := "ok"
		if fi, err := os.Stat(p.Local); err != nil {
			state = "不存在"
		} else if !fi.IsDir() {
			state = "不是目录"
		} else if err := os.MkdirAll(p.Local, 0o755); err != nil {
			state = "不可写: " + err.Error()
		} else {
			probe := filepath.Join(p.Local, ".mcloud-perm-probe")
			if f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0o600); err != nil {
				state = "不可写: " + err.Error()
			} else {
				f.Close()
				os.Remove(probe)
			}
		}
		fmt.Printf("[pair %d] %s -> %s  模式=%s  %s\n", i, p.Local, p.Remote, p.Mode, state)
	}
}

func currentUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return "?"
}

func newClient(cfg *config.Config) *api.Client {
	c := cfg.Snapshot()
	cl := api.New(c.Account, c.Token, c.UserDomainID, c.BaseURL)
	cl.ClientType = c.ClientType
	cl.CPID = c.CPID
	cl.Version = c.AppVersion
	cl.Channel = c.Channel
	cl.DeviceID = c.DeviceID
	return cl
}

func doLogin(cfg *config.Config, account, password string) {
	if account == "" || password == "" {
		fmt.Fprintln(os.Stderr, "需要 -account 与 -password")
		os.Exit(2)
	}
	c := cfg.Snapshot()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := api.Login(ctx, account, password, c.ClientType, c.CPID, c.AppVersion)
	if err != nil {
		fmt.Fprintf(os.Stderr, "登录失败: %v\n", err)
		os.Exit(1)
	}
	cfg.Update(func(cfg *config.Config) {
		cfg.Account = res.Account
		cfg.Token = res.Token
		cfg.UserDomainID = res.UserDomainID
		cfg.Password = ""
	})
	if err := cfg.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "保存失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("登录成功：%s（userDomainId=%s）\n", res.Account, res.UserDomainID)
}

func doList(cfg *config.Config, root string) {
	cl := newClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tree, err := cl.ListTree(ctx, root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "列出目录失败: %v\n", err)
		os.Exit(1)
	}
	keys := make([]string, 0, len(tree))
	for k := range tree {
		keys = append(keys, k)
	}
	sortStrings(keys)
	for _, k := range keys {
		e := tree[k]
		kind := " "
		if e.IsDir {
			kind = "d"
		}
		fmt.Printf("%s %12d  %s\n", kind, e.Size, k)
	}
	fmt.Printf("共 %d 项\n", len(tree))
}

func serve(cfg *config.Config, stateDir, listen string, ring *web.RingBuffer, lg *log.Logger) {
	// 2.0.35 起不再保存云端密码；启动时顺便清掉旧版本留下的明文。
	if scrubbed, err := cfg.ScrubCloudPassword(); err != nil {
		lg.Printf("清理旧版云端密码失败: %v（可手动删除 config.json 的 password 字段）", err)
	} else if scrubbed {
		lg.Printf("已清除旧版本保存在配置里的云端明文密码")
	}
	cl := newClient(cfg)
	eng := syncer.New(cfg, cl, stateDir, lg)
	srv := web.NewServer(cfg, eng, ring, lg)
	// 登录/注销/导入令牌后，同步引擎下一轮就用新凭据，不用重启套件。
	eng.SetClientFactory(srv.NewAPIClient)

	addr := listen
	if addr == "" {
		addr = cfg.Snapshot().Listen
	}
	if addr == "" {
		addr = "0.0.0.0:8199"
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go eng.Loop(ctx)

	hs := &http.Server{Addr: addr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		lg.Printf("移动云盘同步 v%s 启动，Web 界面 http://%s", version, addr)
		if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			lg.Printf("HTTP 服务退出: %v", err)
			stop()
		}
	}()

	// 若已配置证书，再起一个 https 监听
	go srv.StartTLSIfConfigured()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = hs.Shutdown(shutdownCtx)
	lg.Println("已停止")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && strings.Compare(s[j-1], s[j]) > 0; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}
