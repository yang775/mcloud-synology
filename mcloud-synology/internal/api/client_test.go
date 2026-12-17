package api

import (
	"os"
	"strings"
	"testing"
)

func TestDecryptAESECB(t *testing.T) {
	raw, err := os.ReadFile("/tmp/ct.hex")
	if err != nil {
		t.Skip("no vector")
	}
	out, err := DecryptAESECB(strings.TrimSpace(string(raw)), "qPqDw263XgFgL3u8")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "authToken") {
		t.Fatalf("解密结果异常: %s", out)
	}
	t.Logf("解密成功: %s", out)
}

func TestHashPassword(t *testing.T) {
	got := HashPassword("123456")
	if got != strings.ToUpper(got) || len(got) != 40 {
		t.Fatalf("hash 格式异常: %s", got)
	}
	t.Logf("sha1(fetion.com.cn:123456)=%s", got)
}
