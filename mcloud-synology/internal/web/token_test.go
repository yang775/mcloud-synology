package web

import (
	"encoding/base64"
	"encoding/json"
	"mcloudsnc/internal/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 令牌导入要能吃下用户手头各种形状，先把解析单测掉：解析错了后面验证再准也没用。
func TestParseTokenInput(t *testing.T) {
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("pc:18800001111:tok-abc"))
	plainB64 := base64.StdEncoding.EncodeToString([]byte("pc:18800001111:tok-abc"))
	jsonText := `{"type":"mcloud-sync-token","account":"18800001111","token":"tok-abc","userDomainId":"d1","router":{"personal":"https://p.example"}}`

	cases := []struct {
		name    string
		raw     string
		hint    string
		account string
		token   string
		domain  string
		router  string
		wantErr string
	}{
		{name: "导出JSON", raw: jsonText, account: "18800001111", token: "tok-abc", domain: "d1", router: "https://p.example"},
		{name: "Authorization头", raw: basic, account: "18800001111", token: "tok-abc"},
		{name: "裸base64", raw: plainB64, account: "18800001111", token: "tok-abc"},
		{name: "明文账号冒号令牌", raw: "18800001111:tok-abc", account: "18800001111", token: "tok-abc"},
		{name: "只给令牌靠手机号补齐", raw: "tok-abc", hint: "18800001111", account: "18800001111", token: "tok-abc"},
		{name: "只给令牌又没手机号", raw: "tok-abc", wantErr: "手机号"},
		{name: "空内容", raw: "   ", wantErr: "请粘贴令牌"},
		{name: "JSON没token", raw: `{"account":"18800001111"}`, wantErr: "token"},
	}
	for _, c := range cases {
		b, err := parseTokenInput(c.raw, c.hint)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("%s: 期望报错含 %q，实际 %v", c.name, c.wantErr, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: 意外报错 %v", c.name, err)
		}
		if b.Account != c.account || b.Token != c.token {
			t.Fatalf("%s: 解析结果不对 %+v", c.name, b)
		}
		if c.domain != "" && b.UserDomainID != c.domain {
			t.Fatalf("%s: userDomainId 不对 %q", c.name, b.UserDomainID)
		}
		if c.router != "" && b.Router["personal"] != c.router {
			t.Fatalf("%s: router 没带过来 %v", c.name, b.Router)
		}
	}
}

// 注销要清干净凭证，但别动同步目录对这类业务配置。
func TestCloudLogoutClearsCredential(t *testing.T) {
	s := newAuthTestServer(t)
	s.cfg.Update(func(c *config.Config) {
		c.Account = "18800001111"
		c.Token = "tok-abc"
		c.UserDomainID = "d1"
		c.Password = "pwd"
		c.Router = map[string]string{"personal": "https://p.example"}
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/logout", strings.NewReader("{}"))
	s.handleCloudLogout(rec, req)
	if rec.Code != 200 {
		t.Fatalf("注销应 200，实际 %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["account"] != "18800001111" {
		t.Fatalf("应回显被注销的账号，实际 %v", out["account"])
	}

	c := s.cfg.Snapshot()
	if c.Account != "" || c.Token != "" || c.UserDomainID != "" || c.Password != "" {
		t.Fatalf("凭证没清干净: account=%q token=%q domain=%q pass=%q", c.Account, c.Token, c.UserDomainID, c.Password)
	}
	if len(c.Router) != 0 {
		t.Fatalf("router 没清: %v", c.Router)
	}

	// 再点一次注销也要是 200，不能报错打断页面
	rec = httptest.NewRecorder()
	s.handleCloudLogout(rec, httptest.NewRequest("POST", "/api/logout", strings.NewReader("{}")))
	if rec.Code != http.StatusOK {
		t.Fatalf("重复注销应 200，实际 %d", rec.Code)
	}
}
