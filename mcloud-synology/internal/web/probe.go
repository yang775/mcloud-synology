package web

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mcloudsnc/internal/api"
)

// handleProbeUpload 是给真机用的上传探测：在云端根目录建两个同名探针文件，
// 一个用"小文件"最少字段，一个带 contentType/parallelUpload/partInfos，
// 把服务端的原始回包原样吐出来，方便判断到底哪组参数能过。
// 探测完会把建出来的文件从回收站删掉（不删用户数据）。
func (s *Server) handleProbeUpload(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Snapshot()
	if c.Token == "" {
		writeErr(w, 401, "尚未登录")
		return
	}
	parent := r.URL.Query().Get("parent")
	if parent == "" {
		parent = "/"
	}
	cl := s.client()
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()

	out := map[string]any{"parent": parent}
	out["routerHashErr"] = cl.EnsureRouterHash(ctx)
	hashes := map[string]string{}
	for k, v := range cl.RouterHash {
		hashes[k] = v
	}
	out["routerHash"] = hashes

	base := "__mcloud_probe_" + time.Now().Format("150405")
	size := int64(1024)
	if q := r.URL.Query().Get("size"); q != "" {
		if v, err := strconv.ParseInt(q, 10, 64); err == nil && v > 0 {
			size = v
		}
	}
	full := r.URL.Query().Get("minimal") == ""

	// alg 用逗号分隔，可一次把多个算法名批量试掉；默认只试真机认可的两个。
	algs := []string{}
	if q := r.URL.Query().Get("alg"); q != "" {
		for _, a := range strings.Split(q, ",") {
			if a = strings.TrimSpace(a); a != "" {
				algs = append(algs, a)
			}
		}
	} else {
		algs = []string{"sha256"}
	}

	out["size"] = size
	out["full"] = full
	var results []api.ProbeResult
	for _, alg := range algs {
		pr := cl.ProbeCreateAlg(ctx, parent, base+"_"+alg+".bin", size, alg, full)
		results = append(results, pr)
		if pr.FileID != "" {
			_ = cl.Delete(ctx, []string{pr.FileID})
		}
	}
	out["algResults"] = results
	writeJSON(w, out)
}
