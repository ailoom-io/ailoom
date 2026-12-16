package hub

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

const (
	defaultAdminUsername = "admin"
	defaultAdminPassword = "admin123"
	passwordPBKDF2Iter   = 210000
	passwordSaltBytes    = 16
	passwordHashBytes    = 32
)

// UserRecord 表示一个管理面账号（数组结构，预留多用户与角色扩展能力）。
// 密码只存随机盐 + PBKDF2-SHA256 哈希，绝不明文落盘。
type UserRecord struct {
	ID                 string `json:"id"`
	Username           string `json:"username"`
	Role               string `json:"role"` // admin | viewer（当前默认 admin）
	PasswordSalt       string `json:"password_salt"`
	PasswordHash       string `json:"password_hash"`
	MustChangePassword bool   `json:"must_change_password"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
}

// AdminSessionRecord 持久化管理员登录会话（仅保存 token 的 SHA-256 哈希，Hub 重启后免重新登录）。
type AdminSessionRecord struct {
	TokenHash string `json:"token_hash"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	ExpiresAt string `json:"expires_at"`
}

// APIKeyRecord 只保存 Key 的哈希与展示片段，明文 secret 只在创建响应里出现一次。
type APIKeyRecord struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	KeyHash          string   `json:"key_hash,omitempty"` // sha256(secret) 的 hex，列表接口不返回
	KeyPrefix        string   `json:"key_prefix"`         // 例如 sk-ailoom-abcd，供 UI 识别
	KeyLast4         string   `json:"key_last4"`
	QPSLimit          int      `json:"qps_limit"`
	DailyTokenLimit   int64    `json:"daily_token_limit,omitempty"`   // 0 = 不限
	MonthlyTokenLimit int64    `json:"monthly_token_limit,omitempty"` // 0 = 不限
	AllowedServices   []string `json:"allowed_services,omitempty"`    // 空 = 允许访问全部服务/模型
	RequestCount      int64    `json:"request_count,omitempty"`
	ErrorCount        int64    `json:"error_count,omitempty"`
	PromptTokens      int64    `json:"prompt_tokens,omitempty"`
	CompletionTokens  int64    `json:"completion_tokens,omitempty"`
	TotalTokens       int64    `json:"total_tokens,omitempty"`
	DailyTokens       int64    `json:"daily_tokens,omitempty"`   // 仅 GET /api/v1/keys 动态填充，不落盘
	MonthlyTokens     int64    `json:"monthly_tokens,omitempty"` // 仅 GET /api/v1/keys 动态填充，不落盘
	LastUsedAt        string   `json:"last_used_at,omitempty"`
	Active            bool     `json:"active"`
	CreatedAt         string   `json:"created_at"`
}

// EnrollmentToken 表示节点一键接入（ailoom-agent join）的短期注册令牌。
// 明文令牌仅在创建时展示一次，持久化仅保存 SHA-256 哈希。
type EnrollmentToken struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	TokenHash   string `json:"token_hash,omitempty"`
	TokenPrefix string `json:"token_prefix"`
	Role        string `json:"role"`      // edge | cloud
	MaxUses     int    `json:"max_uses"`  // 1 = 一次性，0 = 有效期内不限次数
	UsedCount   int    `json:"used_count"`
	ExpiresAt   string `json:"expires_at"`
	CreatedAt   string `json:"created_at"`
	LastUsedAt  string `json:"last_used_at,omitempty"`
	Revoked     bool   `json:"revoked,omitempty"`
}

// NodeCertRecord 记录由 Hub 签发或被吊销的节点 mTLS 客户端证书序列号。
type NodeCertRecord struct {
	SerialHex string `json:"serial_hex"`
	NodeID    string `json:"node_id"`
	NotAfter  string `json:"not_after,omitempty"`
	Revoked   bool   `json:"revoked"`
	RevokedAt string `json:"revoked_at,omitempty"`
	CreatedAt string `json:"created_at"`
}

func cloneAPIKey(rec APIKeyRecord) APIKeyRecord {
	if len(rec.AllowedServices) > 0 {
		rec.AllowedServices = append([]string(nil), rec.AllowedServices...)
	}
	return rec
}

func (s *StateStore) ListAPIKeys() []APIKeyRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]APIKeyRecord, len(s.state.APIKeys))
	for i, rec := range s.state.APIKeys {
		out[i] = cloneAPIKey(rec)
	}
	return out
}

// HashAPIKey 返回 Key 的 sha256 hex，用于持久化与查表，避免落盘明文。
func HashAPIKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// FindAPIKeyByHash 按哈希查找有效 Key（鉴权与限流共用），比较使用常量时间。
func (s *StateStore) FindAPIKeyByHash(hash string) (APIKeyRecord, bool) {
	if hash == "" {
		return APIKeyRecord{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, rec := range s.state.APIKeys {
		if rec.Active && subtle.ConstantTimeCompare([]byte(rec.KeyHash), []byte(hash)) == 1 {
			return cloneAPIKey(rec), true
		}
	}
	return APIKeyRecord{}, false
}

// CreateAPIKey 生成新 Key 并返回记录与明文；明文只应在本次响应里返回给调用方。
func (s *StateStore) CreateAPIKey(name string, qps int, allowedServices []string) (APIKeyRecord, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if qps <= 0 {
		qps = 60
	}
	cleanScope := make([]string, 0, len(allowedServices))
	seen := make(map[string]struct{}, len(allowedServices))
	for _, svc := range allowedServices {
		svc = strings.TrimSpace(svc)
		if svc == "" {
			continue
		}
		if _, dup := seen[svc]; dup {
			continue
		}
		seen[svc] = struct{}{}
		cleanScope = append(cleanScope, svc)
	}
	secret := "sk-ailoom-" + longRandToken()
	prefixLen := len("sk-ailoom-") + 4
	if len(secret) < prefixLen+4 {
		prefixLen = len(secret) / 2
	}
	rec := APIKeyRecord{
		ID:              "key-" + shortRandID(),
		Name:            name,
		KeyHash:         HashAPIKey(secret),
		KeyPrefix:       secret[:prefixLen],
		KeyLast4:        secret[len(secret)-4:],
		QPSLimit:        qps,
		AllowedServices: cleanScope,
		Active:          true,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	}
	s.state.APIKeys = append(s.state.APIKeys, rec)
	s.saveLocked()
	return cloneAPIKey(rec), secret
}

// RecordAPIKeyUsage 累加单次推理调用统计与 Token 消耗，并做 10s 节流落盘以兼顾持久化与高 QPS 性能。
func (s *StateStore) RecordAPIKeyUsage(id string, failed bool, promptTokens, completionTokens, totalTokens int64) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.APIKeys {
		if s.state.APIKeys[i].ID != id {
			continue
		}
		s.state.APIKeys[i].RequestCount++
		if failed {
			s.state.APIKeys[i].ErrorCount++
		}
		if promptTokens > 0 {
			s.state.APIKeys[i].PromptTokens += promptTokens
		}
		if completionTokens > 0 {
			s.state.APIKeys[i].CompletionTokens += completionTokens
		}
		if totalTokens > 0 {
			s.state.APIKeys[i].TotalTokens += totalTokens
		} else if promptTokens+completionTokens > 0 {
			s.state.APIKeys[i].TotalTokens += promptTokens + completionTokens
		}
		now := time.Now().UTC()
		s.state.APIKeys[i].LastUsedAt = now.Format(time.RFC3339)
		if now.Sub(s.lastUsageSave) >= 10*time.Second {
			s.lastUsageSave = now
			s.saveLocked()
		}
		return
	}
}

func (s *StateStore) UpdateAPIKeyLimits(id string, dailyTokenLimit, monthlyTokenLimit int64) bool {
	if dailyTokenLimit < 0 {
		dailyTokenLimit = 0
	}
	if monthlyTokenLimit < 0 {
		monthlyTokenLimit = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.APIKeys {
		if s.state.APIKeys[i].ID == id {
			s.state.APIKeys[i].DailyTokenLimit = dailyTokenLimit
			s.state.APIKeys[i].MonthlyTokenLimit = monthlyTokenLimit
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *StateStore) RevokeAPIKey(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.APIKeys {
		if s.state.APIKeys[i].ID == id {
			s.state.APIKeys = append(s.state.APIKeys[:i], s.state.APIKeys[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *StateStore) ListEnrollmentTokens() []EnrollmentToken {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]EnrollmentToken, len(s.state.EnrollmentTokens))
	copy(out, s.state.EnrollmentTokens)
	return out
}

func (s *StateStore) CreateEnrollmentToken(name, role string, maxUses int, ttl time.Duration) (EnrollmentToken, string) {
	if strings.TrimSpace(name) == "" {
		name = "node-join"
	}
	role = normalizeNodeRole(role)
	if maxUses < 0 {
		maxUses = 1
	}
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	secret := "enr-" + longRandToken()
	now := time.Now().UTC()
	rec := EnrollmentToken{
		ID:          "enr-" + shortRandID(),
		Name:        strings.TrimSpace(name),
		TokenHash:   HashAPIKey(secret),
		TokenPrefix: secret[:10],
		Role:        role,
		MaxUses:     maxUses,
		UsedCount:   0,
		ExpiresAt:   now.Add(ttl).Format(time.RFC3339),
		CreatedAt:   now.Format(time.RFC3339),
	}
	s.mu.Lock()
	s.state.EnrollmentTokens = append(s.state.EnrollmentTokens, rec)
	s.saveLocked()
	s.mu.Unlock()
	return rec, secret
}

func (s *StateStore) ValidateEnrollmentToken(tokenHash string) (EnrollmentToken, error) {
	if tokenHash == "" {
		return EnrollmentToken{}, fmt.Errorf("enrollment token required")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now().UTC()
	for _, tok := range s.state.EnrollmentTokens {
		if subtle.ConstantTimeCompare([]byte(tok.TokenHash), []byte(tokenHash)) != 1 {
			continue
		}
		if tok.Revoked {
			return EnrollmentToken{}, fmt.Errorf("enrollment token has been revoked")
		}
		if exp, err := time.Parse(time.RFC3339, tok.ExpiresAt); err == nil && now.After(exp) {
			return EnrollmentToken{}, fmt.Errorf("enrollment token has expired")
		}
		if tok.MaxUses > 0 && tok.UsedCount >= tok.MaxUses {
			return EnrollmentToken{}, fmt.Errorf("enrollment token usage limit reached")
		}
		return tok, nil
	}
	return EnrollmentToken{}, fmt.Errorf("invalid enrollment token")
}

func (s *StateStore) ConsumeEnrollmentToken(tokenHash string) (EnrollmentToken, error) {
	if tokenHash == "" {
		return EnrollmentToken{}, fmt.Errorf("enrollment token required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	for i := range s.state.EnrollmentTokens {
		tok := &s.state.EnrollmentTokens[i]
		if subtle.ConstantTimeCompare([]byte(tok.TokenHash), []byte(tokenHash)) != 1 {
			continue
		}
		if tok.Revoked {
			return EnrollmentToken{}, fmt.Errorf("enrollment token has been revoked")
		}
		if exp, err := time.Parse(time.RFC3339, tok.ExpiresAt); err == nil && now.After(exp) {
			return EnrollmentToken{}, fmt.Errorf("enrollment token has expired")
		}
		if tok.MaxUses > 0 && tok.UsedCount >= tok.MaxUses {
			return EnrollmentToken{}, fmt.Errorf("enrollment token usage limit reached")
		}
		tok.UsedCount++
		tok.LastUsedAt = now.Format(time.RFC3339)
		s.saveLocked()
		return *tok, nil
	}
	return EnrollmentToken{}, fmt.Errorf("invalid enrollment token")
}

func (s *StateStore) RevokeEnrollmentToken(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.EnrollmentTokens {
		if s.state.EnrollmentTokens[i].ID == id {
			s.state.EnrollmentTokens = append(s.state.EnrollmentTokens[:i], s.state.EnrollmentTokens[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *StateStore) RecordNodeCert(rec NodeCertRecord) {
	rec.SerialHex = strings.ToLower(strings.TrimSpace(rec.SerialHex))
	if rec.SerialHex == "" {
		return
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.NodeCerts {
		if s.state.NodeCerts[i].SerialHex == rec.SerialHex {
			s.state.NodeCerts[i] = rec
			s.saveLocked()
			return
		}
	}
	s.state.NodeCerts = append(s.state.NodeCerts, rec)
	s.saveLocked()
}

func (s *StateStore) IsCertRevoked(serialHex string) bool {
	serialHex = strings.ToLower(strings.TrimSpace(serialHex))
	if serialHex == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.state.NodeCerts {
		if c.SerialHex == serialHex && c.Revoked {
			return true
		}
	}
	return false
}

func (s *StateStore) RevokeNodeCerts(nodeID, extraSerialHex string) int {
	now := time.Now().UTC().Format(time.RFC3339)
	extraSerialHex = strings.ToLower(strings.TrimSpace(extraSerialHex))
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	foundExtra := false
	for i := range s.state.NodeCerts {
		c := &s.state.NodeCerts[i]
		if (nodeID != "" && c.NodeID == nodeID) || (extraSerialHex != "" && c.SerialHex == extraSerialHex) {
			if c.SerialHex == extraSerialHex {
				foundExtra = true
			}
			if !c.Revoked {
				c.Revoked = true
				c.RevokedAt = now
				count++
			}
		}
	}
	if extraSerialHex != "" && !foundExtra {
		s.state.NodeCerts = append(s.state.NodeCerts, NodeCertRecord{
			SerialHex: extraSerialHex,
			NodeID:    nodeID,
			Revoked:   true,
			RevokedAt: now,
			CreatedAt: now,
		})
		count++
	}
	if count > 0 {
		s.saveLocked()
	}
	return count
}

func (s *StateStore) ListNodeCerts() []NodeCertRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]NodeCertRecord, len(s.state.NodeCerts))
	copy(out, s.state.NodeCerts)
	return out
}

func normalizeNodeRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "cloud":
		return "cloud"
	default:
		return "edge"
	}
}

// isDefaultWeakPassword 判断密码是否为需要强制修改的默认/占位弱密码。
func isDefaultWeakPassword(pw string) bool {
	switch strings.ToLower(strings.TrimSpace(pw)) {
	case defaultAdminPassword, "admin", "123456", "12345678", "password", "change-me-strong-password":
		return true
	default:
		return false
	}
}

func hashPassword(password string) (saltHex, hashHex string, err error) {
	salt := make([]byte, passwordSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, passwordPBKDF2Iter, passwordHashBytes)
	if err != nil {
		return "", "", err
	}
	return hex.EncodeToString(salt), hex.EncodeToString(dk), nil
}

func verifyPasswordHash(password, saltHex, hashHex string) bool {
	salt, err := hex.DecodeString(saltHex)
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(hashHex)
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, passwordPBKDF2Iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// EnsureInitialAdmin 在尚未持久化任何用户时写入初始管理员账号。
// 若已有用户记录则不做任何覆盖，确保已修改的密码永久生效。
func (s *StateStore) EnsureInitialAdmin(username, password string, mustChange bool) (seeded bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.state.Users) > 0 {
		return false, nil
	}
	saltHex, hashHex, err := hashPassword(password)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	s.state.Users = append(s.state.Users, UserRecord{
		ID:                 "usr-" + shortRandID(),
		Username:           username,
		Role:               "admin",
		PasswordSalt:       saltHex,
		PasswordHash:       hashHex,
		MustChangePassword: mustChange,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	s.saveLocked()
	return true, nil
}

func (s *StateStore) ListUsers() []UserRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]UserRecord, len(s.state.Users))
	copy(out, s.state.Users)
	return out
}

func (s *StateStore) FindUser(username string) (UserRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.state.Users {
		if subtle.ConstantTimeCompare([]byte(u.Username), []byte(username)) == 1 {
			return u, true
		}
	}
	return UserRecord{}, false
}

func (s *StateStore) VerifyUserPassword(username, password string) (UserRecord, bool) {
	u, ok := s.FindUser(username)
	if !ok {
		return UserRecord{}, false
	}
	if !verifyPasswordHash(password, u.PasswordSalt, u.PasswordHash) {
		return UserRecord{}, false
	}
	return u, true
}

func (s *StateStore) UpdateUserPassword(username, newPassword string) error {
	saltHex, hashHex, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Users {
		if subtle.ConstantTimeCompare([]byte(s.state.Users[i].Username), []byte(username)) == 1 {
			s.state.Users[i].PasswordSalt = saltHex
			s.state.Users[i].PasswordHash = hashHex
			s.state.Users[i].MustChangePassword = false
			s.state.Users[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			s.saveLocked()
			return nil
		}
	}
	return fmt.Errorf("user %q not found", username)
}

func (s *StateStore) SaveAdminSession(tokenHash, username, role string, expiresAt time.Time) {
	if tokenHash == "" {
		return
	}
	rec := AdminSessionRecord{
		TokenHash: tokenHash,
		Username:  username,
		Role:      role,
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.AdminSessions {
		if s.state.AdminSessions[i].TokenHash == tokenHash {
			s.state.AdminSessions[i] = rec
			s.saveLocked()
			return
		}
	}
	s.state.AdminSessions = append(s.state.AdminSessions, rec)
	s.saveLocked()
}

func (s *StateStore) FindAdminSession(tokenHash string) (AdminSessionRecord, bool) {
	if tokenHash == "" {
		return AdminSessionRecord{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now().UTC()
	for _, rec := range s.state.AdminSessions {
		if subtle.ConstantTimeCompare([]byte(rec.TokenHash), []byte(tokenHash)) != 1 {
			continue
		}
		if exp, err := time.Parse(time.RFC3339, rec.ExpiresAt); err == nil && now.Before(exp) {
			return rec, true
		}
		return AdminSessionRecord{}, false
	}
	return AdminSessionRecord{}, false
}

func (s *StateStore) DeleteAdminSession(tokenHash string) {
	if tokenHash == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.AdminSessions {
		if s.state.AdminSessions[i].TokenHash == tokenHash {
			s.state.AdminSessions = append(s.state.AdminSessions[:i], s.state.AdminSessions[i+1:]...)
			s.saveLocked()
			return
		}
	}
}

func (s *StateStore) PruneExpiredAdminSessions(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.state.AdminSessions[:0]
	changed := false
	for _, rec := range s.state.AdminSessions {
		if exp, err := time.Parse(time.RFC3339, rec.ExpiresAt); err == nil && now.UTC().Before(exp) {
			kept = append(kept, rec)
		} else {
			changed = true
		}
	}
	if changed {
		s.state.AdminSessions = kept
		s.saveLocked()
	}
}
