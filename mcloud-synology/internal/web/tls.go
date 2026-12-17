package web

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mcloudsnc/internal/config"
)

// tlsDir 返回证书目录（和 config.json 同级）。
func (s *Server) tlsDir() string {
	return filepath.Join(filepath.Dir(s.cfg.Path()), "tls")
}

func (s *Server) certPath() string {
	c := s.cfg.Snapshot()
	if c.TLSCert != "" {
		return c.TLSCert
	}
	return filepath.Join(s.tlsDir(), "cert.pem")
}

func (s *Server) keyPath() string {
	c := s.cfg.Snapshot()
	if c.TLSKey != "" {
		return c.TLSKey
	}
	return filepath.Join(s.tlsDir(), "key.pem")
}

// StartTLSIfConfigured 在进程启动时把已配置的证书挂上。
func (s *Server) StartTLSIfConfigured() {
	c := s.cfg.Snapshot()
	if !c.TLSEnabled {
		return
	}
	if _, err := os.Stat(s.certPath()); err != nil {
		return
	}
	if err := s.applyTLS(c.TLSListen, s.certPath(), s.keyPath()); err != nil {
		s.log.Printf("https 监听失败(%s): %v", c.TLSListen, err)
		return
	}
	s.log.Printf("https 监听已启动: %s", c.TLSListen)
}

// applyTLS 重启 TLS 监听（换证书或改端口都走这里）。
func (s *Server) applyTLS(listen, certFile, keyFile string) error {
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return fmt.Errorf("证书或私钥无效: %w", err)
	}
	if listen == "" {
		listen = "0.0.0.0:8443"
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("端口 %s 无法监听: %w", listen, err)
	}

	s.tlsMu.Lock()
	if s.tlsSrv != nil {
		go s.tlsSrv.Close()
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
	}
	s.tlsSrv = srv
	s.tlsMu.Unlock()

	go func() {
		if err := srv.ServeTLS(ln, "", ""); err != nil && err != http.ErrServerClosed {
			s.log.Printf("https 监听结束: %v", err)
		}
	}()
	return nil
}

// handleTLSInfo 返回证书与监听状态。
func (s *Server) handleTLSInfo(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Snapshot()
	out := map[string]any{
		"enabled":  c.TLSEnabled,
		"listen":   c.TLSListen,
		"certPath": s.certPath(),
		"keyPath":  s.keyPath(),
	}
	s.tlsMu.Lock()
	out["running"] = s.tlsSrv != nil
	s.tlsMu.Unlock()

	if raw, err := os.ReadFile(s.certPath()); err == nil {
		if blk, _ := pem.Decode(raw); blk != nil {
			if crt, err := x509.ParseCertificate(blk.Bytes); err == nil {
				out["subject"] = crt.Subject.CommonName
				out["issuer"] = crt.Issuer.CommonName
				out["notBefore"] = crt.NotBefore.Unix()
				out["notAfter"] = crt.NotAfter.Unix()
				out["selfSigned"] = crt.Subject.String() == crt.Issuer.String()
				out["dnsNames"] = crt.DNSNames
				var ips []string
				for _, ip := range crt.IPAddresses {
					ips = append(ips, ip.String())
				}
				out["ips"] = ips
			}
		}
	}
	writeJSON(w, out)
}

type tlsReq struct {
	Listen string `json:"listen"`
	Host   string `json:"host"`
	Cert   string `json:"cert"`
	Key    string `json:"key"`
}

// handleTLSSelfSigned 生成自签证书并立即生效。
func (s *Server) handleTLSSelfSigned(w http.ResponseWriter, r *http.Request) {
	var req tlsReq
	if err := jsonBody(r, &req); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	host := strings.TrimSpace(req.Host)
	if host == "" {
		host, _ = os.Hostname()
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		host = "synology"
	}
	dir := s.tlsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeErr(w, 500, "无法创建证书目录: "+err.Error())
		return
	}
	certPEM, keyPEM, err := makeSelfSigned(host)
	if err != nil {
		writeErr(w, 500, "生成证书失败: "+err.Error())
		return
	}
	cp := filepath.Join(dir, "cert.pem")
	kp := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cp, certPEM, 0o644); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := os.WriteFile(kp, keyPEM, 0o600); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	listen := req.Listen
	if listen == "" {
		listen = s.cfg.Snapshot().TLSListen
	}
	if err := s.applyTLS(listen, cp, kp); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.cfg.Update(func(c *config.Config) {
		c.TLSEnabled = true
		c.TLSListen = listen
		c.TLSCert = cp
		c.TLSKey = kp
	})
	if err := s.cfg.Save(); err != nil {
		s.log.Printf("保存 TLS 配置失败: %v", err)
	}
	writeJSON(w, map[string]any{"ok": true, "listen": listen, "host": host})
}

// handleTLSUpload 接收用户自己的证书链与私钥。
func (s *Server) handleTLSUpload(w http.ResponseWriter, r *http.Request) {
	var req tlsReq
	if err := jsonBody(r, &req); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	if !strings.Contains(req.Cert, "BEGIN CERTIFICATE") || !strings.Contains(req.Key, "PRIVATE KEY") {
		writeErr(w, 400, "请粘贴 PEM 格式的证书与私钥")
		return
	}
	dir := s.tlsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	cp := filepath.Join(dir, "cert.pem")
	kp := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cp, []byte(req.Cert), 0o644); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := os.WriteFile(kp, []byte(req.Key), 0o600); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	listen := req.Listen
	if listen == "" {
		listen = s.cfg.Snapshot().TLSListen
	}
	if err := s.applyTLS(listen, cp, kp); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.cfg.Update(func(c *config.Config) {
		c.TLSEnabled = true
		c.TLSListen = listen
		c.TLSCert = cp
		c.TLSKey = kp
	})
	if err := s.cfg.Save(); err != nil {
		s.log.Printf("保存 TLS 配置失败: %v", err)
	}
	writeJSON(w, map[string]any{"ok": true, "listen": listen})
}

// handleTLSCert 下载当前证书（自签时方便导入系统信任区）。
func (s *Server) handleTLSCert(w http.ResponseWriter, r *http.Request) {
	raw, err := os.ReadFile(s.certPath())
	if err != nil {
		writeErr(w, 404, "还没有证书")
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="mcloud-sync-cert.pem"`)
	w.Write(raw)
}

// handleTLSOff 关闭 https 监听。
func (s *Server) handleTLSOff(w http.ResponseWriter, r *http.Request) {
	s.tlsMu.Lock()
	if s.tlsSrv != nil {
		go s.tlsSrv.Close()
		s.tlsSrv = nil
	}
	s.tlsMu.Unlock()
	s.cfg.Update(func(c *config.Config) { c.TLSEnabled = false })
	if err := s.cfg.Save(); err != nil {
		s.log.Printf("保存 TLS 配置失败: %v", err)
	}
	writeJSON(w, map[string]any{"ok": true})
}

// makeSelfSigned 生成 10 年有效期的自签证书，覆盖主机名、本机 IP 与回环地址。
func makeSelfSigned(host string) (certPEM, keyPEM []byte, err error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}
	tpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: host, Organization: []string{"mcloud-sync"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{host, "localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	if host != "localhost" && net.ParseIP(host) == nil {
		tpl.DNSNames = append(tpl.DNSNames, host+".local")
	}
	if ip := net.ParseIP(host); ip != nil {
		tpl.IPAddresses = append(tpl.IPAddresses, ip)
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
				if v4 := ipnet.IP.To4(); v4 != nil {
					tpl.IPAddresses = append(tpl.IPAddresses, v4)
				}
			}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, &tpl, &tpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})
	return certPEM, keyPEM, nil
}
