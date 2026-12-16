package hub

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
)

// Store 抽象 Hub 控制面的持久化存储接口，使业务逻辑与底层存储介质（当前为原子写 JSON，
// 后续可零业务改动切换为嵌入式 SQLite 或 PostgreSQL）彻底解耦。
type Store interface {
	// Users & Admin Auth
	EnsureInitialAdmin(username, password string, mustChange bool) (seeded bool, err error)
	ListUsers() []UserRecord
	FindUser(username string) (UserRecord, bool)
	VerifyUserPassword(username, password string) (UserRecord, bool)
	UpdateUserPassword(username, newPassword string) error
	SaveAdminSession(tokenHash, username, role string, expiresAt time.Time)
	FindAdminSession(tokenHash string) (AdminSessionRecord, bool)
	DeleteAdminSession(tokenHash string)
	PruneExpiredAdminSessions(now time.Time)

	// Dynamic Gateway API Keys
	ListAPIKeys() []APIKeyRecord
	FindAPIKeyByHash(hash string) (APIKeyRecord, bool)
	CreateAPIKey(name string, qps int, allowedServices []string) (APIKeyRecord, string)
	UpdateAPIKeyLimits(id string, dailyTokenLimit, monthlyTokenLimit int64) bool
	RecordAPIKeyUsage(id string, failed bool, promptTokens, completionTokens, totalTokens int64)
	RevokeAPIKey(id string) bool

	// Node Enrollment Tokens & Client Certificates
	ListEnrollmentTokens() []EnrollmentToken
	CreateEnrollmentToken(name, role string, maxUses int, ttl time.Duration) (EnrollmentToken, string)
	ConsumeEnrollmentToken(tokenHash string) (EnrollmentToken, error)
	ValidateEnrollmentToken(tokenHash string) (EnrollmentToken, error)
	RevokeEnrollmentToken(id string) bool
	RecordNodeCert(rec NodeCertRecord)
	IsCertRevoked(serialHex string) bool
	RevokeNodeCerts(nodeID, extraSerialHex string) int
	ListNodeCerts() []NodeCertRecord

	// Model Registry & Deployments
	ListModels() []RegisteredModel
	AddModel(m RegisteredModel) RegisteredModel
	GetModel(id string) (RegisteredModel, bool)
	FindModelByName(nameOrID string) (RegisteredModel, bool)
	DeleteModel(id string) bool
	ListDeployments() []ServiceDeployment
	AddDeployment(d ServiceDeployment) ServiceDeployment
	UpdateDeployment(d ServiceDeployment) bool
	GetDeployment(id string) (ServiceDeployment, bool)
	MutateDeployment(id string, fn func(*ServiceDeployment)) (ServiceDeployment, bool)
	DeleteDeployment(id string) bool

	// Unified External Upstreams (cloud_api + self_hosted) & Unified Services
	ListAllUpstreams() []ExternalEndpoint
	ListEndpoints() []ExternalEndpoint
	ListUpstreams() []config.UpstreamConfig
	GetEndpoint(idOrName string) (ExternalEndpoint, bool)
	SaveEndpoint(ep ExternalEndpoint) ExternalEndpoint
	AddUpstream(u config.UpstreamConfig) error
	UpdateEndpointHealth(id, status string, latencyMS int64, lastErr string, models []string)
	DeleteEndpoint(idOrName string) bool
	DeleteUpstream(nameOrID string) bool
	ListServices() []UnifiedService
	FindServiceByName(name string) (UnifiedService, bool)
	SaveService(svc UnifiedService) UnifiedService
	DeleteService(id string) bool

	// Alerts & Webhook
	GetAlertWebhookURL() string
	SetAlertWebhookURL(rawURL string)
	ListAlerts() []Alert
	SaveAlerts(alerts []Alert)

	Close() error
}

var _ Store = (*StateStore)(nil)

type persistentState struct {
	Users            []UserRecord            `json:"users,omitempty"`
	AdminSessions    []AdminSessionRecord    `json:"admin_sessions,omitempty"`
	Models           []RegisteredModel       `json:"models"`
	Deployments     []ServiceDeployment     `json:"deployments"`
	Services        []UnifiedService        `json:"services,omitempty"`
	APIKeys          []APIKeyRecord          `json:"api_keys"`
	EnrollmentTokens []EnrollmentToken       `json:"enrollment_tokens,omitempty"`
	NodeCerts        []NodeCertRecord        `json:"node_certs,omitempty"`
	LegacyUpstreams  []config.UpstreamConfig `json:"upstreams,omitempty"` // 兼容读取旧版文件，加载后自动合并至 endpoints
	Endpoints       []ExternalEndpoint      `json:"endpoints"`
	Alerts          []Alert                 `json:"alerts"`
	AlertWebhookURL string                  `json:"alert_webhook_url,omitempty"`
}

// StateStore manages lightweight JSON-persisted management plane state with atomic write-and-rename.
type StateStore struct {
	mu            sync.RWMutex
	filePath      string
	state         persistentState
	lastUsageSave time.Time
}

func NewStateStore(filePath string, initialUpstreams []config.UpstreamConfig) (*StateStore, error) {
	st := &StateStore{
		filePath: filePath,
		state: persistentState{
			Users:       []UserRecord{},
			Models:      []RegisteredModel{},
			Deployments: []ServiceDeployment{},
			Services:    []UnifiedService{},
			APIKeys:     []APIKeyRecord{},
			Endpoints:   []ExternalEndpoint{},
			Alerts:      []Alert{},
		},
	}
	migrated := false
	if filePath != "" {
		if raw, err := os.ReadFile(filePath); err == nil {
			var loaded persistentState
			if err := json.Unmarshal(raw, &loaded); err == nil {
				st.state = loaded
			}
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	// 1. 归一化已有的 endpoints 记录（旧版未带 kind 字段的均为 self_hosted 探活端点）。
	for i := range st.state.Endpoints {
		ep := &st.state.Endpoints[i]
		if ep.Protocol == "" {
			ep.Protocol = "openai_http"
		}
		if ep.Kind == "" {
			ep.Kind = UpstreamKindSelfHosted
			ep.HealthCheck = true
		} else if ep.Kind == UpstreamKindCloudAPI && ep.Status == "" {
			ep.Status = "online"
		}
	}

	// 2. 自动迁移旧版 upstreams 表到统一的 endpoints 表（kind=cloud_api）。
	if len(st.state.LegacyUpstreams) > 0 {
		for _, u := range st.state.LegacyUpstreams {
			st.mergeCloudUpstreamLocked(u, now)
		}
		st.state.LegacyUpstreams = nil
		migrated = true
	}

	// 3. 若持久化状态中尚无 cloud_api 上游，导入配置文件中的初始 upstreams。
	hasCloud := false
	for _, ep := range st.state.Endpoints {
		if ep.Kind == UpstreamKindCloudAPI {
			hasCloud = true
			break
		}
	}
	if !hasCloud && len(initialUpstreams) > 0 {
		for _, u := range initialUpstreams {
			st.mergeCloudUpstreamLocked(u, now)
		}
	}

	// 4. 仅保留带哈希的新版动态 API Key。
	valid := make([]APIKeyRecord, 0, len(st.state.APIKeys))
	for _, rec := range st.state.APIKeys {
		if rec.KeyHash != "" {
			valid = append(valid, rec)
		}
	}
	st.state.APIKeys = valid

	if migrated {
		st.saveLocked()
	}
	return st, nil
}

func (s *StateStore) mergeCloudUpstreamLocked(u config.UpstreamConfig, now string) {
	name := strings.TrimSpace(u.Name)
	baseURL := strings.TrimRight(strings.TrimSpace(u.BaseURL), "/")
	if name == "" || baseURL == "" {
		return
	}
	for i := range s.state.Endpoints {
		if s.state.Endpoints[i].Kind == UpstreamKindCloudAPI && s.state.Endpoints[i].Name == name {
			return
		}
	}
	s.state.Endpoints = append(s.state.Endpoints, ExternalEndpoint{
		ID:          "up-" + shortRandID(),
		Name:        name,
		Kind:        UpstreamKindCloudAPI,
		Protocol:    "openai_http",
		BaseURL:     baseURL,
		APIKey:      u.APIKey,
		Models:      append([]string(nil), u.Models...),
		HealthCheck: false,
		Status:      "online",
		CreatedAt:   now,
	})
}

func (s *StateStore) saveLocked() {
	if s.filePath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.filePath), 0755)
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return
	}
	tmpPath := s.filePath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0600); err != nil {
		return
	}
	_ = os.Rename(tmpPath, s.filePath)
}

func (s *StateStore) Close() error { return nil }

func shortRandID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func longRandToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
