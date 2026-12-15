package hub

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func newDownloadSignKey() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		// 退化兜底：绝不留空切片
		sum := sha256.Sum256([]byte(fmt.Sprintf("ailoom-%d", time.Now().UnixNano())))
		return sum[:]
	}
	return key
}

func (s *Server) ensureDownloadSignKey() []byte {
	s.addrMu.Lock()
	defer s.addrMu.Unlock()
	if len(s.downloadSignKey) == 0 {
		s.downloadSignKey = newDownloadSignKey()
	}
	return s.downloadSignKey
}

// resolveHubDownloadURL 将相对路径（如 /api/v1/models/download?id=mdl-xxx）补全为节点可拉取的完整 HTTP URL。
func (s *Server) resolveHubDownloadURL(sourceURL, reqHost string, isTLS bool) string {
	sourceURL = strings.TrimSpace(sourceURL)
	if !strings.HasPrefix(sourceURL, "/") {
		return sourceURL
	}
	host := strings.TrimSpace(reqHost)
	if host == "" {
		host = s.HTTPAddr()
	}
	if host == "" {
		return sourceURL
	}
	// 若监听在 0.0.0.0 / [::]，回落为 127.0.0.1:<port> 供同机或测试拉取
	if h, port, err := net.SplitHostPort(host); err == nil && (h == "" || h == "0.0.0.0" || h == "::") {
		host = net.JoinHostPort("127.0.0.1", port)
	}
	scheme := "http"
	if isTLS {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s%s", scheme, host, sourceURL)
}

// signModelDownloadURL 为指向 Hub 自身 /api/v1/models/download 的链接签发短期 HMAC 签名，
// 使只有 mTLS 证书而无管理员 Bearer Token 的 Agent 能够安全拉取上传权重。
func (s *Server) signModelDownloadURL(rawURL string, ttl time.Duration) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	if strings.HasPrefix(rawURL, "/") {
		rawURL = s.resolveHubDownloadURL(rawURL, "", false)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Path != "/api/v1/models/download" {
		return rawURL
	}
	q := u.Query()
	modelID := strings.TrimSpace(q.Get("id"))
	if modelID == "" {
		return rawURL
	}
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	expStr := strconv.FormatInt(time.Now().Add(ttl).Unix(), 10)
	mac := hmac.New(sha256.New, s.ensureDownloadSignKey())
	_, _ = mac.Write([]byte(modelID + ":" + expStr))
	q.Set("exp", expStr)
	q.Set("sig", hex.EncodeToString(mac.Sum(nil)))
	u.RawQuery = q.Encode()
	return u.String()
}

// verifySignedDownload 校验 /api/v1/models/download 请求上的短期 HMAC 签名。
func (s *Server) verifySignedDownload(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.URL.Path != "/api/v1/models/download" {
		return false
	}
	q := r.URL.Query()
	modelID := strings.TrimSpace(q.Get("id"))
	expStr := strings.TrimSpace(q.Get("exp"))
	sigHex := strings.TrimSpace(q.Get("sig"))
	if modelID == "" || expStr == "" || sigHex == "" {
		return false
	}
	expUnix, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > expUnix {
		return false
	}
	gotSig, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.ensureDownloadSignKey())
	_, _ = mac.Write([]byte(modelID + ":" + expStr))
	return hmac.Equal(gotSig, mac.Sum(nil))
}

// validateOutboundURL 校验由 Hub 主动发起探测/通知的出站 HTTP(S) 地址，
// 阻断云主机实例元数据服务（169.254.0.0/16、100.100.100.200、metadata.google.internal 等）SSRF，
// 同时保留本机与内网地址（供自建 vLLM / LM Studio 探活使用）。
func validateOutboundURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid url %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url must start with http:// or https://")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("url host is required")
	}
	switch host {
	case "metadata.google.internal", "metadata", "instance-data":
		return fmt.Errorf("url host %q is blocked by SSRF metadata guard", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedMetadataIP(ip) {
			return fmt.Errorf("url IP %q is blocked by SSRF metadata guard", host)
		}
	}
	return nil
}

func isBlockedMetadataIP(ip net.IP) bool {
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true // 169.254.0.0/16 & fe80::/10 (AWS/GCP/Azure/OpenStack metadata)
	}
	if ip4 := ip.To4(); ip4 != nil {
		// Alibaba Cloud ECS metadata: 100.100.100.200
		if ip4[0] == 100 && ip4[1] == 100 && ip4[2] == 100 && ip4[3] == 200 {
			return true
		}
	}
	return false
}
