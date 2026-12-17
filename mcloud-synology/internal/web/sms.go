package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"mcloudsnc/internal/api"
	"mcloudsnc/internal/config"
)

// 短信验证码有效期。后台一般 5 分钟有效，这里放宽到 10 分钟，超时就让用户重新获取。
const smsSessionTTL = 10 * time.Minute

// maskPhone 把手机号中间四位打码，用于页面提示。
func maskPhone(p string) string {
	p = strings.TrimSpace(p)
	if len(p) < 7 {
		return p
	}
	return p[:3] + "****" + p[len(p)-4:]
}

func (s *Server) putSMSSession(account string, le *api.LoginError) {
	s.smsMu.Lock()
	defer s.smsMu.Unlock()
	if s.smsSess == nil {
		s.smsSess = make(map[string]*smsSession)
	}
	// 顺手清掉过期会话，避免长期驻留。
	for k, v := range s.smsSess {
		if time.Now().After(v.ExpireAt) {
			delete(s.smsSess, k)
		}
	}
	s.smsSess[account] = &smsSession{
		Account:    account,
		RecordID:   le.RecordID,
		ProtectTyp: le.ProtectType,
		ExpireAt:   time.Now().Add(smsSessionTTL),
	}
}

func (s *Server) getSMSSession(account string) *smsSession {
	s.smsMu.Lock()
	defer s.smsMu.Unlock()
	sess := s.smsSess[account]
	if sess == nil || time.Now().After(sess.ExpireAt) {
		return nil
	}
	return sess
}

// persistLogin 登录成功后的统一收尾：写配置 + 自动建账号目录 + 回包。
func (s *Server) persistLogin(w http.ResponseWriter, account, token, domainID string, router, routerHash map[string]string) {
	s.cfg.Update(func(cfg *config.Config) {
		cfg.Account = account
		cfg.Token = token
		if domainID != "" {
			cfg.UserDomainID = domainID
		}
		if len(router) > 0 {
			cfg.Router = router
		}
		if len(routerHash) > 0 {
			cfg.RouterHash = routerHash
		}
		// 云端令牌已足够完成同步，不保存明文密码；同时清掉旧版本留下的值。
		cfg.Password = ""
	})
	if err := s.cfg.Save(); err != nil {
		writeErr(w, 500, "保存配置失败: "+err.Error())
		return
	}
	s.resetCloudSessionCaches()
	s.log.Printf("登录成功: %s", maskPhone(account))

	// 登录完成后自动在共享文件夹里建好「我的移动云盘」，用户不用再点确认。
	dir, perr := s.ensureAccountDir()
	if perr != nil {
		s.log.Printf("自动建目录失败: %v", perr)
	}
	writeJSON(w, map[string]any{"ok": true, "account": account, "localDir": dir, "dirError": errText(perr)})
}

// smsSend 重新下发短信验证码（页面「获取验证码 / 重新发送」按钮）。
func (s *Server) smsSend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account string `json:"account"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	account := strings.TrimSpace(body.Account)
	if account == "" {
		account = s.cfg.Snapshot().Account
	}
	if account == "" {
		writeErr(w, 400, "请先填写手机号")
		return
	}
	c := s.cfg.Snapshot()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	random, err := api.SendSMSLoginCode(ctx, account, c.ClientType)
	if err != nil {
		var le *api.LoginError
		if errors.As(err, &le) {
			s.log.Printf("下发短信验证码失败: %s %s", le.Code, le.Message)
			writeErr(w, 502, le.Message)
			return
		}
		s.log.Printf("下发短信验证码失败: %v", err)
		writeErr(w, 502, "下发验证码失败："+err.Error())
		return
	}

	// 把这次的 random 记进会话（recordID 若上次登录已拿到就沿用）。
	s.smsMu.Lock()
	sess := s.smsSess[account]
	if sess == nil {
		sess = &smsSession{Account: account}
		s.smsSess[account] = sess
	}
	sess.Random = random
	sess.ExpireAt = time.Now().Add(smsSessionTTL)
	s.smsMu.Unlock()

	s.log.Printf("已向 %s 下发短信验证码", maskPhone(account))
	writeJSON(w, map[string]any{"ok": true, "phone": maskPhone(account), "reused": true})
}

// smsVerify 校验短信验证码并完成登录。
func (s *Server) smsVerify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account string `json:"account"`
		Code    string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	account := strings.TrimSpace(body.Account)
	code := strings.TrimSpace(body.Code)
	if account == "" || code == "" {
		writeErr(w, 400, "请填写手机号和验证码")
		return
	}

	sess := s.getSMSSession(account)
	if sess == nil || sess.Random == "" {
		writeErr(w, 400, "验证码会话已过期，请点「获取验证码」重新发送")
		return
	}

	c := s.cfg.Snapshot()
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()

	res, err := api.LoginWithSMS(ctx, account, sess.Random, code, sess.RecordID, c.ClientType, c.CPID, c.AppVersion)
	if err != nil {
		var le *api.LoginError
		if errors.As(err, &le) {
			s.log.Printf("短信验证码校验失败: %s %s", le.Code, le.Message)
			writeErr(w, 401, "验证码校验失败："+le.Message)
			return
		}
		s.log.Printf("短信验证码校验失败: %v", err)
		writeErr(w, 401, err.Error())
		return
	}

	// 登录成功，会话作废，避免同一条码被重复使用。
	s.smsMu.Lock()
	delete(s.smsSess, account)
	s.smsMu.Unlock()

	s.persistLogin(w, res.Account, res.Token, res.UserDomainID, res.Router, res.RouterHash)
}
