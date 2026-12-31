package hub

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ailoom-io/ailoom/pkg/security"
)

var validEnrollNodeIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func (s *Server) handleEnrollmentTokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list := s.store.ListEnrollmentTokens()
		for i := range list {
			list[i].TokenHash = ""
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tokens":    list,
			"grpc_port": s.effectiveGRPCPort(),
			"tls_mode":  s.effectiveTLSMode(),
		})
	case http.MethodPost:
		var req struct {
			Name       string `json:"name"`
			Role       string `json:"role"`
			MaxUses    *int   `json:"max_uses"`
			TTLMinutes int    `json:"ttl_minutes"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		maxUses := 1
		if req.MaxUses != nil {
			maxUses = *req.MaxUses
		}
		if maxUses < 0 {
			maxUses = 1
		}
		ttlMin := req.TTLMinutes
		if ttlMin <= 0 {
			ttlMin = 30
		}
		if ttlMin > 60*24*30 {
			ttlMin = 60 * 24 * 30
		}
		rec, secret := s.store.CreateEnrollmentToken(req.Name, req.Role, maxUses, time.Duration(ttlMin)*time.Minute)
		rec.TokenHash = ""
		s.logger.Infof("created enrollment token id=%s name=%s role=%s max_uses=%d expires=%s", rec.ID, rec.Name, rec.Role, rec.MaxUses, rec.ExpiresAt)

		hubURL := strings.TrimRight(strings.TrimSpace(s.cfg.PublicHTTPURL), "/")
		if hubURL == "" {
			scheme := "http"
			if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
				scheme = "https"
			}
			hubURL = fmt.Sprintf("%s://%s", scheme, r.Host)
		}
		joinCmd := fmt.Sprintf("./ailoom-agent join --hub %s --token %s", hubURL, secret)
		if pubGRPC := strings.TrimSpace(s.cfg.PublicGRPCAddr); pubGRPC != "" {
			joinCmd += " --grpc " + pubGRPC
		}
		joinCmd += " --run"

		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, map[string]any{
			"token":        secret,
			"record":       rec,
			"join_command": joinCmd,
			"grpc_port":    s.effectiveGRPCPort(),
			"tls_mode":     s.effectiveTLSMode(),
		})
	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" || !s.store.RevokeEnrollmentToken(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "enrollment token not found"})
			return
		}
		s.logger.Infof("revoked enrollment token id=%s", id)
		writeJSON(w, http.StatusOK, map[string]string{"revoked": id})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleNodeEnroll accepts an enrollment token + Agent-generated CSR, verifies the token,
// and returns a Hub-CA-signed mTLS client certificate (or insecure mode metadata).
func (s *Server) handleNodeEnroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	clientIP := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		clientIP = host
	}
	if !s.loginLimiter.AllowRate("enroll:"+clientIP, 10, 10.0/60.0) {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many enrollment attempts, please retry later"})
		return
	}

	var req struct {
		Token  string `json:"token"`
		NodeID string `json:"node_id"`
		CSRPEM string `json:"csr_pem"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<18)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	req.NodeID = strings.TrimSpace(req.NodeID)
	if req.Token == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "enrollment token is required"})
		return
	}
	if !validEnrollNodeIDRe.MatchString(req.NodeID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid node_id (must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,63})"})
		return
	}

	tlsMode := s.effectiveTLSMode()
	var caBundle *security.CertBundle
	if tlsMode != security.ModeInsecure {
		if strings.TrimSpace(req.CSRPEM) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "csr_pem is required when Hub TLS is enabled"})
			return
		}
		var err error
		caBundle, err = s.loadHubCABundle()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": fmt.Sprintf("hub CA signing unavailable: %v", err),
			})
			return
		}
	}

	tokenHash := HashAPIKey(req.Token)
	// 先只读校验令牌，签发 CSR 成功后再真正扣减使用次数，避免格式错误的 CSR 浪费一次性令牌。
	if _, err := s.store.ValidateEnrollmentToken(tokenHash); err != nil {
		s.logger.Warnf("node enrollment rejected node=%q from %s: %v", req.NodeID, clientIP, err)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}

	var (
		signedCertPEM []byte
		certRec       *NodeCertRecord
	)
	if caBundle != nil {
		certPEM, signErr := security.SignClientCSR(caBundle, []byte(req.CSRPEM), req.NodeID, 365*24*time.Hour)
		if signErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "CSR signing failed: " + signErr.Error()})
			return
		}
		signedCertPEM = certPEM
		if blk, _ := pem.Decode(certPEM); blk != nil {
			if parsed, perr := x509.ParseCertificate(blk.Bytes); perr == nil {
				certRec = &NodeCertRecord{
					SerialHex: strings.ToLower(parsed.SerialNumber.Text(16)),
					NodeID:    req.NodeID,
					NotAfter:  parsed.NotAfter.UTC().Format(time.RFC3339),
					Revoked:   false,
					CreatedAt: time.Now().UTC().Format(time.RFC3339),
				}
			}
		}
	}

	tok, err := s.store.ConsumeEnrollmentToken(tokenHash)
	if err != nil {
		s.logger.Warnf("node enrollment rejected node=%q from %s: %v", req.NodeID, clientIP, err)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	if certRec != nil {
		s.store.RecordNodeCert(*certRec)
	}

	resp := map[string]any{
		"node_id":     req.NodeID,
		"role":        tok.Role,
		"grpc_port":   s.effectiveGRPCPort(),
		"grpc_addr":   strings.TrimSpace(s.cfg.PublicGRPCAddr),
		"tls_mode":    tlsMode,
		"server_name": s.detectHubServerName(),
	}
	if caBundle != nil {
		resp["ca_cert_pem"] = string(caBundle.CertPEM)
		resp["client_cert_pem"] = string(signedCertPEM)
	}

	s.logger.Infof("enrolled compute node=%s role=%s token_id=%s from %s (tls=%s)", req.NodeID, tok.Role, tok.ID, clientIP, tlsMode)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

// handleRevokeNode revokes all client certificates belonging to nodeID and immediately terminates
// any live gRPC streams for that node.
func (s *Server) handleRevokeNode(w http.ResponseWriter, r *http.Request, nodeID string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	var liveSerial string
	disconnected := false
	if sess, ok := s.registry.Get(nodeID); ok {
		liveSerial = sess.CertSerial()
		sess.Kick()
		disconnected = true
	}
	revokedCount := s.store.RevokeNodeCerts(nodeID, liveSerial)
	s.logger.Warnf("revoked node=%s certs_revoked=%d disconnected=%v", nodeID, revokedCount, disconnected)
	writeJSON(w, http.StatusOK, map[string]any{
		"revoked_node":  nodeID,
		"certs_revoked": revokedCount,
		"disconnected":  disconnected,
	})
}

func (s *Server) effectiveTLSMode() string {
	m := strings.TrimSpace(s.cfg.TLS.Mode)
	if m == "" {
		return security.ModeTLS
	}
	return m
}

func (s *Server) effectiveGRPCPort() int {
	addr := s.GRPCAddr()
	if addr == "" {
		addr = s.cfg.GRPCListenAddr
	}
	if _, portStr, err := net.SplitHostPort(addr); err == nil {
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
			return p
		}
	}
	return 9443
}

func (s *Server) loadHubCABundle() (*security.CertBundle, error) {
	caCertPath := strings.TrimSpace(s.cfg.TLS.CACertFile)
	if caCertPath == "" {
		return nil, fmt.Errorf("tls.ca_cert_file is not configured")
	}
	caCertPEM, err := os.ReadFile(caCertPath)
	if err != nil {
		return nil, fmt.Errorf("read ca_cert_file %q: %w", caCertPath, err)
	}
	candidates := []string{}
	if k := strings.TrimSpace(s.cfg.TLS.CAKeyFile); k != "" {
		candidates = append(candidates, k)
	}
	if strings.HasSuffix(caCertPath, ".crt") {
		candidates = append(candidates, strings.TrimSuffix(caCertPath, ".crt")+".key")
	}
	candidates = append(candidates, filepath.Join(filepath.Dir(caCertPath), "ca.key"))

	var caKeyPEM []byte
	for _, p := range candidates {
		if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
			caKeyPEM = raw
			break
		}
	}
	if len(caKeyPEM) == 0 {
		return nil, fmt.Errorf("CA private key not found (configure tls.ca_key_file or place ca.key next to %s)", caCertPath)
	}
	return &security.CertBundle{CertPEM: caCertPEM, KeyPEM: caKeyPEM}, nil
}

func (s *Server) detectHubServerName() string {
	if sn := strings.TrimSpace(s.cfg.TLS.ServerName); sn != "" {
		return sn
	}
	if certPath := strings.TrimSpace(s.cfg.TLS.CertFile); certPath != "" {
		if raw, err := os.ReadFile(certPath); err == nil {
			if blk, _ := pem.Decode(raw); blk != nil {
				if cert, err := x509.ParseCertificate(blk.Bytes); err == nil {
					if len(cert.DNSNames) > 0 && cert.DNSNames[0] != "" {
						return cert.DNSNames[0]
					}
					if cert.Subject.CommonName != "" {
						return cert.Subject.CommonName
					}
				}
			}
		}
	}
	return "localhost"
}
