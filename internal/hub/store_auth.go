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

// APIKeyRecord 只保存 Key 的哈希与展示片段，明文 secret 只在创建响应里出现一次。
type APIKeyRecord struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	KeyHash          string   `json:"key_hash,omitempty"` // sha256(secret) 的 hex，列表接口不返回
	KeyPrefix        string   `json:"key_prefix"`         // 例如 sk-ailoom-abcd，供 UI 识别
	KeyLast4         string   `json:"key_last4"`
	QPSLimit         int      `json:"qps_limit"`
	AllowedServices  []string `json:"allowed_services,omitempty"` // 空 = 允许访问全部服务/模型
	RequestCount     int64    `json:"request_count,omitempty"`
	ErrorCount       int64    `json:"error_count,omitempty"`
	PromptTokens     int64    `json:"prompt_tokens,omitempty"`
	CompletionTokens int64    `json:"completion_tokens,omitempty"`
	TotalTokens      int64    `json:"total_tokens,omitempty"`
	LastUsedAt       string   `json:"last_used_at,omitempty"`
	Active           bool     `json:"active"`
	CreatedAt        string   `json:"created_at"`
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
