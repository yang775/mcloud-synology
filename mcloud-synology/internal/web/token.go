package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
)

// tokenBundle 是一份「登录凭证」的完整内容，够还原出一个可用的会话。
type tokenBundle struct {
	Account      string
	Token        string
	UserDomainID string
	Router       map[string]string
	RouterHash   map[string]string
}

// tokenDTO 是导出文件的结构，导入时这个结构必须能原样吃回来。
type tokenDTO struct {
	Type         string            `json:"type"`
	Account      string            `json:"account"`
	Token        string            `json:"token"`
	UserDomainID string            `json:"userDomainId"`
	UserDomain2  string            `json:"userDomainID"`
	Router       map[string]string `json:"router"`
	RouterHash   map[string]string `json:"routerHash"`
}

// handleTokenExport 导出当前登录态（账号 + authToken + 各模块域名），
// 方便换机/重装后直接粘贴导入，不用再走一次短信验证。
func (s *Server) handleTokenExport(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Snapshot()
	if c.Token == "" {
		writeErr(w, 401, "尚未登录")
		return
	}
	writeJSON(w, map[string]any{
		"type":         "mcloud-sync-token",
		"account":      c.Account,
		"token":        c.Token,
		"userDomainId": c.UserDomainID,
		"router":       c.Router,
		"routerHash":   c.RouterHash,
		"exportedAt":   time.Now().Format("2006-01-02 15:04:05"),
	})
}

// parseTokenInput 解析用户粘贴的内容。用户手上可能有四种东西，都要认：
//
//  1. 本套件导出的整段 JSON（type/account/token/router…）
//  2. 请求头里的 Authorization：Basic base64("pc:账号:令牌")
//  3. 纯 base64 的 "pc:账号:令牌"
//  4. 手写的 账号:令牌，或者只有一串令牌（此时另填手机号）
func parseTokenInput(raw, hintAccount string) (tokenBundle, error) {
	var b tokenBundle
	raw = strings.TrimSpace(raw)
	hintAccount = strings.TrimSpace(hintAccount)
	if raw == "" {
		return b, errors.New("请粘贴令牌")
	}

	// 1) JSON
	if strings.HasPrefix(raw, "{") {
		var d tokenDTO
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			return b, errors.New("这段内容看着像 JSON 但解析失败：" + err.Error())
		}
		d.Token = strings.TrimSpace(d.Token)
		if d.Token == "" {
			return b, errors.New("JSON 里没有 token 字段")
		}
		b.Account = strings.TrimSpace(d.Account)
		b.Token = d.Token
		b.UserDomainID = strings.TrimSpace(d.UserDomainID)
		if b.UserDomainID == "" {
			b.UserDomainID = strings.TrimSpace(d.UserDomain2)
		}
		b.Router, b.RouterHash = d.Router, d.RouterHash
		if b.Account == "" {
			b.Account = hintAccount
		}
		if b.Account == "" {
			return b, errors.New("JSON 里没有 account，请把手机号也填上")
		}
		return b, nil
	}

	// 2) Basic xxx / 3) 纯 base64（长串从终端复制常带换行，先去掉）
	body := raw
	if len(body) > 6 && strings.EqualFold(body[:6], "basic ") {
		body = strings.TrimSpace(body[6:])
	}
	compact := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, body)
	if decoded, err := base64.StdEncoding.DecodeString(compact); err == nil {
		s := string(decoded)
		if strings.HasPrefix(s, "pc:") {
			return splitAccountToken(strings.TrimPrefix(s, "pc:"), hintAccount)
		}
		if strings.Contains(s, ":") && isPrintable(s) {
			return splitAccountToken(s, hintAccount)
		}
	}

	// 4) 明文 账号:令牌
	if strings.HasPrefix(compact, "pc:") {
		return splitAccountToken(strings.TrimPrefix(compact, "pc:"), hintAccount)
	}
	if strings.Count(compact, ":") == 1 {
		return splitAccountToken(compact, hintAccount)
	}

	// 只剩一串令牌
	b.Token = compact
	b.Account = hintAccount
	if b.Account == "" {
		return b, errors.New("只给了令牌串，还需要手机号（在上面「手机号」里填一次）")
	}
	return b, nil
}

// splitAccountToken 把 "账号:令牌" 拆开；账号缺失时用页面上填的手机号。
func splitAccountToken(s, hint string) (tokenBundle, error) {
	var b tokenBundle
	s = strings.TrimSpace(s)
	i := strings.LastIndex(s, ":")
	if i <= 0 || i == len(s)-1 {
		return b, errors.New("凭据格式不对，应为「手机号:令牌」")
	}
	b.Account = strings.TrimSpace(s[:i])
	b.Token = strings.TrimSpace(s[i+1:])
	if b.Account == "" {
		b.Account = strings.TrimSpace(hint)
	}
	if b.Token == "" {
		return b, errors.New("令牌为空")
	}
	return b, nil
}

// looksLikeNetErr 区分「令牌不对」和「根本没连上」：给用户的提示完全不同。
func looksLikeNetErr(msg string) bool {
	for _, k := range []string{"timeout", "no such host", "connection refused", "connection reset", "EOF", "network is unreachable", "TLS handshake"} {
		if strings.Contains(msg, k) {
			return true
		}
	}
	return false
}

func isPrintable(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// tempClient 用「还没保存的」凭据造一个客户端，用来先验证再落盘。
func (s *Server) tempClient(b tokenBundle) *api.Client {
	c := s.cfg.Snapshot()
	cl := api.New(b.Account, b.Token, b.UserDomainID, c.BaseURL)
	cl.ClientType = c.ClientType
	cl.CPID = c.CPID
	cl.Version = c.AppVersion
	cl.Channel = c.Channel
	cl.DeviceID = c.DeviceID
	if len(b.Router) > 0 {
		cl.Router = b.Router
	} else {
		cl.Router = c.Router
	}
	if len(b.RouterHash) > 0 {
		cl.RouterHash = b.RouterHash
	} else {
		cl.RouterHash = c.RouterHash
	}
	return cl
}

// verifyBundle 拿根目录列表当试金石：能列出来才算令牌真的可用。
// 顺带把空间用量捞回来，页面进门就有数字，不用再等一次请求。
func verifyBundle(ctx context.Context, cl *api.Client) (total, used int64, err error) {
	if _, _, err = cl.List(ctx, "/", "", 20); err != nil {
		return 0, 0, err
	}
	total, used, _, qerr := cl.Quota(ctx)
	if qerr != nil {
		// 列表能过就说明令牌有效，配额查不到不影响登录。
		return 0, 0, nil
	}
	return total, used, nil
}

// handleTokenImport 导入令牌：先验证，通过才写配置。
// 页面登录卡的「导入令牌」和设置页的「导入令牌」都走这里。
func (s *Server) handleTokenImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Raw          string            `json:"raw"`
		Account      string            `json:"account"`
		Token        string            `json:"token"`
		UserDomainID string            `json:"userDomainId"`
		Router       map[string]string `json:"router"`
		RouterHash   map[string]string `json:"routerHash"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	var b tokenBundle
	var err error
	if strings.TrimSpace(body.Raw) != "" {
		b, err = parseTokenInput(body.Raw, body.Account)
	} else if strings.TrimSpace(body.Token) != "" {
		// 老接口形状：account + token 分开传
		b = tokenBundle{
			Account:      strings.TrimSpace(body.Account),
			Token:        strings.TrimSpace(body.Token),
			UserDomainID: strings.TrimSpace(body.UserDomainID),
			Router:       body.Router,
			RouterHash:   body.RouterHash,
		}
		if b.Account == "" {
			err = errors.New("缺少手机号")
		}
	} else {
		err = errors.New("请粘贴令牌")
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	cl := s.tempClient(b)
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	total, used, verr := verifyBundle(ctx, cl)
	if verr != nil {
		s.log.Printf("令牌校验失败（%s）: %v", b.Account, verr)
		msg := verr.Error()
		if looksLikeNetErr(msg) {
			msg = "连不上移动云盘（" + msg + "）。请确认 NAS 能正常访问外网；网络恢复后重试即可，令牌本身可能没问题"
		}
		writeErr(w, 400, "令牌校验失败："+msg)
		return
	}

	s.cfg.Update(func(cfg *config.Config) {
		cfg.Account = b.Account
		cfg.Token = b.Token
		if b.UserDomainID != "" {
			cfg.UserDomainID = b.UserDomainID
		}
		if len(b.Router) > 0 {
			cfg.Router = b.Router
		}
		if len(b.RouterHash) > 0 {
			cfg.RouterHash = b.RouterHash
		}
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, 500, "校验通过但保存配置失败: "+err.Error())
		return
	}
	s.log.Printf("已导入令牌并验证通过: %s", b.Account)

	dir, perr := s.ensureAccountDir()
	res := map[string]any{
		"ok":       true,
		"account":  b.Account,
		"verified": true,
		"localDir": dir,
	}
	if total > 0 {
		res["quotaTotal"] = total
		res["quotaUsed"] = used
	}
	if perr != nil {
		res["dirError"] = perr.Error()
	}
	writeJSON(w, res)
}

// handleCloudLogout 注销移动云盘账号：清掉令牌与相关缓存，套件自身的登录（面板账号）保留。
func (s *Server) handleCloudLogout(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Snapshot()
	if c.Account == "" && c.Token == "" {
		writeJSON(w, map[string]any{"ok": true, "account": ""})
		return
	}
	s.cfg.Update(func(cfg *config.Config) {
		cfg.Account = ""
		cfg.Token = ""
		cfg.UserDomainID = ""
		cfg.Password = ""
		cfg.Router = nil
		cfg.RouterHash = nil
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, 500, "保存配置失败: "+err.Error())
		return
	}
	// 未完成的短信验证会话也一并作废
	s.smsMu.Lock()
	s.smsSess = make(map[string]*smsSession)
	s.smsMu.Unlock()

	s.log.Printf("已注销移动云盘账号: %s（同步暂停，重新登录后自动恢复）", c.Account)
	writeJSON(w, map[string]any{"ok": true, "account": c.Account})
}
