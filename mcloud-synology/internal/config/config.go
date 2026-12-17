package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// DefaultDataDir 是套件数据的默认落点：DSM 的套件本体固定在 @appstore 下，
// 但状态、日志、证书这些随数据一起长年的东西放这里更好找。
const DefaultDataDir = "/volume1/web_packages/mcloud-sync"

// SyncPair 描述一条「本地目录 <-> 云端目录」的对应关系。
type SyncPair struct {
	Local           string `json:"local"`
	Remote          string `json:"remote"` // 云端目录 fileId，根目录用 "/"
	Mode            string `json:"mode"`   // two-way | upload | download
	Enabled         bool   `json:"enabled"`
	DeletePropagate bool   `json:"deletePropagate"`
}

// Config 是持久化到 /var/packages/mcloud-sync/var/config.json 的全部配置。
type Config struct {
	Account string `json:"account"`
	// Password 是历史遗留字段。当前版本从不写入，并在 serve 启动时清除旧文件里的值。
	// 保留字段只为能读取旧配置；新代码不得再保存云端明文密码。
	Password     string            `json:"password,omitempty"`
	Token        string            `json:"token"`
	UserDomainID string            `json:"userDomainId"`
	Router       map[string]string `json:"router,omitempty"`     // 割接后各模块接口域名（登录响应 routerInfo）
	RouterHash   map[string]string `json:"routerHash,omitempty"` // 同上响应里各模块的 hashName（上传算法名）
	BaseURL      string            `json:"baseUrl"`
	BaseDir      string            `json:"baseDir"` // 同步根目录，登录后在其下建账号目录
	ClientType   string            `json:"clientType"`
	CPID         string            `json:"cpid"`
	AppVersion   string            `json:"appVersion"`
	Channel      string            `json:"channel"`
	DeviceID     string            `json:"deviceId"`
	Interval     int               `json:"interval"` // 秒
	Pairs        []SyncPair        `json:"pairs"`
	Listen       string            `json:"listen"`
	Conflict     string            `json:"conflict"` // newest | local | remote
	MaxParallel  int               `json:"maxParallel"`
	// MaxUploadSize 是单文件上传上限（字节），0 表示不限。
	// 移动云盘按账号权益限制单文件大小（常见免费权益 20GB），超限的 create 会直接
	// 返回 04010319 权益不足；与其每轮白试一遍，不如在本地就跳过。
	MaxUploadSize int64 `json:"maxUploadSize"`
	// UploadOrder 决定一轮里的上传顺序：name（按名称升序，默认）| time（旧→新）| size（小→大）
	UploadOrder string `json:"uploadOrder"`
	LogLevel    string `json:"logLevel"`

	// WebDAV：把云盘挂出来给 Cloud Sync / 资源管理器 / Finder 用，路径 /dav。
	// 认证直接用下面的页面访问账号，不再单独维护一套用户名密码。
	DAVEnabled bool `json:"davEnabled"`

	// 页面访问账号：DSM 点「打开」后先登录，WebDAV 的 Basic 认证也用它。
	AuthUser   string `json:"authUser"`
	AuthHash   string `json:"authHash"`   // v1$迭代$盐$摘要，空表示还没初始化
	SessionKey string `json:"sessionKey"` // cookie 签名密钥，换掉等于把所有人踢下线

	// DataDir 是套件的数据目录（状态库、日志、证书、WebDAV 临时文件），
	// 安装时可选，默认 /volume1/web_packages/mcloud-sync。
	DataDir string `json:"dataDir"`

	// 访问方式：套件页面本身仍监听 Listen（默认 8199:http）；
	// 需要 https 时再开一个 TLS 监听，证书放在 var/tls 下。
	TLSEnabled bool   `json:"tlsEnabled"`
	TLSListen  string `json:"tlsListen"`
	TLSCert    string `json:"tlsCert"`
	TLSKey     string `json:"tlsKey"`

	path string
	mu   sync.RWMutex
}

func defaults() *Config {
	return &Config{
		BaseURL:     "https://yun.139.com",
		ClientType:  "656",
		CPID:        "277",
		AppVersion:  "1.1.2",
		Channel:     "0010112",
		Interval:    300,
		Listen:      "0.0.0.0:8199",
		Conflict:    "newest",
		MaxParallel: 2,
		// 默认按 20GB 卡一道：这是常见权益档位，真机超限时 create 必然失败。
		MaxUploadSize: 20 << 30,
		UploadOrder:   "name",
		DAVEnabled:    false,
		AuthUser:      "admin",
		DataDir:       DefaultDataDir,
		LogLevel:      "info",
		TLSListen:     "0.0.0.0:8443",
		Pairs:         []SyncPair{},
	}
}

// Load 读取配置文件，不存在时返回默认配置（不落盘）。
func Load(path string) (*Config, error) {
	cfg := defaults()
	cfg.path = path
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			cfg.DeviceID = newDeviceID()
			return cfg, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, err
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID = newDeviceID()
	}
	if cfg.ClientType == "" {
		cfg.ClientType = "656"
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://yun.139.com"
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 300
	}
	if cfg.Listen == "" {
		cfg.Listen = "0.0.0.0:8199"
	}
	if cfg.MaxParallel <= 0 {
		cfg.MaxParallel = 2
	}
	if cfg.TLSListen == "" {
		cfg.TLSListen = "0.0.0.0:8443"
	}
	if cfg.AuthUser == "" {
		cfg.AuthUser = "admin"
	}
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir
	}
	return cfg, nil
}

// ScrubCloudPassword 清除旧版本写入配置文件的云端明文密码。
// 面板密码使用 AuthHash，不受影响。返回是否确实清除了旧值。
func (c *Config) ScrubCloudPassword() (bool, error) {
	c.mu.Lock()
	if c.Password == "" {
		c.mu.Unlock()
		return false, nil
	}
	c.Password = ""
	c.mu.Unlock()
	if err := c.Save(); err != nil {
		return true, err
	}
	return true, nil
}

// Save 原子写盘，权限 0600（里面可能有登录态）。
func (c *Config) Save() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

// Snapshot 返回一份可安全序列化的快照（不含内部字段）。
func (c *Config) Snapshot() Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Config{
		Account:      c.Account,
		Password:     "",
		Token:        c.Token,
		UserDomainID: c.UserDomainID,
		Router:       cloneMap(c.Router),
		RouterHash:   cloneMap(c.RouterHash),
		BaseURL:      c.BaseURL,
		BaseDir:      c.BaseDir,
		ClientType:   c.ClientType,
		CPID:         c.CPID,
		AppVersion:   c.AppVersion,
		Channel:      c.Channel,
		DeviceID:     c.DeviceID,
		Interval:     c.Interval,
		Pairs:        append([]SyncPair(nil), c.Pairs...),
		Listen:       c.Listen,
		Conflict:     c.Conflict,
		MaxParallel:  c.MaxParallel,
		// 忘了带这个字段的话，引擎永远读到 0（等于不限），开关就形同虚设
		MaxUploadSize: c.MaxUploadSize,
		UploadOrder:   c.UploadOrder,
		DAVEnabled:    c.DAVEnabled,
		AuthUser:      c.AuthUser,
		AuthHash:      c.AuthHash,
		SessionKey:    c.SessionKey,
		DataDir:       c.DataDir,
		LogLevel:      c.LogLevel,
		TLSEnabled:    c.TLSEnabled,
		TLSListen:     c.TLSListen,
		TLSCert:       c.TLSCert,
		TLSKey:        c.TLSKey,
	}
}

// Update 在锁内修改配置。
func (c *Config) Update(fn func(*Config)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
}

// RLock 暴露读锁，供同步引擎读取目录对。
func (c *Config) RLock() { c.mu.RLock() }

// RUnlock 释放读锁。
func (c *Config) RUnlock() { c.mu.RUnlock() }

// Path 返回配置文件路径。
func (c *Config) Path() string { return c.path }

func cloneMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func newDeviceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "0123456789abcdef0123456789abcdef"
	}
	return hex.EncodeToString(b)
}
