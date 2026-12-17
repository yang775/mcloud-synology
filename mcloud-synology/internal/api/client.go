package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 协议常量依据移动云盘开放接口文档与登录响应参数整理。
const (
	hashSalt      = "fetion.com.cn:" // 密码哈希前缀
	loginRespKey  = "qPqDw263XgFgL3u8"
	loginURL      = "https://user-njs.yun.139.com/user/thirdlogin"
	rsaKeyURL     = "https://user-njs.yun.139.com/caiyun/openapi/authentication/key/getRsaPublicKey"
	verifyURL     = "https://user-njs.yun.139.com/user/verfycode" // 滑块取图（沿用接口字段原拼写）
	puzzleAESKey  = "CREATPUZZLE03F9A"                            // 滑块答案的 AES-128-CBC key
	puzzleAESIV   = "E526E1F3F9765444"                            // 同上，固定 IV
	deviceTplTail = "|PC|QkYtMjAyMDAzMTAxNjQ3|%s|| Windows 10 (10.0)|1920X1040|Q2hpbmVzZSAoU2ltcGxpZmllZCk=|||"

	// 个人云接口独立域名（cutoverStatus=1 时使用），可由 routerInfo 覆盖。
	defaultPersonalURL = "https://personal-kd-njs.yun.139.com"
	defaultUserURL     = "https://user-njs.yun.139.com"
)

// Client 封装移动云盘（新平台 /hcy 与老 PDS /richlifeApp 两套接口）的 HTTP 调用。
type Client struct {
	Account      string
	Token        string
	UserDomainID string
	BaseURL      string
	PersonalURL  string
	ClientType   string
	CPID         string
	Version      string
	Channel      string
	DeviceID     string
	// Router 是登录响应里的 routerInfo（modName -> base url），割接后每个模块的域名都从这里取。
	Router map[string]string
	// RouterHash 是 routerInfo 里每个模块的 hashName（上传请求的 contentHashAlgorithm 就取这个值）。
	RouterHash map[string]string

	HTTP *http.Client
	// UpHTTP 专门跑对象存储 PUT：分片动辄几百 MB，60s 的总超时会把大分片直接掐死
	// （真机表现就是 "context deadline exceeded (Client.Timeout exceeded while awaiting headers)"）。
	// 这里不设总超时，靠 ctx 控制单次上传时长。
	UpHTTP *http.Client

	mu sync.Mutex
	// renameMode / hashAlg 记住服务端接受的枚举值，避免每个文件都重试一遍。
	renameMode    string
	hashAlg       string
	routerHashErr string
	// cplIdx 记住 file/complete 哪个请求体被服务端接受，省得每个文件都试一遍。
	cplIdx int
	// 摘要缓存：几十 GB 的备份文件每轮都重算 sha256 太浪费，按「路径+大小+mtime+算法」缓存。
	digMu sync.Mutex
	dig   map[string]string
}

// New 构造一个客户端。
func New(account, token, domainID, baseURL string) *Client {
	if baseURL == "" {
		baseURL = "https://yun.139.com"
	}
	return &Client{
		Account:      account,
		Token:        token,
		UserDomainID: domainID,
		BaseURL:      strings.TrimRight(baseURL, "/"),
		PersonalURL:  defaultPersonalURL,
		ClientType:   "656",
		CPID:         "277",
		Version:      "1.1.2",
		Channel:      "0010112",
		HTTP: &http.Client{
			Timeout: 60 * time.Second,
		},
		UpHTTP: &http.Client{
			Timeout: 0,
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				MaxIdleConns:          16,
				MaxIdleConnsPerHost:   8,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   20 * time.Second,
				ExpectContinueTimeout: 5 * time.Second,
				ResponseHeaderTimeout: 0,
			},
		},
	}
}

// RefreshFrom 更新登录凭据和路由，但保留连接池、文件摘要缓存以及已探明的服务端参数。
// 同步引擎每轮都会调用它：直接换一个新 Client 虽然也能更新令牌，却会让几十 GB
// 文件的 sha256 缓存和 complete 档位记忆全部失效。
// 只在两轮同步之间调用，不要在 worker 正在使用时调用。
func (c *Client) RefreshFrom(n *Client) {
	if c == nil || n == nil || c == n {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	accountChanged := c.Account != n.Account || c.BaseURL != n.BaseURL
	c.Account = n.Account
	c.Token = n.Token
	c.UserDomainID = n.UserDomainID
	c.BaseURL = n.BaseURL
	c.PersonalURL = n.PersonalURL
	c.ClientType = n.ClientType
	c.CPID = n.CPID
	c.Version = n.Version
	c.Channel = n.Channel
	c.DeviceID = n.DeviceID
	c.Router = n.Router
	c.RouterHash = n.RouterHash
	if accountChanged {
		// 这些值是服务端/账号相关的探测结果，换账号后不能沿用。
		c.renameMode = ""
		c.hashAlg = ""
		c.routerHashErr = ""
		c.cplIdx = 0
	}
}

// LoginResult 是登录成功后的关键信息。
type LoginResult struct {
	Account      string
	Token        string
	UserDomainID string
	Router       map[string]string
	RouterHash   map[string]string
	Raw          map[string]any
}

// HashPassword 按接口约定处理口令：SHA1("fetion.com.cn:"+明文) 转大写十六进制。
func HashPassword(pwd string) string {
	sum := sha1.Sum([]byte(hashSalt + pwd))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// LoginError 保留服务端业务错误码，便于上层区分「需要验证码」还是「密码错」。
// 服务端把业务错误码放在 code 字段（如 200059554=需要滑块），描述多在 desc/message/resultMsg。
type LoginError struct {
	Code    string
	Message string

	// 命中「安全登录」时后台会给这两项：
	// ProtectType 1=账号登录保护(200059526)，2=异地登录保护(200059537)；
	// RecordID 出自失败响应 data 解密后的 extInfo.protectRecordId，校验短信码时要回传。
	ProtectType int
	RecordID    string
	Phone       string
}

func (e *LoginError) Error() string {
	if e.Message == "" {
		return "登录失败 code=" + e.Code
	}
	return "登录失败 code=" + e.Code + " " + e.Message
}

// NeedCaptcha 判断该错误是否属于「必须过滑块验证码」的情况。
// 200059504 是 C 端自己会转成 200059554 的那个码，两个都认。
func (e *LoginError) NeedCaptcha() bool {
	return e.Code == "200059504" || e.Code == "200059554"
}

// NeedSMS 判断是否要短信验证码二次校验（账号登录保护 / 异地登录保护）。
func (e *LoginError) NeedSMS() bool {
	return e.Code == "200059526" || e.Code == "200059537"
}

// Login 走 /user/thirdlogin，返回 token。服务端 data 字段是 AES-128-ECB 的十六进制密文。
func Login(ctx context.Context, account, password, clientType, cpid, version string) (*LoginResult, error) {
	return LoginEx(ctx, account, password, "", clientType, cpid, version)
}

// LoginEx 与 Login 相同，但可以带上滑块验证码答案（imageCode，已按接口公式换算成原图坐标）。
func LoginEx(ctx context.Context, account, password, imageCode, clientType, cpid, version string) (*LoginResult, error) {
	if clientType == "" {
		clientType = "656"
	}
	if version == "" {
		version = "1.1.2"
	}
	digest := HashPassword(password)
	body := map[string]any{
		"clienttype": clientType,
		"cpid":       cpid,
		"dycpwd":     digest,
		"extInfo":    map[string]any{"ifOpenAccount": 0},
		"loginMode":  "0",
		"msisdn":     account,
		"pintype":    "9",
		"secinfo":    digest,
		"verType":    "2",
		"version":    version,
	}
	if imageCode != "" {
		// 注意：密码登录用的字段名是 verfycode（短信登录才是 puzzleVerfycode），
		// 且内容是 encryptByAesCBC 的结果，不是明文。
		enc, err := EncryptPuzzleCode(imageCode)
		if err != nil {
			return nil, fmt.Errorf("验证码加密失败: %w", err)
		}
		body["verfycode"] = enc
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginURL, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json;charset=utf-8")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/120 Safari/537.36")

	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var top map[string]any
	if err := json.Unmarshal(payload, &top); err != nil {
		return nil, fmt.Errorf("登录返回无法解析: %s", snippet(payload))
	}
	code := str(top["code"])
	if code != "0000" && code != "200" {
		msg := firstStr(top, "desc", "message", "resultMsg")
		if msg == "" {
			msg = snippet(payload)
		}
		le := &LoginError{Code: code, Message: msg, Phone: account}
		switch code {
		case "200059526":
			le.ProtectType = 1
		case "200059537":
			le.ProtectType = 2
		}
		// 失败响应里也可能带 data（AES-ECB 十六进制），里面有 extInfo.protectRecordId，
		// 后面调 /user/sms/checkSmsCode 必须原样回传。
		if dataStr := str(top["data"]); dataStr != "" {
			if plain, derr := DecryptAESECB(dataStr, loginRespKey); derr == nil {
				var info map[string]any
				if json.Unmarshal(plain, &info) == nil {
					ext, _ := info["extInfo"].(map[string]any)
					le.RecordID = firstStr(ext, "protectRecordId", "recordId", "recordID")
				}
			}
		}
		return nil, le
	}
	cipherHex := str(top["data"])
	plain, err := DecryptAESECB(cipherHex, loginRespKey)
	if err != nil {
		return nil, fmt.Errorf("登录数据解密失败: %w", err)
	}
	var info map[string]any
	if err := json.Unmarshal(plain, &info); err != nil {
		return nil, fmt.Errorf("登录数据解析失败: %s", snippet(plain))
	}
	res := &LoginResult{
		Account:      firstStr(info, "account", "msisdn", "userAccount"),
		Token:        firstStr(info, "authToken", "token", "auth_token"),
		UserDomainID: firstStr(info, "userDomainId", "userDomainID", "domainId"),
		Router:       ParseRouter(info),
		RouterHash:   ParseRouterHash(info),
		Raw:          info,
	}
	if res.Account == "" {
		res.Account = account
	}
	if res.Token == "" {
		return nil, errors.New("登录成功但未取得 authToken，请在配置中手动填写 token")
	}
	return res, nil
}

// ---------- 短信安全登录（账号登录保护 200059526 / 异地登录保护 200059537） ----------

// guid32 生成接口要求的 32 位大写十六进制设备标识：随机 UUID → MD5。
func guid32() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// 极端情况下退化到时间戳，保证仍有 32 位随机串
		copy(b, []byte(fmt.Sprintf("%d", time.Now().UnixNano())))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	u := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	sum := md5.Sum([]byte(u))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// SafeVerifyCodeEncrypt 按接口约定计算验证码签名：MD5(明文) 转大写十六进制。
func SafeVerifyCodeEncrypt(plain string) string {
	sum := md5.Sum([]byte(plain))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// SendSMSLoginCode 请求下发短信验证码，返回本次的 random（提交时要一起参与签名）。
// 接口约定 reqType=9 表示安全登录场景。
func SendSMSLoginCode(ctx context.Context, account, clientType string) (string, error) {
	if clientType == "" {
		clientType = "656"
	}
	random := guid32()
	body, _ := json.Marshal(map[string]any{
		"phoneNumber": account,
		"random":      random,
		"mode":        0,
		"reqType":     9,
		"clientType":  clientType,
	})
	c := New(account, "", "", "")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://user-njs.yun.139.com/user/sms/getSmsCode", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	c.setHeaders(req, "application/json;charset=utf-8")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var top map[string]any
	if err := json.Unmarshal(payload, &top); err != nil {
		return "", fmt.Errorf("取码返回无法解析: %s", snippet(payload))
	}
	if code := str(top["code"]); code != "0000" && code != "200" {
		msg := firstStr(top, "desc", "message", "resultMsg")
		if msg == "" {
			msg = snippet(payload)
		}
		if code == "200050437" {
			msg = "获取验证码太频繁，请稍后再试"
		}
		return random, &LoginError{Code: code, Message: msg}
	}
	return random, nil
}

// CheckSMSLoginCode 提交短信验证码，成功时服务端返回新的 token。
func CheckSMSLoginCode(ctx context.Context, account, random, code, recordID, clientType string) (string, error) {
	if clientType == "" {
		clientType = "656"
	}
	body, _ := json.Marshal(map[string]any{
		"phoneNumber": account,
		"secinfo":     SafeVerifyCodeEncrypt(random + account + code),
		"recordID":    recordID,
		"reqType":     9,
	})
	c := New(account, "", "", "")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://user-njs.yun.139.com/user/sms/checkSmsCode", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	c.setHeaders(req, "application/json;charset=utf-8")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var top map[string]any
	if err := json.Unmarshal(payload, &top); err != nil {
		return "", fmt.Errorf("校验返回无法解析: %s", snippet(payload))
	}
	if code2 := str(top["code"]); code2 != "0000" && code2 != "200" {
		msg := firstStr(top, "desc", "message", "resultMsg")
		if msg == "" {
			msg = snippet(payload)
		}
		return "", &LoginError{Code: code2, Message: msg}
	}
	data, _ := top["data"].(map[string]any)
	return firstStr(data, "token", "authToken"), nil
}

// LoginWithSMS 用短信验证码完成账号密码登录。
// 两条路都试：先用 secinfo（dycpwd 置空）再走一次 thirdlogin，能一次拿到 authToken 与 userDomainId；
// 若该通道不接受，则退回 checkSmsCode 拿到的 token。
func LoginWithSMS(ctx context.Context, account, random, smsCode, recordID, clientType, cpid, version string) (*LoginResult, error) {
	secinfo := SafeVerifyCodeEncrypt(random + account + smsCode)

	if clientType == "" {
		clientType = "656"
	}
	body, _ := json.Marshal(map[string]any{
		"clienttype": clientType,
		"cpid":       cpid,
		"dycpwd":     "",
		"extInfo":    map[string]any{"ifOpenAccount": 0},
		"loginMode":  "0",
		"msisdn":     account,
		"pintype":    "9",
		"secinfo":    secinfo,
		"verType":    "2",
		"version":    version,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, loginURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json;charset=utf-8")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/120 Safari/537.36")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err == nil {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var top map[string]any
		if json.Unmarshal(payload, &top) == nil && (str(top["code"]) == "0000" || str(top["code"]) == "200") {
			if plain, derr := DecryptAESECB(str(top["data"]), loginRespKey); derr == nil {
				var info map[string]any
				if json.Unmarshal(plain, &info) == nil {
					r := &LoginResult{
						Account:      firstStr(info, "account", "msisdn", "userAccount"),
						Token:        firstStr(info, "authToken", "token", "auth_token"),
						UserDomainID: firstStr(info, "userDomainId", "userDomainID", "domainId"),
						Raw:          info,
					}
					if r.Account == "" {
						r.Account = account
					}
					if r.Token != "" {
						return r, nil
					}
				}
			}
		}
	}

	// 退回 /user/sms/checkSmsCode
	token, terr := CheckSMSLoginCode(ctx, account, random, smsCode, recordID, clientType)
	if terr != nil {
		return nil, terr
	}
	if token == "" {
		return nil, errors.New("验证码校验通过，但服务端没有返回登录凭据")
	}
	return &LoginResult{Account: account, Token: token}, nil
}

// VerifyCodeInfo 是 /user/verfycode 返回的滑块素材（图片是 base64 裸串，不带 data: 前缀）。
type VerifyCodeInfo struct {
	Background  string  `json:"background"`  // 背景图
	Puzzle      string  `json:"puzzle"`      // 缺口拼图块
	PuzzleWidth float64 `json:"puzzleWidth"` // 拼图块在原图中的宽度
	PicWidth    float64 `json:"picWidth"`    // 原图总宽度
}

// GetVerifyCode 取滑块验证码素材。接口在登录前调用，不需要 token。
func GetVerifyCode(ctx context.Context, account string) (*VerifyCodeInfo, error) {
	body, _ := json.Marshal(map[string]any{"account": account, "type": 2}) // type=2 表示滑块
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, verifyURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c := New(account, "", "", "")
	c.setHeaders(req, "application/json;charset=utf-8")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var top map[string]any
	if err := json.Unmarshal(payload, &top); err != nil {
		return nil, fmt.Errorf("验证码返回无法解析: %s", snippet(payload))
	}
	code := str(top["code"])
	if code != "0000" && code != "200" {
		return nil, fmt.Errorf("取验证码失败 code=%s %s", code, firstStr(top, "desc", "message", "resultMsg"))
	}
	data, _ := top["data"].(map[string]any)
	info := &VerifyCodeInfo{
		Background:  imageDataURL(firstStr(data, "picture", "backGroundImg")),
		Puzzle:      imageDataURL(firstStr(data, "puzzle", "puzzleImg")),
		PuzzleWidth: num(data["puzzleWidth"]),
		PicWidth:    num(data["picWidth"]),
	}
	if info.Background == "" || info.Puzzle == "" {
		return nil, errors.New("验证码素材为空，可能账号暂不需要验证")
	}
	if info.PuzzleWidth <= 0 {
		info.PuzzleWidth = 40
	}
	if info.PicWidth <= 0 {
		info.PicWidth = 280
	}
	return info, nil
}

// imageDataURL 把裸 base64 图片补成可直接放进 <img src> 的 data URL。
// 背景图实际为 JPEG、拼图块为 PNG，与 picType 字段并不一致，所以按魔数判断。
func imageDataURL(b64 string) string {
	if b64 == "" {
		return ""
	}
	head := b64
	if len(head) > 16 {
		head = head[:16]
	}
	raw, err := base64.StdEncoding.DecodeString(head)
	if err != nil || len(raw) < 4 {
		return "data:image/png;base64," + b64
	}
	if raw[0] == 0xFF && raw[1] == 0xD8 {
		return "data:image/jpeg;base64," + b64
	}
	return "data:image/png;base64," + b64
}

// EncryptPuzzleCode 复刻 encryptByAesCBC：AES-128-CBC/PKCS7，输出 base64(iv ‖ 密文)。
func EncryptPuzzleCode(plain string) (string, error) {
	block, err := aes.NewCipher([]byte(puzzleAESKey))
	if err != nil {
		return "", err
	}
	iv := []byte(puzzleAESIV)
	pad := pkcs7Pad([]byte(plain), aes.BlockSize)
	out := make([]byte, len(iv)+len(pad))
	copy(out, iv)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out[len(iv):], pad)
	return base64.StdEncoding.EncodeToString(out), nil
}

func pkcs7Pad(b []byte, size int) []byte {
	n := size - len(b)%size
	out := make([]byte, len(b)+n)
	copy(out, b)
	for i := len(b); i < len(out); i++ {
		out[i] = byte(n)
	}
	return out
}

// DecryptAESECB 解密 hex 密文（AES/ECB/PKCS7，key 必须 16 字节）。
func DecryptAESECB(hexCipher, key string) ([]byte, error) {
	data, err := hex.DecodeString(strings.TrimSpace(hexCipher))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return nil, err
	}
	if len(data)%aes.BlockSize != 0 {
		return nil, errors.New("密文长度不是分组整数倍")
	}
	out := make([]byte, len(data))
	for i := 0; i < len(data); i += aes.BlockSize {
		block.Decrypt(out[i:i+aes.BlockSize], data[i:i+aes.BlockSize])
	}
	return pkcs7Unpad(out)
}

func pkcs7Unpad(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return b, errors.New("空数据")
	}
	n := int(b[len(b)-1])
	if n == 0 || n > aes.BlockSize || n > len(b) {
		return b, nil // 服务端偶有非标准填充，原样返回
	}
	return b[:len(b)-n], nil
}

// deviceInfo 构造 x-yun-client-info，原样透传给服务端做设备指纹。
func (c *Client) deviceInfo() string {
	return fmt.Sprintf("||%s|%s|PC|QkYtMjAyMDAzMTAxNjQ3|%s|| Windows 10 (10.0)|1920X1040|Q2hpbmVzZSAoU2ltcGxpZmllZCk=|||",
		c.ClientType, c.Version, c.DeviceID)
}

func (c *Client) setHeaders(req *http.Request, contentType string) {
	req.Header.Set("Content-Type", contentType)
	if c.Token != "" {
		basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("pc:"+c.Account+":"+c.Token))
		req.Header.Set("Authorization", basic)
		req.Header.Set("APP_AUTH", basic)
		req.Header.Set("APP_CP", "pc")
		req.Header.Set("CP_VERSION", c.Version)
	}
	info := c.deviceInfo()
	req.Header.Set("x-yun-app-channel", "20003013")
	req.Header.Set("x-yun-client-info", info)
	req.Header.Set("x-DeviceInfo", info)
	req.Header.Set("x-yun-device-id", c.DeviceID)
	if c.UserDomainID != "" {
		req.Header.Set("x-yun-uni", c.UserDomainID)
	}
	req.Header.Set("x-yun-market-source", "000")
	req.Header.Set("x-yun-module-type", "100")
	req.Header.Set("x-yun-op-type", "1")
	req.Header.Set("x-yun-svc-type", "1")
	req.Header.Set("x-yun-api-version", "v1")
	if c.Account != "" {
		req.Header.Set("x-ExpRoute-Code", "routeCode="+c.Account+",type=2")
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/120 Safari/537.36")
}

// hostsFor 决定某个接口先打哪个域名。
// 割接后 /hcy、/mount、/user/disk 这些个人云接口在 personal-kd-njs 上；
// 登录、短信、路由策略等仍在 user-njs 上。返回的顺序里第二个是失败后的回退目标。
func (c *Client) hostsFor(path string) []string {
	user := defaultUserURL
	// 只有把「接口地址」改成非默认值时才采用，避免默认的 yun.139.com（网页站）误伤接口
	if b := strings.TrimRight(c.BaseURL, "/"); b != "" && b != "https://yun.139.com" && !strings.Contains(b, "personal") {
		user = b
	}
	mod := moduleFor(path)
	primary := c.routerBase(mod)
	list := []string{}
	add := func(u string) {
		u = strings.TrimRight(u, "/")
		for _, x := range list {
			if x == u {
				return
			}
		}
		if u != "" {
			list = append(list, u)
		}
	}
	add(primary)
	if mod != "userlogin" && mod != "user" {
		// 老账号的登录态里没有 routerInfo，或 routerInfo 过期：再试一次内置的割接域名
		add(defaultPersonalURL)
	}
	add(user)
	return list
}

// moduleFor 按接口模块前缀判断请求应路由到哪个域名。
func moduleFor(path string) string {
	switch {
	case strings.HasPrefix(path, "/hcy/file/online"):
		return "file-online"
	case strings.HasPrefix(path, "/hcy/family"):
		return "family"
	case strings.HasPrefix(path, "/hcy/mutual"):
		return "shareGroup"
	case strings.HasPrefix(path, "/hcy/group"):
		return "group"
	case strings.HasPrefix(path, "/hcy/"):
		return "personal"
	case strings.HasPrefix(path, "/user/disk"):
		return "user"
	case strings.HasPrefix(path, "/mount/"):
		return "mount"
	case strings.HasPrefix(path, "/album/"):
		return "album"
	case strings.HasPrefix(path, "/m4c/"):
		return "m4c"
	case strings.HasPrefix(path, "/user/"):
		return "userlogin"
	default:
		return "userlogin"
	}
}

// routerBase 取某模块的接口根地址；没有 routerInfo 时退回内置默认值。
func (c *Client) routerBase(mod string) string {
	if mod == "userlogin" {
		return defaultUserURL
	}
	if c.Router != nil {
		if u := strings.TrimRight(c.Router[mod], "/"); u != "" {
			// 有的账号 routerInfo 里的地址带模块名后缀（.../personal），去掉只留根
			if strings.HasSuffix(u, "/"+mod) {
				u = u[:len(u)-len(mod)-1]
			}
			return u
		}
	}
	switch mod {
	case "personal", "family", "album", "mount", "m4c", "group", "shareGroup", "file-online":
		return defaultPersonalURL
	case "user":
		return defaultUserURL
	}
	return defaultUserURL
}

// PostJSON 发 JSON 请求；若某个域名返回的是 HTML（多见于域名选错），自动换另一个域名重试。
func (c *Client) PostJSON(ctx context.Context, path string, in any) (map[string]any, []byte, error) {
	var body []byte
	var err error
	if in != nil {
		body, err = json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
	}
	var firstRaw []byte
	var firstErr error
	for i, host := range c.hostsFor(path) {
		raw, err := c.do(ctx, http.MethodPost, host+path, body, "application/json;charset=utf-8")
		if err != nil {
			// 只有「这个域名根本没有这个路由」才换域名重试；
			// 认证失败这类业务错误直接返回，别让第二个域名的报错把真实原因盖掉。
			if i == 0 {
				firstRaw, firstErr = raw, err
			}
			if isRouteMissing(raw) {
				continue
			}
			return nil, raw, err
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] == '<' {
			// HTML / XML 错误页：换域名再试
			if i == 0 {
				firstRaw, firstErr = raw, fmt.Errorf("接口返回的是 HTML 页面（域名可能不对）: %s", snippet(raw))
			}
			continue
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			if i == 0 {
				firstRaw, firstErr = raw, fmt.Errorf("响应不是 JSON: %s", snippet(raw))
			}
			continue
		}
		return out, raw, nil
	}
	if firstErr == nil {
		firstErr = errors.New("请求失败")
	}
	return nil, firstRaw, firstErr
}

// isRouteMissing 判断响应是不是「该域名没有这个接口」。
func isRouteMissing(raw []byte) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	s := string(raw)
	return strings.Contains(s, "Route Not Found") || strings.Contains(s, "404 page not found")
}

// PostRawJSON 发 JSON 请求但原样返回响应体（用于可能回 XML 的接口）。
func (c *Client) PostRawJSON(ctx context.Context, path string, in any) ([]byte, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, host := range c.hostsFor(path) {
		raw, err := c.do(ctx, http.MethodPost, host+path, body, "application/json;charset=utf-8")
		if err != nil {
			lastErr = err
			continue
		}
		return raw, nil
	}
	if lastErr == nil {
		lastErr = errors.New("请求失败")
	}
	return nil, lastErr
}

// PostXML 向老 PDS 接口发 XML。
func (c *Client) PostXML(ctx context.Context, path, xmlBody string) ([]byte, error) {
	return c.do(ctx, http.MethodPost, c.BaseURL+path, []byte(xmlBody), "application/xml;charset=utf-8")
}

func (c *Client) do(ctx context.Context, method, url string, body []byte, ctype string) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, err
	}
	c.setHeaders(req, ctype)
	if strings.Contains(req.URL.Path, "/user/disk/") {
		c.signAppKey(req)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return raw, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet(raw))
	}
	return raw, nil
}

// Get 直接下载任意 URL（下载直链 / OSE 对象）。
func (c *Client) GetRaw(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	return c.HTTP.Do(req)
}

// ---- 解析小工具 ----

// dig 在嵌套 map/slice 中按 key 深度优先查找第一个非空值。
func dig(v any, keys ...string) any {
	switch t := v.(type) {
	case map[string]any:
		for _, k := range keys {
			if val, ok := t[k]; ok && !isEmpty(val) {
				return val
			}
		}
		for _, val := range t {
			if got := dig(val, keys...); got != nil {
				return got
			}
		}
	case []any:
		for _, item := range t {
			if got := dig(item, keys...); got != nil {
				return got
			}
		}
	}
	return nil
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	case float64:
		return t == 0
	}
	return false
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%v", t)
	case bool:
		return fmt.Sprintf("%v", t)
	}
	return ""
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := str(m[k]); s != "" {
			return s
		}
	}
	return ""
}

func num(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return float64(t)
	case string:
		var f float64
		if _, err := fmt.Sscanf(t, "%g", &f); err == nil {
			return f
		}
	}
	return 0
}

func snippetLong(b []byte) string {
	s := strings.TrimSpace(string(b))
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 700 {
		return s[:700] + "..."
	}
	return s
}

func snippet(b []byte) string {
	s := string(b)
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}

// ParseRouter 从登录响应里提取 routerInfo（割接后每个模块的域名都在这里，不写死）。
func ParseRouter(info map[string]any) map[string]string {
	arr, _ := info["routerInfo"].([]any)
	if len(arr) == 0 {
		// 有些版本叫 routerAddr
		arr, _ = info["routerAddr"].([]any)
	}
	out := map[string]string{}
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name := firstStr(m, "modName", "module", "name")
		url := firstStr(m, "httpsUrl", "httpUrl", "url")
		if name == "" || url == "" {
			continue
		}
		// 地址末尾如果带着模块名，就去掉，只留根
		url = strings.TrimRight(url, "/")
		if strings.HasSuffix(url, "/"+name) {
			url = url[:len(url)-len(name)-1]
		}
		out[name] = url
	}
	return out
}

// EnsureRouterHash 确保手上有一份模块 hashName。
// 模块 hashName 也可从 /route/qryRoutePolicy 的 routePolicyList 获取；
// 旧登录态里没有这份数据，所以第一次上传时补拉一次。
func (c *Client) EnsureRouterHash(ctx context.Context) string {
	c.mu.Lock()
	ok := len(c.RouterHash) > 0
	c.mu.Unlock()
	if ok {
		return ""
	}
	body := map[string]any{
		"userInfo":    map[string]any{"userDomainId": c.UserDomainID},
		"modAddrType": 1,
	}
	// user 模块的基址取 routerInfo[user].httpsUrl，默认 https://user-njs.yun.139.com/user，
	// 所以真实路径是 /user/route/qryRoutePolicy（不是 /route/...）。
	var out map[string]any
	var raw []byte
	var err error
	var bad string
	for _, path := range []string{"/user/route/qryRoutePolicy", "/route/qryRoutePolicy"} {
		out, raw, err = c.PostJSON(ctx, path, body)
		if err == nil && okCode(out) {
			bad = ""
			break
		}
		if err != nil {
			bad = path + ": " + err.Error()
		} else {
			bad = path + ": " + snippet(raw)
		}
	}
	if bad != "" {
		return "qryRoutePolicy: " + bad
	}
	var list []any
	if v, ok := dig(out, "routePolicyList").([]any); ok {
		list = v
	}
	info := map[string]any{"routerInfo": list}
	router := ParseRouter(info)
	hash := ParseRouterHash(info)
	c.mu.Lock()
	if len(router) > 0 {
		c.Router = router
	}
	if len(hash) > 0 {
		c.RouterHash = hash
	}
	c.mu.Unlock()
	if len(hash) == 0 {
		return "routePolicyList 里没有 hashName: " + snippet(raw)
	}
	return ""
}

// ParseRouterHash 取 routerInfo 里每个模块的 hashName。
// 上传时 contentHashAlgorithm 取 routerInfo[modName].hashName，
// 不是固定常量，所以这里必须跟着账号的真实配置走。
func ParseRouterHash(info map[string]any) map[string]string {
	arr, _ := info["routerInfo"].([]any)
	if len(arr) == 0 {
		arr, _ = info["routerAddr"].([]any)
	}
	out := map[string]string{}
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name := strings.ToLower(firstStr(m, "modName", "module", "name"))
		hn := firstStr(m, "hashName", "hash")
		if name == "" || hn == "" {
			continue
		}
		out[name] = hn
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// 应用签名凭据（服务端按这套规则校验 x-yun-app-key）
const (
	appKeyPair = "1967764451616755712|1967764455861391360"
	appSecret  = "7fd8071cabc748a9"
)

// signAppKey 生成 x-yun-app-key / x-yun-rand / x-yun-tid / x-yun-neauth 四件套。
// 规则：把 x-yun-app-key=..&x-yun-rand=..&x-yun-tid=.. 整体转大写，
// 用 appSecret 做 AES/CBC/PKCS7，IV 取 rand 的后 16 位，结果 base64。
func (c *Client) signAppKey(req *http.Request) {
	randStr := "123456" + strconv.FormatInt(time.Now().UnixMilli(), 10)
	tid := strconv.FormatInt(time.Now().UnixMilli(), 10) + "-" + guid32()
	plain := strings.ToUpper("x-yun-app-key=" + appKeyPair + "&x-yun-rand=" + randStr + "&x-yun-tid=" + tid)
	iv := randStr
	if len(iv) > 16 {
		iv = iv[len(iv)-16:]
	}
	for len(iv) < 16 {
		iv = "0" + iv
	}
	block, err := aes.NewCipher([]byte(appSecret))
	if err != nil {
		return
	}
	padded := pkcs7Pad([]byte(plain), block.BlockSize())
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(iv)).CryptBlocks(out, padded)
	req.Header.Set("x-yun-app-key", appKeyPair)
	req.Header.Set("x-yun-rand", randStr)
	req.Header.Set("x-yun-tid", tid)
	req.Header.Set("x-yun-neauth", base64.StdEncoding.EncodeToString(out))
}
