package api

import "testing"

// 参考值由 openssl 生成，对应 AES-128-CBC + PKCS7 填充的加密结果
// 再取 base64(iv ‖ ciphertext)：
//
//	printf '123' | openssl enc -aes-128-cbc -K $(printf 'CREATPUZZLE03F9A'|xxd -p) \
//	  -iv $(printf 'E526E1F3F9765444'|xxd -p) -base64 -A
func TestEncryptPuzzleCode(t *testing.T) {
	want := "RTUyNkUxRjNGOTc2NTQ0NB7FQMZ1WamKsT4+TAyA3hM="
	got, err := EncryptPuzzleCode("123")
	if err != nil {
		t.Fatalf("加密出错: %v", err)
	}
	if got != want {
		t.Fatalf("密文不一致\n got=%s\nwant=%s", got, want)
	}
	// 定长校验：16 字节 IV + 16 字节密文 = 32 字节，base64 后 44 字符
	if len(got) != 44 {
		t.Fatalf("长度异常: %d (%s)", len(got), got)
	}
}
