package api

import "testing"

func TestGuid32(t *testing.T) {
	g := guid32()
	if len(g) != 32 {
		t.Fatalf("长度应为 32，实际 %d(%s)", len(g), g)
	}
	for _, c := range g {
		if !(c >= '0' && c <= '9') && !(c >= 'A' && c <= 'F') {
			t.Fatalf("应为大写十六进制: %s", g)
		}
	}
	if guid32() == g {
		t.Fatalf("两次生成相同: %s", g)
	}
}

func TestSafeVerifyCodeEncrypt(t *testing.T) {
	got := SafeVerifyCodeEncrypt("ABC13800138000123456")
	if got != "F3546B044800EC145118480C2D48E926" {
		t.Fatalf("MD5 不一致 got=%s", got)
	}
}
