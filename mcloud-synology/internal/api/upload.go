package api

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const pdsUploadPath = "/richlifeApp/devapp/IUploadAndDownload"

// PDS 老通道的域名和 /hcy 不同，基址为 upload.mcloud.139.com。
const pdsUploadBase = "https://upload.mcloud.139.com"
const pdsUploadBase4 = "https://upload4.caiyun.feixin.10086.cn"

// UploadResult 描述一次上传的结果。
type UploadResult struct {
	FileID string
	// 上传后回读到的云端条目：大小和时间戳写回同步状态，
	// 否则下一轮拿旧基线比较会认为"云端又变了"，没完没了重传。
	RemoteSize      int64
	RemoteUpdatedAt int64
	Strategy        string // hcy | pds
	Raw             string
}

// Upload 上传本地文件到 parent 目录。先走新平台 /hcy/file/create，失败再退回老 PDS 协议。
func (c *Client) Upload(ctx context.Context, parent, localPath string) (*UploadResult, error) {
	return c.UploadWithProgress(ctx, parent, localPath, nil)
}

// UploadWithProgress 与 Upload 相同，额外回调已上传字节数（用于任务页进度条）。
func (c *Client) UploadWithProgress(ctx context.Context, parent, localPath string, progress func(done, total int64)) (*UploadResult, error) {
	name := filepath.Base(localPath)
	info, err := os.Stat(localPath)
	if err != nil {
		return nil, err
	}
	sum, err := fileMD5(localPath)
	if err != nil {
		return nil, err
	}

	res, err := c.uploadHCY(ctx, parent, localPath, name, info.Size(), sum, progress)
	if err == nil {
		return res, nil
	}
	// PDS 老通道的域名在当前网络里解析不到（NXDOMAIN），默认关闭；
	// 需要时设 MCLOUD_PDS_FALLBACK=1 再试，免得日志被三条 DNS 错误淹没。
	if os.Getenv("MCLOUD_PDS_FALLBACK") == "1" {
		if r2, err2 := c.uploadPDS(ctx, parent, localPath, name, info.Size(), sum); err2 == nil {
			return r2, nil
		} else {
			return nil, fmt.Errorf("%v；PDS 回退也失败: %v", err, err2)
		}
	}
	return nil, err
}

func (c *Client) uploadHCY(ctx context.Context, parent, localPath, name string, size int64, sum string, progress func(done, total int64)) (*UploadResult, error) {
	parts := calcPartInfos(size)

	// 参数按移动云盘上传接口文档构造：
	// fileRenameMode 是 "auto_rename" / "force_rename"，contentType 写的是
	// "application/oct-stream"（不是 octet-stream），parallelUpload 是布尔，
	// 每个分片还要带 parallelHashCtx.partOffset。
	if e := c.EnsureRouterHash(ctx); e != "" {
		c.mu.Lock()
		c.routerHashErr = e
		c.mu.Unlock()
	}

	// 摘要按算法名缓存：文件可能上 G，切换候选算法时才重算，正常路径只读一遍。
	digestCache := map[string]string{}
	hashFn := func(alg string) (string, error) {
		if d, ok := digestCache[alg]; ok {
			return d, nil
		}
		d, err := c.cachedDigest(localPath, alg)
		if err != nil {
			return "", err
		}
		digestCache[alg] = d
		return d, nil
	}
	alg := c.preferredHash()
	digest, err := hashFn(alg)
	if err != nil {
		return nil, err
	}

	out, raw, err := c.createFile(ctx, map[string]any{
		"parentFileId":         parent,
		"name":                 name,
		"type":                 "file",
		"contentType":          "application/oct-stream",
		"size":                 size,
		"contentHash":          digest,
		"contentHashAlgorithm": alg,
		"parallelUpload":       false,
		"fileRenameMode":       c.preferredRename(),
		"partInfos":            parts,
	}, hashFn)
	if err != nil {
		c.mu.Lock()
		rerr := c.routerHashErr
		c.mu.Unlock()
		return nil, fmt.Errorf("create 失败（算法名=%s，路由=%s）: %w", alg, first(rerr, "ok"), err)
	}

	fileID := str(dig(out, "fileId", "id"))
	if fileID == "" {
		return nil, fmt.Errorf("create 未返回 fileId: %s", snippet(raw))
	}
	urls := partUploadURLs(out)
	if len(urls) == 0 {
		// 秒传：服务端已有同样内容（rapidUpload || exist 为真）
		rapid, _ := dig(out, "rapidUpload", "fastUpload").(bool)
		exist, _ := dig(out, "exist").(bool)
		if size == 0 || rapid || exist {
			// 秒传也要核对：服务端说"已有"，云端未必真有这个大小
			ent, err := c.VerifyRemote(ctx, parent, name, size)
			if err != nil {
				return nil, fmt.Errorf("秒传未通过核对（fileId=%s）: %w", fileID, err)
			}
			if progress != nil {
				progress(size, size)
			}
			return &UploadResult{FileID: fileID, RemoteSize: ent.Size, RemoteUpdatedAt: ent.UpdatedAt, Strategy: "hcy-rapid", Raw: snippet(raw)}, nil
		}
		// 绝不能把「没有上传地址」当成上传成功，否则本地会记成已同步
		return nil, fmt.Errorf("create 成功但没有上传地址（fileId=%s）: %s", fileID, snippet(raw))
	}
	if len(urls) == 1 && len(parts) > 1 {
		// 只给了一个地址：按整文件 PUT，避免错误的 Range 语义
		if err := c.putFile(ctx, urls[0], localPath, func(n int64) {
			if progress != nil {
				progress(n, size)
			}
		}); err != nil {
			return nil, err
		}
		if progress != nil {
			progress(size, size)
		}
	} else {
		var off int64
		for i, u := range urls {
			if i >= len(parts) {
				break
			}
			sz := int64(numOf(parts[i]["partSize"]))
			// 回调给的是「本片已传字节」的绝对值（重试时会归零重算），
			// 加上 off 才是整个文件的进度，进度条不会跳。
			if err := c.putRange(ctx, u, localPath, off, sz, func(n int64) {
				if progress != nil {
					progress(off+n, size)
				}
			}); err != nil {
				return nil, fmt.Errorf("分片 %d/%d 上传失败（已耗时较长，下一轮会重试本文件）: %w", i+1, len(parts), err)
			}
			off += sz
			if progress != nil {
				progress(off, size)
			}
		}
	}
	uploadID := str(dig(out, "uploadId", "uploadID", "upload_id"))
	if err := c.completeUpload(ctx, fileID, uploadID, digest, alg, size, name, parent, parts); err != nil {
		return nil, fmt.Errorf("file/complete 失败（fileId=%s）: %w", fileID, err)
	}
	ent, err := c.VerifyRemote(ctx, parent, name, size)
	if err != nil {
		return nil, fmt.Errorf("上传后核对失败（fileId=%s）: %w", fileID, err)
	}
	return &UploadResult{FileID: fileID, RemoteSize: ent.Size, RemoteUpdatedAt: ent.UpdatedAt, Strategy: "hcy", Raw: snippet(raw)}, nil
}

// completeUpload 通知服务端分片齐了（EOS 的 multipart 需要这一步收尾）。
// 真机日志里服务端轮流报「上传id不允许为空 / 文件内容hash算法名不允许为空 /
// 文件内容hash值不允许为空」，说明它同时校验 uploadId、算法名、hash 值三项，
// 只传 fileId+uploadId 永远过不去。这里按「字段从全到少」试，成功一次就记住。
func (c *Client) completeUpload(ctx context.Context, fileID, uploadID, digest, alg string, size int64, name, parent string, parts []map[string]any) error {
	base := map[string]any{"fileId": fileID, "uploadId": uploadID}
	full := map[string]any{}
	for k, v := range base {
		full[k] = v
	}
	full["contentHash"] = digest
	full["contentHashAlgorithm"] = alg

	withSize := map[string]any{}
	for k, v := range full {
		withSize[k] = v
	}
	withSize["size"] = size
	withSize["name"] = name
	withSize["parentFileId"] = parent

	cands := []map[string]any{full, withSize, base}

	var lastErr error
	start := c.completeIdx()
	for k := 0; k < len(cands); k++ {
		idx := (start + k) % len(cands)
		out, raw, err := c.PostJSON(ctx, "/hcy/file/complete", cands[idx])
		if err != nil {
			lastErr = err
			continue
		}
		if okCode(out) {
			c.setCompleteIdx(idx)
			return nil
		}
		lastErr = fmt.Errorf("code=%s %s body=%s", str(dig(out, "code", "resultCode")), str(dig(out, "message", "msg")), snippetLong(raw))
	}
	return lastErr
}

func (c *Client) completeIdx() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cplIdx
}

func (c *Client) setCompleteIdx(i int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cplIdx = i
}

const (
	burstSize   = int64(20 << 20) // 20 MB，与上传接口文档一致
	maxBurstNum = 100             // pdsMaxBurstNum
)

// calcPartInfos 按接口规则切分片：20MB 一片、最多 100 片；
// 超过 2GB 的文件按「片数 100」反算分片大小，保证整文件被覆盖。
func calcPartInfos(size int64) []map[string]any {
	ps := burstSize
	if size > burstSize*maxBurstNum {
		ps = (size + maxBurstNum - 1) / maxBurstNum
	}
	return calcParts(size, ps)
}

func calcParts(size, ps int64) []map[string]any {
	if ps <= 0 {
		ps = burstSize
	}
	parts := []map[string]any{}
	for n, off := 1, int64(0); off < size; n++ {
		cur := ps
		if size-off < cur {
			cur = size - off
		}
		parts = append(parts, map[string]any{
			"parallelHashCtx": map[string]any{"partOffset": off},
			"partNumber":      n,
			"partSize":        cur,
		})
		off += cur
	}
	if len(parts) == 0 {
		parts = append(parts, map[string]any{
			"parallelHashCtx": map[string]any{"partOffset": 0},
			"partNumber":      1,
			"partSize":        int64(0),
		})
	}
	return parts
}

func (c *Client) preferredRename() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.renameMode != "" {
		return c.renameMode
	}
	return "auto_rename"
}

func (c *Client) preferredHash() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hashAlg != "" {
		return c.hashAlg
	}
	// 优先使用 routerInfo 中该模块的 hashName（账号真实配置）
	if h := c.RouterHash["personal"]; h != "" {
		return h
	}
	return "sha256"
}

func guessMIME(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zip":
		return "application/zip"
	case ".zst":
		return "application/zstd"
	case ".log", ".txt", ".notes":
		return "text/plain"
	case ".iso":
		return "application/octet-stream"
	}
	return "application/octet-stream"
}

// partUploadURLs 从 create 响应里找分片上传地址（兼容平铺与 partInfos 两种结构）。
func partUploadURLs(v any) []string {
	var out []string
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			if u := str(t["uploadUrl"]); strings.HasPrefix(u, "http") {
				out = append(out, u)
			}
			for _, k := range []string{"partUploadUrl", "url"} {
				if u := str(t[k]); strings.HasPrefix(u, "http") {
					out = append(out, u)
				}
			}
			for _, val := range t {
				walk(val)
			}
		case []any:
			for _, val := range t {
				walk(val)
			}
		}
	}
	walk(v)
	// 去重（顶层 url 与 partInfos 里可能重复）
	seen := map[string]bool{}
	uniq := out[:0]
	for _, u := range out {
		if !seen[u] {
			seen[u] = true
			uniq = append(uniq, u)
		}
	}
	return uniq
}

func numOf(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	case string:
		var n int
		fmt.Sscanf(t, "%d", &n)
		return n
	}
	return 0
}

// countingReader 每读一块就把累计字节数回调出去，进度条不必等到整个分片传完才动。
type countingReader struct {
	r    io.Reader
	sent int64
	on   func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.sent += int64(n)
		if c.on != nil {
			c.on(c.sent)
		}
	}
	return n, err
}

const (
	// 单个分片最多给它 40 分钟：几十 GB 的文件切成 100 片，一片就是几百 MB，
	// 家宽上行 100Mbps 也要几分钟，原来 60s 的总超时必然失败。
	partPutTimeout = 40 * time.Minute
	partPutRetry   = 3
)

func (c *Client) upClient() *http.Client {
	if c.UpHTTP != nil {
		return c.UpHTTP
	}
	return c.HTTP
}

func (c *Client) putRange(ctx context.Context, url, localPath string, off, size int64, onBytes func(int64)) error {
	var lastErr error
	for attempt := 1; attempt <= partPutRetry; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 每次重试都把本片的计数归零，避免进度条越传越"超额"
		if onBytes != nil {
			onBytes(0)
		}
		lastErr = c.putRangeOnce(ctx, url, localPath, off, size, onBytes)
		if lastErr == nil {
			return nil
		}
		if attempt < partPutRetry {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt*5) * time.Second):
			}
		}
	}
	return lastErr
}

func (c *Client) putRangeOnce(ctx context.Context, url, localPath string, off, size int64, onBytes func(int64)) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	rctx, cancel := context.WithTimeout(ctx, partPutTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPut, url, &countingReader{r: io.NewSectionReader(f, off, size), on: onBytes})
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := c.upClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("分片 PUT HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

type pdsUploadResp struct {
	FileID    string `xml:"fileId"`
	UploadURL string `xml:"uploadUrl"`
	URL       string `xml:"url"`
	Result    struct {
		FileID    string `xml:"fileId"`
		UploadURL string `xml:"uploadUrl"`
		URL       string `xml:"url"`
	} `xml:"uploadFileResult"`
}

func (c *Client) uploadPDS(ctx context.Context, parent, localPath, name string, size int64, sum string) (*UploadResult, error) {
	suffix := strings.TrimPrefix(filepath.Ext(name), ".")
	body := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<uploadFile>
<MSISDN>%s</MSISDN>
<catalogID>%s</catalogID>
<uploadContentInfo>
<contentInfo>
<contentID>0</contentID>
<contentName><![CDATA[%s]]></contentName>
<contentSize>%d</contentSize>
<contentType>0</contentType>
<contentSuffix>%s</contentSuffix>
<digest>%s</digest>
</contentInfo>
</uploadContentInfo>
<manualRename>0</manualRename>
</uploadFile>`, xmlEscape(c.Account), xmlEscape(parent), cdata(name), size, xmlEscape(suffix), strings.ToUpper(sum))

	raw, err := c.postPDSUpload(ctx, body)
	if err != nil {
		return nil, err
	}
	var resp pdsUploadResp
	if err := xml.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("上传报文返回无法解析: %s", snippet(raw))
	}
	fileID := first(resp.FileID, resp.Result.FileID)
	uploadURL := first(resp.UploadURL, resp.URL, resp.Result.UploadURL, resp.Result.URL)
	if fileID == "" {
		return nil, fmt.Errorf("PDS 上传未返回 fileId: %s", snippet(raw))
	}
	if uploadURL == "" {
		return nil, fmt.Errorf("PDS 上传未返回 uploadUrl: %s", snippet(raw))
	}
	if err := c.putFile(ctx, uploadURL, localPath, nil); err != nil {
		return nil, err
	}
	// 上报完成
	complete := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<uploadComplete>
<MSISDN>%s</MSISDN>
<fileId>%s</fileId>
<contentSize>%d</contentSize>
<catalogID>%s</catalogID>
<digest>%s</digest>
<comlexFlag>0</comlexFlag>
<manualRename>0</manualRename>
</uploadComplete>`, xmlEscape(c.Account), xmlEscape(fileID), size, xmlEscape(parent), strings.ToUpper(sum))
	if _, err := c.postPDSUpload(ctx, complete); err != nil {
		return nil, fmt.Errorf("上报上传完成失败: %w", err)
	}
	return &UploadResult{FileID: fileID, Strategy: "pds"}, nil
}

func (c *Client) putFile(ctx context.Context, url, localPath string, onBytes func(int64)) error {
	var lastErr error
	for attempt := 1; attempt <= partPutRetry; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if onBytes != nil {
			onBytes(0)
		}
		lastErr = c.putFileOnce(ctx, url, localPath, onBytes)
		if lastErr == nil {
			return nil
		}
		if attempt < partPutRetry {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt*5) * time.Second):
			}
		}
	}
	return lastErr
}

func (c *Client) putFileOnce(ctx context.Context, url, localPath string, onBytes func(int64)) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, _ := f.Stat()
	rctx, cancel := context.WithTimeout(ctx, partPutTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPut, url, &countingReader{r: f, on: onBytes})
	if err != nil {
		return err
	}
	req.ContentLength = st.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := c.upClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		// 部分通道只接受 POST
		if _, err2 := f.Seek(0, io.SeekStart); err2 == nil {
			req2, _ := http.NewRequestWithContext(rctx, http.MethodPost, url, f)
			req2.ContentLength = st.Size()
			req2.Header.Set("Content-Type", "application/octet-stream")
			if resp2, err3 := c.upClient().Do(req2); err3 == nil {
				defer resp2.Body.Close()
				if resp2.StatusCode < 400 {
					if onBytes != nil {
						onBytes(st.Size())
					}
					return nil
				}
			}
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("PUT 对象失败 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// cachedDigest 跨轮复用摘要：文件没变（大小与 mtime 一致）就不再读一遍。
func (c *Client) cachedDigest(p, alg string) (string, error) {
	st, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	key := fmt.Sprintf("%s|%d|%d|%s", p, st.Size(), st.ModTime().UnixNano(), alg)
	c.digMu.Lock()
	if c.dig == nil {
		c.dig = map[string]string{}
	}
	if d, ok := c.dig[key]; ok {
		c.digMu.Unlock()
		return d, nil
	}
	c.digMu.Unlock()

	d, err := fileDigest(p, alg)
	if err != nil {
		return "", err
	}
	c.digMu.Lock()
	c.dig[key] = d
	// 缓存别无限长（文件多了会占几十 MB 字符串，但更主要是别留着过期条目）
	if len(c.dig) > 4096 {
		c.dig = map[string]string{key: d}
	}
	c.digMu.Unlock()
	return d, nil
}

func fileMD5(p string) (string, error) { return fileDigest(p, "md5") }

// fileDigest 按算法名算摘要。算法名跟着 contentHashAlgorithm 走：
// 声明 sha1 就得给 sha1，否则服务端校验不过（只回一句笼统的 00010002）。
func fileDigest(p, alg string) (string, error) {
	var h hash.Hash
	a := strings.ToLower(alg)
	switch {
	case strings.Contains(a, "sha256"):
		h = sha256.New()
	case strings.Contains(a, "sha1"):
		h = sha1.New()
	default:
		h = md5.New()
	}
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func first(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func cdata(s string) string {
	return strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>")
}

// postPDSUpload 打老 PDS 上传域名（成功一个即可，两个域名互为备份）。
func (c *Client) postPDSUpload(ctx context.Context, xmlBody string) ([]byte, error) {
	var firstErr error
	var lastErr error
	for _, base := range []string{pdsUploadBase, pdsUploadBase4} {
		raw, err := c.do(ctx, http.MethodPost, base+pdsUploadPath, []byte(xmlBody), "application/xml;charset=utf-8")
		if err == nil && len(raw) > 0 {
			return raw, nil
		}
		if err == nil {
			err = fmt.Errorf("PDS 返回空响应")
		}
		if firstErr == nil {
			firstErr = err
		}
		lastErr = err
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("PDS 上传失败")
	}
	if lastErr != nil && lastErr.Error() != firstErr.Error() {
		return nil, fmt.Errorf("%v；备份域名: %v", firstErr, lastErr)
	}
	return nil, firstErr
}

func isRouteMissingText(s string) bool {
	return strings.Contains(s, "404 Route Not Found") || strings.Contains(s, "404 page not found")
}

// createFile 调 /hcy/file/create，按服务端的报错逐个字段 / 逐个枚举值收敛。
//
// 服务端会按顺序校验：值不合法时报「xx不符合标准」，类型不对时报「xx格式不匹配」。
// 所以两类都要处理：值候选表 + 按点名字段删除。
func (c *Client) createFile(ctx context.Context, base map[string]any, hashFn func(alg string) (string, error)) (map[string]any, []byte, error) {
	body := cloneMap(base)

	// 值候选：按错误文案里的关键词定位是哪个字段
	type candGroup struct {
		field string
		key   string
		vals  []any
		idx   int
	}
	groups := []*candGroup{
		{"fileRenameMode", "同名文件处理模式", []any{"auto_rename", "force_rename", "refuse", "rename", "overwrite"}, 0},
		// 服务端只接受 sha1 / sha256（md5、personal 都会报"算法名不符合标准"）
		// 当前 sha256 全部通过；sha1 会被 00010002 拒绝
		{"contentHashAlgorithm", "hash算法名", []any{"sha256", "SHA256", "sha1", "SHA1"}, 0},
		{"contentType", "内容类型", []any{"application/oct-stream", "application/octet-stream"}, 0},
	}
	// 把候选表的首个值写进 body（body 里已有的作为首选）
	for _, g := range groups {
		if v, ok := body[g.field]; ok {
			found := false
			for i, x := range g.vals {
				if x == v {
					g.idx = i
					found = true
					break
				}
			}
			// body 里的值不在候选表里（比如老版本传的 md5）：直接换成首个候选
			if !found {
				g.idx = 0
				body[g.field] = g.vals[0]
			}
		} else {
			body[g.field] = g.vals[0]
		}
	}

	// applyHash：算法名一变就重算摘要，避免"声明 sha1、给 md5"这种致命不一致
	applyHash := func() error {
		if hashFn == nil {
			return nil
		}
		alg, _ := body["contentHashAlgorithm"].(string)
		if alg == "" {
			return nil
		}
		d, err := hashFn(alg)
		if err != nil {
			return err
		}
		body["contentHash"] = d
		return nil
	}
	if err := applyHash(); err != nil {
		return nil, nil, err
	}
	pending := ""
	size := int64(0)
	if v, ok := body["size"].(int64); ok {
		size = v
	}
	origHash, _ := body["contentHash"].(string)
	partScale := int64(1)
	hashCaseFlipped := false
	// 泛化错误（00010002 请求参数不合法）点不出字段名，就按可疑度依次摘掉可选字段。
	dropQueue := []string{"contentType", "parallelUpload"}
	dropIdx := 0

	var trace []string
	for attempt := 0; attempt < 20; attempt++ {
		out, raw, err := c.PostJSON(ctx, "/hcy/file/create", body)
		if err != nil {
			return nil, raw, err
		}
		if okCode(out) {
			c.mu.Lock()
			if v, ok := body["fileRenameMode"].(string); ok {
				c.renameMode = v
			}
			if v, ok := body["contentHashAlgorithm"].(string); ok {
				c.hashAlg = v
			}
			c.mu.Unlock()
			return out, raw, nil
		}

		code := str(dig(out, "code", "resultCode"))
		msg := str(dig(out, "message", "msg"))
		// 04010319 权益不足：服务端认为这个账号当前没有上传权益。
		// 实际环境中它成片出现时，云端还有大量「create 成功但 complete 失败」
		// 的未完成上传任务在占额度；摘字段重试没有任何作用，直接把话说明白。
		if code == "04010319" {
			return nil, raw, fmt.Errorf("服务端返回 04010319 权益不足（通常是云端残留的未完成上传任务占满额度，稍后自动重试）")
		}
		if pending != "" {
			trace = append(trace, pending+" ⇒ "+msg)
			pending = ""
		}

		// 1) 值候选：文案命中关键词就换下一个值
		handled := false
		for _, g := range groups {
			if !strings.Contains(msg, g.key) {
				continue
			}
			if _, ok := body[g.field]; !ok {
				continue // 字段已被摘掉，别再塞回去
			}
			g.idx++
			if g.idx >= len(g.vals) {
				// 所有候选值都不接受：干脆省略这个字段（服务端大多有默认值）
				delete(body, g.field)
				pending = "去掉 " + g.field
				handled = true
				break
			}
			body[g.field] = g.vals[g.idx]
			pending = fmt.Sprintf("%s=%v", g.field, g.vals[g.idx])
			if g.field == "contentHashAlgorithm" {
				if err := applyHash(); err != nil {
					return nil, nil, err
				}
			}
			handled = true
			break
		}
		if handled {
			continue
		}

		// 2) 服务端说 hash/算法不能为空：把字段补回来，并换下一个算法候选
		if strings.Contains(msg, "不允许为空") || strings.Contains(msg, "不能为空") {
			if strings.Contains(msg, "hash") || strings.Contains(msg, "算法") {
				for _, g := range groups {
					if g.field != "contentHashAlgorithm" {
						continue
					}
					if body["contentHash"] == nil || body["contentHash"] == "" {
						body["contentHash"] = origHash
					}
					g.idx++
					if g.idx >= len(g.vals) {
						return nil, raw, fmt.Errorf("算法名候选全被拒: %s（%s）", msg, clipTrace(trace))
					}
					body[g.field] = g.vals[g.idx]
					pending = fmt.Sprintf("%s=%v", g.field, g.vals[g.idx])
					if err := applyHash(); err != nil {
						return nil, nil, err
					}
					handled = true
					break
				}
			}
			if handled {
				continue
			}
		}

		// 3) hash 值大小写不合口味：翻一次
		if strings.Contains(msg, "内容hash") || strings.Contains(msg, "hash值") {
			if hs, ok := body["contentHash"].(string); ok && !hashCaseFlipped {
				if hs == strings.ToUpper(hs) {
					body["contentHash"] = strings.ToLower(hs)
				} else {
					body["contentHash"] = strings.ToUpper(hs)
				}
				hashCaseFlipped = true
				pending = "contentHash 换大小写"
				continue
			}
		}

		// 4) 分片数量超限：合并分片（片数减半）重来
		if strings.Contains(msg, "分片信息列表数量") {
			if partScale >= 16 {
				return nil, raw, fmt.Errorf("分片数量仍被拒: %s（%s）", msg, clipTrace(trace))
			}
			partScale *= 2
			parts := calcParts(size, burstSize*partScale)
			body["partInfos"] = parts
			pending = fmt.Sprintf("分片改 %d 片", len(parts))
			continue
		}

		// 5) 类型不对：删掉被点名的字段
		field := fieldFromMsg(msg)
		if field != "" && field != "partInfos" {
			pending = "去掉 " + field
			delete(body, field)
			continue
		}

		// 6) 泛化错误（00010002 这类点不出字段的）：按可疑度摘掉下一个可选字段再试
		dropped := false
		for dropIdx < len(dropQueue) {
			f := dropQueue[dropIdx]
			dropIdx++
			if _, ok := body[f]; !ok {
				continue
			}
			delete(body, f)
			pending = "去掉 " + f
			dropped = true
			break
		}
		if dropped {
			continue
		}

		return nil, raw, fmt.Errorf("code=%s %s（%s）body=%s", code, msg, clipTrace(trace), snippetLong(raw))
	}
	return nil, nil, fmt.Errorf("create 协商失败: %s", clipTrace(trace))
}

// fieldFromMsg 从「xxx格式不匹配」里取字段名。
func fieldFromMsg(msg string) string {
	for _, suffix := range []string{"格式不匹配", "格式错误", "类型不匹配", "格式不正确"} {
		if i := strings.Index(msg, suffix); i > 0 {
			f := strings.Trim(strings.TrimSpace(msg[:i]), "：: ")
			if f != "" && f[0] >= 'a' && f[0] <= 'z' {
				return f
			}
		}
	}
	return ""
}

// clipTrace 把协商过程压成一行，避免日志被几十个字段刷满。
func clipTrace(trace []string) string {
	if len(trace) == 0 {
		return "无"
	}
	if len(trace) > 3 {
		trace = append(append([]string{}, trace[:3]...), fmt.Sprintf("…共 %d 步", len(trace)))
	}
	out := strings.Join(trace, "；")
	if len(out) > 400 {
		out = out[:400] + "…"
	}
	return out
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ProbeResult 是一次 create 探测的记录，用于在真机上判断到底是哪组参数能过。
type ProbeResult struct {
	Variant  string         `json:"variant"`
	Alg      string         `json:"alg"`
	Body     map[string]any `json:"body"`
	Code     string         `json:"code"`
	Message  string         `json:"message"`
	FileID   string         `json:"fileId,omitempty"`
	Response string         `json:"response"`
}

// ProbeCreate 用零填充的假摘要调一次 /hcy/file/create，只看参数校验能不能过。
// full=false 用小文件的最少字段；full=true 再带上 contentType/parallelUpload/partInfos。
func (c *Client) ProbeCreate(ctx context.Context, parent, name string, size int64, full bool) ProbeResult {
	_ = c.EnsureRouterHash(ctx)
	return c.ProbeCreateAlg(ctx, parent, name, size, c.preferredHash(), full)
}

// ProbeCreateAlg 与 ProbeCreate 相同，但算法名由调用方指定，用来逐个试服务端认哪个名字。
func (c *Client) ProbeCreateAlg(ctx context.Context, parent, name string, size int64, alg string, full bool) ProbeResult {
	// 摘要长度按算法名猜：sha256→64，sha1→40，其余按 md5 的 32。
	// 服务端对"算法名 + 摘要长度"是配对校验的，长度不对也会报算法名不符。
	n := 32
	if strings.Contains(strings.ToLower(alg), "sha256") {
		n = 64
	} else if strings.Contains(strings.ToLower(alg), "sha1") {
		n = 40
	}
	body := map[string]any{
		"parentFileId":         parent,
		"name":                 name,
		"type":                 "file",
		"size":                 size,
		"fileRenameMode":       "auto_rename",
		"contentHash":          strings.Repeat("0", n),
		"contentHashAlgorithm": alg,
	}
	if full {
		body["contentType"] = "application/oct-stream"
		body["parallelUpload"] = false
		body["partInfos"] = calcPartInfos(size)
	}
	out, raw, err := c.PostJSON(ctx, "/hcy/file/create", body)
	res := ProbeResult{Variant: map[bool]string{true: "full", false: "minimal"}[full], Alg: alg, Body: body, Response: snippetLong(raw)}
	if err != nil {
		res.Message = err.Error()
		return res
	}
	res.Code = str(dig(out, "code", "resultCode"))
	res.Message = str(dig(out, "message", "msg"))
	res.FileID = str(dig(out, "fileId", "id"))
	return res
}
