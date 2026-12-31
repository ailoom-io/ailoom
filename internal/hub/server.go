package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/hub/web"
	"github.com/ailoom-io/ailoom/internal/logging"
	"github.com/ailoom-io/ailoom/internal/protocol"
	"github.com/ailoom-io/ailoom/pkg/extension"
	"github.com/ailoom-io/ailoom/pkg/security"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

const Version = "0.2.8"

type ctxKeyType int

const ctxKeyAPIKey ctxKeyType = 1

type statusRecorder struct {
	http.ResponseWriter
	status int
	tail   []byte // 仅保留响应末尾最多 8KB，用于提取 OpenAI usage Token 统计而不缓存整段响应
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	const maxTail = 8192
	sr.tail = append(sr.tail, p...)
	if len(sr.tail) > maxTail {
		sr.tail = append([]byte(nil), sr.tail[len(sr.tail)-maxTail:]...)
	}
	return sr.ResponseWriter.Write(p)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// extractUsageTokens 从 OpenAI 非流式 JSON 或流式 SSE 末尾分片中提取 usage.prompt_tokens / completion_tokens / total_tokens。
func extractUsageTokens(tail []byte) (prompt, completion, total int64) {
	if len(tail) == 0 || !strings.Contains(string(tail), `"usage"`) {
		return 0, 0, 0
	}
	type usageEnvelope struct {
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	tryParse := func(raw string) bool {
		var env usageEnvelope
		if err := json.Unmarshal([]byte(raw), &env); err == nil && env.Usage != nil {
			prompt = env.Usage.PromptTokens
			completion = env.Usage.CompletionTokens
			total = env.Usage.TotalTokens
			return prompt > 0 || completion > 0 || total > 0
		}
		return false
	}
	text := string(tail)
	// 先尝试整段 JSON（非流式）
	if tryParse(strings.TrimSpace(text)) {
		return
	}
	// 再逆序扫描 SSE data: 行（流式）
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload != "" && payload != "[DONE]" && tryParse(payload) {
				return
			}
		}
	}
	return 0, 0, 0
}

func isInferencePath(path string) bool {
	switch path {
	case "/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/rerank":
		return true
	default:
		return false
	}
}

func apiKeyFromContext(ctx context.Context) (APIKeyRecord, bool) {
	rec, ok := ctx.Value(ctxKeyAPIKey).(APIKeyRecord)
	return rec, ok
}

func isServiceAllowed(rec APIKeyRecord, model string) bool {
	if len(rec.AllowedServices) == 0 {
		return true
	}
	for _, s := range rec.AllowedServices {
		if s == model {
			return true
		}
	}
	return false
}

type adminSession struct {
	Username  string
	Role      string
	ExpiresAt time.Time
}

type Server struct {
	cfg          *config.HubConfig
	creds        credentials.TransportCredentials
	registry     *Registry
	store        Store
	logger       *logging.Logger
	limiter      *rateLimiter
	loginLimiter *rateLimiter

	alerts         *AlertManager
	metrics        *MetricsCollector
	reqLogs        RequestLogger
	statsLoc       *time.Location
	endpointClient *http.Client

	sessMu        sync.RWMutex
	adminSessions map[string]adminSession

	runCtxMu sync.RWMutex
	runCtx   context.Context

	mux      *http.ServeMux
	adminMux *http.ServeMux
	grpcSrv  *grpc.Server
	httpSrv  *http.Server
	adminSrv *http.Server

	extMu      sync.RWMutex
	webModules []extension.WebModule

	addrMu          sync.RWMutex
	grpcAddr        string
	httpAddr        string
	adminAddr       string
	downloadSignKey []byte
}

func New(cfg *config.HubConfig) (*Server, error) {
	// 程序化构造的配置（测试、内嵌使用）不经过 LoadHubConfig，这里补齐零值默认，
	// 否则部署等待超时会变成「立即超时」，溢出阈值也会失效。
	if cfg.DeploymentTimeoutSec <= 0 {
		cfg.DeploymentTimeoutSec = 300
	}
	if cfg.CircuitBreakerSec <= 0 {
		cfg.CircuitBreakerSec = 60
	}
	statsLoc, err := cfg.EffectiveLocation()
	if err != nil {
		return nil, err
	}
	creds, err := security.NewServerCredentials(cfg.TLS)
	if err != nil {
		return nil, err
	}
	logger, err := logging.New("hub", cfg.LogFile, 500)
	if err != nil {
		return nil, err
	}
	accessLogPath := ""
	if cfg.LogFile != "" {
		accessLogPath = filepath.Join(filepath.Dir(cfg.LogFile), "access.jsonl")
	} else if cfg.StateFile != "" {
		accessLogPath = filepath.Join(filepath.Dir(cfg.StateFile), "access.jsonl")
	}

	var (
		store   Store
		reqLogs RequestLogger
	)
	dbPath := strings.TrimSpace(cfg.DBFile)
	if dbPath == "" && strings.HasSuffix(strings.ToLower(strings.TrimSpace(cfg.StateFile)), ".db") {
		dbPath = strings.TrimSpace(cfg.StateFile)
	}
	switch {
	case dbPath != "":
		sq, err := NewSQLiteStore(dbPath, cfg.StateFile, accessLogPath, cfg.Upstreams)
		if err != nil {
			_ = logger.Close()
			return nil, err
		}
		sq.SetLocation(statsLoc)
		store = sq
		reqLogs = sq
	case strings.TrimSpace(cfg.StateFile) != "":
		st, err := NewStateStore(cfg.StateFile, cfg.Upstreams)
		if err != nil {
			_ = logger.Close()
			return nil, err
		}
		store = st
		rl := NewRequestLogStore(accessLogPath, requestLogMaxEntries)
		rl.SetLocation(statsLoc)
		reqLogs = rl
	default:
		sq, err := NewSQLiteStore(":memory:", "", "", cfg.Upstreams)
		if err != nil {
			_ = logger.Close()
			return nil, err
		}
		sq.SetLocation(statsLoc)
		store = sq
		reqLogs = sq
	}
	if err := seedInitialAdmin(store, cfg, logger); err != nil {
		_ = store.Close()
		_ = logger.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	splitAdmin := strings.TrimSpace(cfg.AdminListenAddr) != ""
	adminMux := mux
	if splitAdmin {
		adminMux = http.NewServeMux()
	}
	registry := NewRegistry()
	alerts := NewAlertManager(store, logger, cfg.AlertWebhookURL)
	s := &Server{
		cfg:             cfg,
		creds:           creds,
		registry:        registry,
		store:           store,
		logger:          logger,
		limiter:         newRateLimiter(),
		loginLimiter:    newRateLimiter(),
		alerts:          alerts,
		metrics:         NewMetricsCollector(registry, store, alerts, logger, cfg.EffectiveLatencySLAMs()),
		reqLogs:         reqLogs,
		statsLoc:        statsLoc,
		endpointClient:  &http.Client{Timeout: 0}, // 流式转发由请求上下文控制超时
		adminSessions:   make(map[string]adminSession),
		mux:             mux,
		adminMux:        adminMux,
		downloadSignKey: newDownloadSignKey(),
	}

	grpcOpts := []grpc.ServerOption{
		grpc.Creds(creds),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
	}
	s.grpcSrv = grpc.NewServer(grpcOpts...)
	ailoomv1.RegisterTunnelServiceServer(s.grpcSrv, &tunnelService{hub: s})
	s.grpcSrv.RegisterService(&certServiceDesc, &certRenewService{hub: s})

	// 数据面路由（推理出口）始终挂在 http_listen_addr 上。
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/v1/models", s.handleOpenAIModels)
	mux.HandleFunc("/v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("/v1/completions", s.handleChatCompletions)
	mux.HandleFunc("/v1/embeddings", s.handleChatCompletions)
	mux.HandleFunc("/v1/rerank", s.handleChatCompletions)
	if splitAdmin {
		// 允许节点通过数据面端口凭短期 HMAC 签名下载已上传模型权重，以及凭一次性接入令牌注册节点，无需暴露整个管理面。
		mux.HandleFunc("/api/v1/models/download", s.handleDownloadModel)
		mux.HandleFunc("/api/v1/nodes/enroll", s.handleNodeEnroll)
	}

	// 控制面路由（Web 管理台、Prometheus /metrics 与 /api/v1/*）：
	// 未配置 admin_listen_addr 时复用同一端口；配置后独立到 admin_listen_addr 实现内外网物理隔离。
	if splitAdmin {
		adminMux.HandleFunc("/healthz", s.handleHealth)
		adminMux.HandleFunc("/v1/models", s.handleOpenAIModels)
		adminMux.HandleFunc("/v1/chat/completions", s.handleChatCompletions)
		adminMux.HandleFunc("/v1/completions", s.handleChatCompletions)
		adminMux.HandleFunc("/v1/embeddings", s.handleChatCompletions)
		adminMux.HandleFunc("/v1/rerank", s.handleChatCompletions)
	}
	adminMux.HandleFunc("/metrics", s.handlePrometheusMetrics)
	adminMux.HandleFunc("/api/v1/status", s.handleStatus)
	adminMux.HandleFunc("/api/v1/extensions", s.handleListExtensions)
	adminMux.HandleFunc("/api/v1/nodes", s.handleListNodes)
	adminMux.HandleFunc("/api/v1/nodes/", s.handleNodeSubroutes)
	s.registerAdminRoutes(adminMux)
	adminMux.Handle("/", http.FileServer(http.FS(web.FS)))

	s.httpSrv = &http.Server{
		Addr:              cfg.HTTPListenAddr,
		Handler:           s.authMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if splitAdmin {
		s.adminSrv = &http.Server{
			Addr:              cfg.AdminListenAddr,
			Handler:           s.authMiddleware(adminMux),
			ReadHeaderTimeout: 10 * time.Second,
		}
	}
	return s, nil
}

// authMiddleware enforces two-tier authentication whenever auth is enabled:
//   - Control plane (/api/* and /metrics): admin session or static root auth.api_keys ONLY
//     (except HMAC-signed GET /api/v1/models/download used by Agents).
//   - Data plane (/v1/*): dynamic sk-ailoom-* API keys, static root auth.api_keys, or admin session.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		isDataPath := strings.HasPrefix(path, "/v1/")
		if isDataPath && s.reqLogs != nil {
			s.serveDataPathWithLog(w, r, next)
			return
		}
		if !s.isAuthEnabled() {
			next.ServeHTTP(w, r)
			return
		}
		if path == "/api/v1/auth/login" || path == "/api/v1/auth/status" || path == "/api/v1/nodes/enroll" {
			next.ServeHTTP(w, r)
			return
		}
		if path == "/api/v1/models/download" && s.verifySignedDownload(r) {
			next.ServeHTTP(w, r)
			return
		}
		isControlPath := strings.HasPrefix(path, "/api/") || path == "/metrics"
		if !isControlPath {
			next.ServeHTTP(w, r)
			return
		}
		token := extractAPIKey(r)
		if !s.isAdminCredential(token) {
			if s.isDynamicAPIKey(token) {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "forbidden: inference API keys cannot access management or metrics endpoints",
				})
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="ailoom-hub"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "unauthorized: admin session or root API key required",
			})
			return
		}
		// 首次登录未修改默认密码前，禁止访问除改密/登出/状态之外的管理面接口。
		if sess, ok := s.lookupAdminSession(token); ok {
			if user, uok := s.store.FindUser(sess.Username); uok && user.MustChangePassword {
				if path != "/api/v1/auth/password" && path != "/api/v1/auth/logout" && path != "/api/v1/auth/status" {
					writeJSON(w, http.StatusForbidden, map[string]any{
						"error":                "password change required on first login",
						"must_change_password": true,
					})
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) serveDataPathWithLog(w http.ResponseWriter, r *http.Request, next http.Handler) {
	started := time.Now()
	path := r.URL.Path
	clientIP := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		clientIP = host
	}
	meta := &requestLogMeta{}
	r = r.WithContext(context.WithValue(r.Context(), ctxKeyRequestLogMeta, meta))
	sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

	callerType := "anonymous"
	callerName := "anonymous"
	callerID := ""
	var dynKey *APIKeyRecord

	recordAndReturn := func() {
		pTok, cTok, tTok := extractUsageTokens(sr.tail)
		if tTok == 0 && pTok+cTok > 0 {
			tTok = pTok + cTok
		}
		if dynKey != nil && isInferencePath(path) {
			s.store.RecordAPIKeyUsage(dynKey.ID, sr.status >= 400, pTok, cTok, tTok)
		}
		hdr := sr.Header()
		target := ""
		if n := hdr.Get("X-AILoom-Node-ID"); n != "" {
			target = "node:" + n
			if inst := hdr.Get("X-AILoom-Instance-ID"); inst != "" {
				target += " (" + inst + ")"
			}
		} else if up := hdr.Get("X-AILoom-Upstream"); up != "" {
			target = "upstream:" + up
		} else if ep := hdr.Get("X-AILoom-Endpoint-ID"); ep != "" {
			target = "endpoint:" + ep
		}
		s.reqLogs.Record(RequestLogEntry{
			Method:           r.Method,
			Path:             path,
			Status:           sr.status,
			LatencyMS:        time.Since(started).Milliseconds(),
			ClientIP:         clientIP,
			CallerType:       callerType,
			CallerName:       callerName,
			CallerID:         callerID,
			Model:            meta.Model,
			Service:          hdr.Get("X-AILoom-Service"),
			Target:           target,
			Stream:           meta.Stream,
			PromptTokens:     pTok,
			CompletionTokens: cTok,
			TotalTokens:      tTok,
			Error:            extractErrorSummary(sr.status, sr.tail),
		})
	}
	defer recordAndReturn()

	token := extractAPIKey(r)
	if sess, ok := s.lookupAdminSession(token); ok {
		callerType = "admin"
		callerName = sess.Username
	} else if rec, ok := s.store.FindAPIKeyByHash(HashAPIKey(token)); ok {
		callerType = "api_key"
		callerName = rec.Name
		callerID = rec.ID
		recCopy := rec
		dynKey = &recCopy
	} else if s.isStaticRootAPIKey(token) {
		callerType = "root_key"
		callerName = "root"
	}

	if s.isAuthEnabled() {
		if !s.isInferenceCredential(token) {
			sr.Header().Set("WWW-Authenticate", `Bearer realm="ailoom-hub"`)
			writeJSON(sr, http.StatusUnauthorized, map[string]string{
				"error": "unauthorized: valid API key or admin session required",
			})
			return
		}
		if sess, ok := s.lookupAdminSession(token); ok {
			if user, uok := s.store.FindUser(sess.Username); uok && user.MustChangePassword {
				writeJSON(sr, http.StatusForbidden, map[string]any{
					"error":                "password change required on first login",
					"must_change_password": true,
				})
				return
			}
		}
		if dynKey != nil {
			if dynKey.QPSLimit > 0 && !s.limiter.Allow(dynKey.ID, dynKey.QPSLimit) {
				sr.Header().Set("Retry-After", "1")
				writeJSON(sr, http.StatusTooManyRequests, map[string]string{
					"error": fmt.Sprintf("rate limit exceeded: %d QPS", dynKey.QPSLimit),
				})
				return
			}
			if isInferencePath(path) && s.reqLogs != nil {
				loc := s.statsLoc
				if loc == nil {
					loc = time.Local
				}
				nowLoc := time.Now().In(loc)
				if dynKey.DailyTokenLimit > 0 {
					dayStart := time.Date(nowLoc.Year(), nowLoc.Month(), nowLoc.Day(), 0, 0, 0, 0, loc).Format(time.RFC3339)
					used := s.reqLogs.KeyTokenUsageSince(dynKey.ID, dayStart)
					if used >= dynKey.DailyTokenLimit {
						writeJSON(sr, http.StatusTooManyRequests, map[string]string{
							"error": fmt.Sprintf("daily token quota exceeded (%d/%d tokens)", used, dynKey.DailyTokenLimit),
						})
						return
					}
				}
				if dynKey.MonthlyTokenLimit > 0 {
					monthStart := time.Date(nowLoc.Year(), nowLoc.Month(), 1, 0, 0, 0, 0, loc).Format(time.RFC3339)
					used := s.reqLogs.KeyTokenUsageSince(dynKey.ID, monthStart)
					if used >= dynKey.MonthlyTokenLimit {
						writeJSON(sr, http.StatusTooManyRequests, map[string]string{
							"error": fmt.Sprintf("monthly token quota exceeded (%d/%d tokens)", used, dynKey.MonthlyTokenLimit),
						})
						return
					}
				}
			}
			r = r.WithContext(context.WithValue(r.Context(), ctxKeyAPIKey, *dynKey))
		}
	}
	next.ServeHTTP(sr, r)
}

func extractAPIKey(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if key := r.Header.Get("X-API-Key"); key != "" {
		return strings.TrimSpace(key)
	}
	return ""
}

func (s *Server) lookupAdminSession(token string) (adminSession, bool) {
	if token == "" {
		return adminSession{}, false
	}
	s.sessMu.RLock()
	sess, ok := s.adminSessions[token]
	s.sessMu.RUnlock()
	if ok {
		if time.Now().Before(sess.ExpiresAt) {
			return sess, true
		}
		return adminSession{}, false
	}
	// 内存未命中时查持久化存储（支持 Hub 重启后免重新登录）
	if rec, found := s.store.FindAdminSession(HashAPIKey(token)); found {
		if exp, err := time.Parse(time.RFC3339, rec.ExpiresAt); err == nil && time.Now().Before(exp) {
			loaded := adminSession{
				Username:  rec.Username,
				Role:      rec.Role,
				ExpiresAt: exp,
			}
			s.sessMu.Lock()
			s.adminSessions[token] = loaded
			s.sessMu.Unlock()
			return loaded, true
		}
	}
	return adminSession{}, false
}

func (s *Server) isStaticRootAPIKey(candidate string) bool {
	if candidate == "" {
		return false
	}
	for _, k := range s.cfg.Auth.APIKeys {
		if k != "" && subtle.ConstantTimeCompare([]byte(candidate), []byte(k)) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) isDynamicAPIKey(candidate string) bool {
	if candidate == "" {
		return false
	}
	_, ok := s.store.FindAPIKeyByHash(HashAPIKey(candidate))
	return ok
}

// isAdminCredential 判断凭证是否具备控制面（管理接口与 /metrics）访问权限。
func (s *Server) isAdminCredential(candidate string) bool {
	if candidate == "" {
		return false
	}
	if s.isStaticRootAPIKey(candidate) {
		return true
	}
	_, ok := s.lookupAdminSession(candidate)
	return ok
}

// isInferenceCredential 判断凭证是否具备数据面（/v1/* 推理网关）访问权限。
func (s *Server) isInferenceCredential(candidate string) bool {
	return s.isAdminCredential(candidate) || s.isDynamicAPIKey(candidate)
}

// seedInitialAdmin 在状态库尚无用户时初始化管理员账号：
// 1. 若配置了 admin_username/admin_password，导入并仅对弱默认密码要求首次改密；
// 2. 否则当开启持久化 state_file 时，自动生成默认 admin / admin123 并强制首次改密。
func seedInitialAdmin(store Store, cfg *config.HubConfig, logger *logging.Logger) error {
	if len(store.ListUsers()) > 0 {
		return nil
	}
	if cfg.Auth.AdminUsername != "" && cfg.Auth.AdminPassword != "" {
		mustChange := isDefaultWeakPassword(cfg.Auth.AdminPassword)
		seeded, err := store.EnsureInitialAdmin(cfg.Auth.AdminUsername, cfg.Auth.AdminPassword, mustChange)
		if err != nil {
			return err
		}
		if seeded && mustChange {
			logger.Warnf("seeded admin account username=%q with default password; password change is required on first login", cfg.Auth.AdminUsername)
		}
		return nil
	}
	if cfg.DBFile != "" || cfg.StateFile != "" {
		seeded, err := store.EnsureInitialAdmin(defaultAdminUsername, defaultAdminPassword, true)
		if err != nil {
			return err
		}
		if seeded {
			logger.Warnf("initialized default admin account username=%q password=%q (must change password on first login)", defaultAdminUsername, defaultAdminPassword)
		}
	}
	return nil
}

// RegisterHTTPRoute mounts a custom backend route on Hub's control-plane HTTP server.
func (s *Server) RegisterHTTPRoute(pattern string, handler http.Handler) {
	s.adminMux.Handle(pattern, handler)
}

// RegisterWebModule mounts a third-party static UI bundle under /ext/<id>/
// and exposes it to the Hub Dashboard navigation bar via /api/v1/extensions.
func (s *Server) RegisterWebModule(mod extension.WebModule) error {
	if mod.ID == "" || mod.Title == "" {
		return fmt.Errorf("web module id and title are required")
	}
	prefix := "/ext/" + mod.ID + "/"
	if mod.EntryPath == "" {
		mod.EntryPath = prefix
	}
	if mod.Assets != nil {
		s.adminMux.Handle(prefix, http.StripPrefix(prefix, http.FileServer(http.FS(mod.Assets))))
	}
	s.extMu.Lock()
	s.webModules = append(s.webModules, mod)
	s.extMu.Unlock()
	return nil
}

// UseExtension registers a third-party HubExtension (backend routes + optional Web UI pages).
func (s *Server) UseExtension(ext extension.HubExtension) error {
	return ext.Register(s)
}

func (s *Server) GRPCAddr() string {
	s.addrMu.RLock()
	defer s.addrMu.RUnlock()
	return s.grpcAddr
}

func (s *Server) HTTPAddr() string {
	s.addrMu.RLock()
	defer s.addrMu.RUnlock()
	return s.httpAddr
}

func (s *Server) AdminAddr() string {
	s.addrMu.RLock()
	defer s.addrMu.RUnlock()
	if s.adminAddr != "" {
		return s.adminAddr
	}
	return s.httpAddr
}

func (s *Server) Run(ctx context.Context) error {
	grpcLis, err := net.Listen("tcp", s.cfg.GRPCListenAddr)
	if err != nil {
		return err
	}
	httpLis, err := net.Listen("tcp", s.cfg.HTTPListenAddr)
	if err != nil {
		_ = grpcLis.Close()
		return err
	}
	var adminLis net.Listener
	if s.adminSrv != nil {
		adminLis, err = net.Listen("tcp", s.cfg.AdminListenAddr)
		if err != nil {
			_ = httpLis.Close()
			_ = grpcLis.Close()
			return err
		}
	}

	s.addrMu.Lock()
	s.grpcAddr = grpcLis.Addr().String()
	s.httpAddr = httpLis.Addr().String()
	if adminLis != nil {
		s.adminAddr = adminLis.Addr().String()
	}
	s.addrMu.Unlock()

	if adminLis != nil {
		s.logger.Infof("starting version=%s grpc_listen=%s http_listen=%s admin_listen=%s security=%s http_auth=%v",
			Version, s.grpcAddr, s.httpAddr, s.adminAddr, s.creds.Info().SecurityProtocol, s.isAuthEnabled())
	} else {
		s.logger.Infof("starting version=%s grpc_listen=%s http_listen=%s security=%s http_auth=%v",
			Version, s.grpcAddr, s.httpAddr, s.creds.Info().SecurityProtocol, s.isAuthEnabled())
	}
	if !s.isAuthEnabled() {
		s.logger.Warnf("auth is disabled; configure auth.api_keys or auth.admin_username/admin_password before exposing publicly")
	}
	defer s.store.Close()
	defer s.logger.Close()

	s.runCtxMu.Lock()
	s.runCtx = ctx
	s.runCtxMu.Unlock()

	// 指标采样、外部端点健康检查与过期会话清理常驻后台，随 Hub 上下文退出。
	go s.metrics.Run(ctx)
	go s.runEndpointHealthLoop(ctx)
	go s.runSessionCleanupLoop(ctx)

	errCh := make(chan error, 3)
	go func() {
		if err := s.grpcSrv.Serve(grpcLis); err != nil {
			errCh <- err
		}
	}()
	go func() {
		if err := s.httpSrv.Serve(httpLis); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	if s.adminSrv != nil && adminLis != nil {
		go func() {
			if err := s.adminSrv.Serve(adminLis); err != nil && err != http.ErrServerClosed {
				errCh <- err
			}
		}()
	}

	select {
	case <-ctx.Done():
		s.logger.Infof("shutting down gracefully")
		s.grpcSrv.GracefulStop()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if s.adminSrv != nil {
			_ = s.adminSrv.Shutdown(shutdownCtx)
		}
		return s.httpSrv.Shutdown(shutdownCtx)
	case err := <-errCh:
		s.grpcSrv.Stop()
		_ = s.httpSrv.Close()
		if s.adminSrv != nil {
			_ = s.adminSrv.Close()
		}
		return err
	}
}

func (s *Server) backgroundCtx() context.Context {
	s.runCtxMu.RLock()
	ctx := s.runCtx
	s.runCtxMu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (s *Server) runSessionCleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pruneExpiredSessions(time.Now())
		}
	}
}

func (s *Server) pruneExpiredSessions(now time.Time) {
	s.sessMu.Lock()
	for tok, sess := range s.adminSessions {
		if !now.Before(sess.ExpiresAt) {
			delete(s.adminSessions, tok)
		}
	}
	s.sessMu.Unlock()
	s.store.PruneExpiredAdminSessions(now)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": Version,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	nodes := s.registry.List()
	totalModels := 0
	totalGPUs := 0
	for _, n := range nodes {
		for _, m := range n.Models {
			if m.Ready() {
				totalModels += len(m.AllModels())
			}
		}
		totalGPUs += len(n.GPUs)
	}
	allUpstreams := s.store.ListAllUpstreams()
	cloudCount := 0
	endpointsTotal := 0
	endpointsOnline := 0
	for _, ep := range allUpstreams {
		if ep.Disabled {
			if ep.Kind != UpstreamKindCloudAPI {
				endpointsTotal++
			}
			continue
		}
		if ep.Kind == UpstreamKindCloudAPI {
			cloudCount++
			if !ep.HealthCheck || ep.Status == "online" {
				totalModels += len(ep.Models)
			}
			continue
		}
		endpointsTotal++
		if ep.Status == "online" {
			endpointsOnline++
			totalModels += len(ep.Models)
		}
	}
	pubHTTP := strings.TrimRight(strings.TrimSpace(s.cfg.PublicHTTPURL), "/")
	pubGRPC := strings.TrimSpace(s.cfg.PublicGRPCAddr)
	displayGRPC := s.GRPCAddr()
	if pubGRPC != "" {
		displayGRPC = pubGRPC
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":                 Version,
		"timezone":                formatLocationLabel(s.statsLoc, time.Now()),
		"security_protocol":       s.creds.Info().SecurityProtocol,
		"http_auth_enabled":       s.isAuthEnabled(),
		"grpc_addr":               displayGRPC,
		"http_addr":               s.HTTPAddr(),
		"public_http_url":         pubHTTP,
		"public_grpc_addr":        pubGRPC,
		"online_nodes":            len(nodes),
		"available_models":        totalModels,
		"registered_models":       len(s.store.ListModels()),
		"deployments_count":       len(s.store.ListDeployments()),
		"upstreams_count":         cloudCount,
		"endpoints_count":         endpointsTotal,
		"endpoints_online":        endpointsOnline,
		"unified_upstreams_count": len(allUpstreams),
		"total_accelerators":      totalGPUs,
	})
}

func (s *Server) handleListExtensions(w http.ResponseWriter, _ *http.Request) {
	s.extMu.RLock()
	mods := make([]extension.WebModule, len(s.webModules))
	copy(mods, s.webModules)
	s.extMu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"extensions": mods,
	})
}

func (s *Server) handleListNodes(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"nodes": s.registry.List(),
	})
}

// handleNodeSubroutes serves POST /api/v1/nodes/{node_id}/actions and GET /api/v1/nodes/{node_id}/logs.
func (s *Server) handleNodeSubroutes(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	nodeID := parts[0]
	if parts[1] == "logs" {
		s.handleNodeLogs(w, r, nodeID)
		return
	}
	if parts[1] == "revoke" {
		s.handleRevokeNode(w, r, nodeID)
		return
	}
	if parts[1] != "actions" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	sess, ok := s.registry.Get(nodeID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "node not online"})
		return
	}

	var req struct {
		Action    string            `json:"action"`
		Params    map[string]string `json:"params"`
		TimeoutMs int32             `json:"timeout_ms"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	if req.Action == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action is required"})
		return
	}
	if req.Action == builtinAgentLogsAction {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "internal log action cannot be invoked directly"})
		return
	}
	if req.TimeoutMs < 0 || req.TimeoutMs > 600000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "timeout_ms must be between 0 and 600000"})
		return
	}

	// Hub 侧前置白名单与参数边界校验，拦截非法动作、未声明参数及超长/控制字符注入。
	nodeInfo := sess.Info()
	var matchedAct *protocol.ActionDescriptor
	for i := range nodeInfo.Actions {
		if nodeInfo.Actions[i].Name == req.Action {
			matchedAct = &nodeInfo.Actions[i]
			break
		}
	}
	if matchedAct == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("action %q is not whitelisted on node %q", req.Action, nodeID),
		})
		return
	}
	allowedParams := make(map[string]struct{}, len(matchedAct.ParamNames))
	for _, p := range matchedAct.ParamNames {
		allowedParams[p] = struct{}{}
	}
	for k, v := range req.Params {
		if _, ok := allowedParams[k]; !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("unknown parameter %q for action %q", k, req.Action),
			})
			return
		}
		if len(v) > 512 || strings.ContainsAny(v, "\x00\r\n") {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("parameter %q contains invalid characters or exceeds 512 bytes", k),
			})
			return
		}
	}

	res, err := sess.InvokeAction(r.Context(), req.Action, req.Params, req.TimeoutMs)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	if res.GetExitCode() == -1 && isActionValidationError(res.GetErrorMessage()) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":         res.GetErrorMessage(),
			"exit_code":     res.GetExitCode(),
			"error_message": res.GetErrorMessage(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"exit_code":     res.GetExitCode(),
		"stdout":        res.GetStdout(),
		"stderr":        res.GetStderr(),
		"error_message": res.GetErrorMessage(),
	})
}

func isActionValidationError(msg string) bool {
	return strings.Contains(msg, "missing required parameter") ||
		strings.Contains(msg, "failed whitelist validation") ||
		strings.Contains(msg, "unknown parameter") ||
		strings.Contains(msg, "not whitelisted") ||
		strings.Contains(msg, "invalid control characters")
}

// handleOpenAIModels returns an OpenAI-compatible /v1/models payload aggregated from
// both online edge nodes and configured third-party upstream API providers.
func (s *Server) handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	type modelEntry struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	models := make([]modelEntry, 0)
	for _, svc := range s.store.ListServices() {
		if !svc.Enabled {
			continue
		}
		models = append(models, modelEntry{
			ID:      svc.Name,
			Object:  "model",
			OwnedBy: "service:" + svc.ID,
		})
	}
	for _, node := range s.registry.List() {
		for _, m := range node.Models {
			if !m.Ready() {
				continue
			}
			// owned_by 指向实例，便于调用方辨别同模型的多实例
			owner := "edge:" + node.NodeID
			if m.InstanceID != "" {
				owner = "instance:" + m.InstanceID
			}
			for _, modelID := range m.AllModels() {
				models = append(models, modelEntry{
					ID:      modelID,
					Object:  "model",
					OwnedBy: owner,
				})
			}
		}
	}
	for _, ep := range s.store.ListAllUpstreams() {
		if ep.Disabled {
			continue
		}
		if ep.Kind == UpstreamKindCloudAPI {
			if ep.HealthCheck && ep.Status != "online" {
				continue
			}
			for _, m := range ep.Models {
				models = append(models, modelEntry{
					ID:      m,
					Object:  "model",
					OwnedBy: "upstream:" + ep.Name,
				})
			}
			continue
		}
		if ep.Status != "online" {
			continue
		}
		for _, m := range ep.Models {
			models = append(models, modelEntry{
				ID:      m,
				Object:  "model",
				OwnedBy: "endpoint:" + ep.Name,
			})
		}
	}
	if rec, ok := apiKeyFromContext(r.Context()); ok && len(rec.AllowedServices) > 0 {
		filtered := make([]modelEntry, 0, len(models))
		for _, entry := range models {
			if isServiceAllowed(rec, entry.ID) {
				filtered = append(filtered, entry)
			}
		}
		models = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   models,
	})
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}
