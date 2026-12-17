package api

import "testing"

func TestModuleFor(t *testing.T) {
	cases := map[string]string{
		"/hcy/file/list":                      "personal",
		"/hcy/family/adapter/openApi/getUser": "family",
		"/hcy/mutual/adapter/x":               "shareGroup",
		"/user/disk/quota/detail":             "user",
		"/user/thirdlogin":                    "userlogin",
		"/mount/file/list":                    "mount",
	}
	for p, want := range cases {
		if got := moduleFor(p); got != want {
			t.Errorf("moduleFor(%s)=%s want %s", p, got, want)
		}
	}
}

func TestRouterBase(t *testing.T) {
	c := &Client{Router: map[string]string{"personal": "https://p.example.com/personal", "user": "https://u.example.com/user"}}
	if got := c.routerBase("personal"); got != "https://p.example.com" {
		t.Errorf("personal=%s", got)
	}
	if got := c.routerBase("user"); got != "https://u.example.com" {
		t.Errorf("user=%s", got)
	}
	// 没有 routerInfo 时用默认值
	c2 := &Client{}
	if got := c2.routerBase("personal"); got != defaultPersonalURL {
		t.Errorf("fallback personal=%s", got)
	}
}
