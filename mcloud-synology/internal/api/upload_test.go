package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPartUploadURLs(t *testing.T) {
	resp := map[string]any{
		"code": "0000",
		"data": map[string]any{
			"data": map[string]any{
				"fileId": "F1",
				"partInfos": []any{
					map[string]any{"partNumber": 1.0, "uploadUrl": "https://up/1"},
					map[string]any{"partNumber": 2.0, "uploadUrl": "https://up/2"},
				},
			},
		},
	}
	got := partUploadURLs(resp)
	if len(got) != 2 || got[0] != "https://up/1" || got[1] != "https://up/2" {
		t.Fatalf("unexpected: %v", got)
	}
}

func TestCalcPartInfos(t *testing.T) {
	small := calcPartInfos(3 << 20)
	if len(small) != 1 || numOf(small[0]["partSize"]) != 3<<20 {
		t.Fatalf("small file parts: %v", small)
	}
	big := calcPartInfos(12 << 30)
	if len(big) > maxBurstNum {
		t.Fatalf("too many parts: %d", len(big))
	}
	var sum int64
	for _, p := range big {
		sum += int64(numOf(p["partSize"]))
	}
	if sum != 12<<30 {
		t.Fatalf("parts cover %d, want %d", sum, 12<<30)
	}
}

func TestCreateFileDropsBadField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if v, ok := body["fileRenameMode"]; !ok || v != "auto_rename" {
			_, _ = w.Write([]byte(`{"success":false,"code":"04000002","message":"同名文件处理模式不符合标准"}`))
			return
		}

		if v, ok := body["contentHashAlgorithm"]; !ok || v != "sha1" {
			_, _ = w.Write([]byte(`{"success":false,"code":"04000002","message":"文件内容hash算法名不符合标准"}`))
			return
		}
		if v, ok := body["contentHash"]; !ok || v == "" {
			_, _ = w.Write([]byte(`{"success":false,"code":"04000002","message":"文件内容hash或算法名不允许为空"}`))
			return
		}
		if _, ok := body["parallelUpload"]; ok {
			_, _ = w.Write([]byte(`{"success":false,"code":"04000002","message":"parallelUpload格式不匹配"}`))
			return
		}
		if _, ok := body["fileRenameMode"]; !ok {
			_, _ = w.Write([]byte(`{"success":false,"code":"04000002","message":"fileRenameMode格式不匹配"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":"0000","data":{"data":{"fileId":"F1","partInfos":[{"partNumber":1,"uploadUrl":"https://up/1"}]}}}`))
	}))
	defer srv.Close()

	c := New("18800000000", "T", "D", "https://yun.139.com")
	c.Router = map[string]string{"personal": srv.URL}

	out, _, err := c.createFile(context.Background(), map[string]any{
		"parentFileId": "/", "name": "a.zst", "type": "file", "size": 1024,
		"parallelUpload": false, "contentHash": "ABC",
	}, nil)
	if err != nil {
		t.Fatalf("createFile: %v", err)
	}
	if str(dig(out, "fileId", "id")) != "F1" {
		t.Fatalf("fileId missing: %v", out)
	}
}

// 算法名被换掉时，摘要必须跟着重算，不能拿 md5 去配 sha1。
func TestCreateFileRecomputesDigest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if v, _ := m["contentHashAlgorithm"].(string); v != "sha1" {
			_, _ = w.Write([]byte(`{"success":false,"code":"04000002","message":"文件内容hash算法名不符合标准"}`))
			return
		}
		if v, _ := m["contentHash"].(string); v != "SHA1-DIGEST" {
			_, _ = w.Write([]byte(`{"success":false,"code":"04000002","message":"请求参数不合法(00010002)"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":"0000","data":{"data":{"fileId":"F2"}}}`))
	}))
	defer srv.Close()

	c := New("18800000000", "T", "D", "https://yun.139.com")
	c.Router = map[string]string{"personal": srv.URL}
	c.RouterHash = map[string]string{"personal": "md5"}

	out, _, err := c.createFile(context.Background(), map[string]any{
		"parentFileId": "/", "name": "a.bin", "type": "file", "size": 1024,
		"contentHash": "MD5-DIGEST", "contentHashAlgorithm": "md5",
		"fileRenameMode": "auto_rename",
	}, func(alg string) (string, error) {
		if alg == "sha1" {
			return "SHA1-DIGEST", nil
		}
		return "MD5-DIGEST", nil
	})
	if err != nil {
		t.Fatalf("createFile: %v", err)
	}
	if str(dig(out, "fileId", "id")) != "F2" {
		t.Fatalf("fileId missing: %v", out)
	}
}

func TestFieldFromMsg(t *testing.T) {
	cases := map[string]string{
		"parallelUpload格式不匹配": "parallelUpload",
		"fileRenameMode格式不匹配": "fileRenameMode",
		"随便一个错":               "",
	}
	for msg, want := range cases {
		if got := fieldFromMsg(msg); got != want {
			t.Fatalf("%q -> %q, want %q", msg, got, want)
		}
	}
}
