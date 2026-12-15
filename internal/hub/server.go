package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/hub/web"
	"github.com/ailoom-io/ailoom/internal/logging"
	"github.com/ailoom-io/ailoom/pkg/extension"
	"github.com/ailoom-io/ailoom/pkg/security"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

const Version = "0.1.0"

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
	upstreams    *upstreamRouter
	store        *StateStore
	logger       *logging.Logger
	limiter      *rateLimiter
	loginLimiter *rateLimiter

	alerts         *AlertManager
	metrics        *MetricsCollector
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

	addrMu    sync.RWMutex
	grpcAddr  string
	httpAddr  string
	adminAddr string
}

func New(cfg *config.HubConfig) (*Server, error) {
	// 程序化构造的配置（测试、内嵌使用）不经过 LoadHubConfig，这里补齐零值默认，
	// 否则部署等待超时会变成「立即超时」，溢出阈值也会失效。
	if cfg.DeploymentTimeoutSec <= 0 {
		cfg.DeploymentTimeoutSec = 90
	}
	if cfg.CircuitBreakerSec <= 0 {
		cfg.CircuitBreakerSec = 60
	}
	creds, err := security.NewServerCredentials(cfg.TLS)
	if err != nil {
		return nil, err
	}
	logger, err := logging.New("hub", cfg.LogFile, 500)
	if err != nil {
		return nil, err
	}
	store, err := NewStateStore(cfg.StateFile, cfg.Upstreams)
	if err != nil {
		_ = logger.Close()
		return nil, err
	}
	if err := seedInitialAdmin(store, cfg, logger); err != nil {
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
		cfg:            cfg,
		creds:          creds,
		registry:       registry,
		upstreams:      newUpstreamRouter(store.ListUpstreams()),
		store:          store,
		logger:         logger,
		limiter:        newRateLimiter(),
		loginLimiter:   newRateLimiter(),
		alerts:         alerts,
		metrics:        NewMetricsCollector(registry, store, alerts, logger),
		endpointClient: &http.Client{Timeout: 0}, // 流式转发由请求上下文控制超时
		adminSessions:  make(map[string]adminSession),
		mux:            mux,
		adminMux:       adminMux,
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

	// 数据面路由（推理出口）始终挂在 http_listen_addr 上。
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/v1/models", s.handleOpenAIModels)
	mux.HandleFunc("/v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("/v1/completions", s.handleChatCompletions)
	mux.HandleFunc("/v1/embeddings", s.handleChatCompletions)
	mux.HandleFunc("/v1/rerank", s.handleChatCompletions)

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

// authMiddleware enforces Bearer / X-API-Key / Admin session authentication on
// /api/* and /v1/* whenever auth is configured.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthEnabled() {
			next.ServeHTTP(w, r)
			return
		}
		path := r.URL.Path
		if path == "/api/v1/auth/login" || path == "/api/v1/auth/status" {
			next.ServeHTTP(w, r)
			return
		}
		protected := strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/v1/")
		if !protected {
			next.ServeHTTP(w, r)
			return
		}
		token := extractAPIKey(r)
		if !s.isValidCredential(token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ailoom-hub"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized: valid API key or admin session required"})
			return
		}
		// 首次登录未修改默认密码前，禁止访问除改密/登出/状态之外的管理面与推理接口。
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
		// 仅对通过管理面签发的 Key 生效 QPS 限制、服务作用域注入与调用统计；配置文件内置 Key 与管理员会话不限流。
		// 桶 key 用记录 ID 而不是明文 secret，避免内存长期持有密钥。
		if rec, ok := s.store.FindAPIKeyByHash(HashAPIKey(token)); ok {
			if rec.QPSLimit > 0 && !s.limiter.Allow(rec.ID, rec.QPSLimit) {
				w.Header().Set("Retry-After", "1")
				writeJSON(w, http.StatusTooManyRequests, map[string]string{
					"error": fmt.Sprintf("rate limit exceeded: %d QPS", rec.QPSLimit),
				})
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), ctxKeyAPIKey, rec))
			if isInferencePath(path) {
				sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
				next.ServeHTTP(sr, r)
				pTok, cTok, tTok := extractUsageTokens(sr.tail)
				s.store.RecordAPIKeyUsage(rec.ID, sr.status >= 400, pTok, cTok, tTok)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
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
	if !ok || !time.Now().Before(sess.ExpiresAt) {
		return adminSession{}, false
	}
	return sess, true
}

func (s *Server) isValidCredential(candidate string) bool {
	if candidate == "" {
		return false
	}
	for _, k := range s.cfg.Auth.APIKeys {
		if k != "" && subtle.ConstantTimeCompare([]byte(candidate), []byte(k)) == 1 {
			return true
		}
	}
	// 动态签发的 Key 只存哈希，按 sha256 查表。
	if _, ok := s.store.FindAPIKeyByHash(HashAPIKey(candidate)); ok {
		return true
	}
	if _, ok := s.lookupAdminSession(candidate); ok {
		return true
	}
	return false
}

// seedInitialAdmin 在状态库尚无用户时初始化管理员账号：
// 1. 若配置了 admin_username/admin_password，导入并仅对弱默认密码要求首次改密；
// 2. 否则当开启持久化 state_file 时，自动生成默认 admin / admin123 并强制首次改密。
func seedInitialAdmin(store *StateStore, cfg *config.HubConfig, logger *logging.Logger) error {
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
	if cfg.StateFile != "" {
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
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": Version,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	nodes := s.registry.List()
	totalModels := s.upstreams.ModelCount()
	totalGPUs := 0
	for _, n := range nodes {
		for _, m := range n.Models {
			totalModels += len(m.AllModels())
		}
		totalGPUs += len(n.GPUs)
	}
	endpoints := s.store.ListEndpoints()
	endpointsOnline := 0
	for _, ep := range endpoints {
		if ep.Status == "online" {
			endpointsOnline++
			totalModels += len(ep.Models)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":            Version,
		"security_protocol":  s.creds.Info().SecurityProtocol,
		"http_auth_enabled":  s.isAuthEnabled(),
		"grpc_addr":          s.GRPCAddr(),
		"http_addr":          s.HTTPAddr(),
		"online_nodes":       len(nodes),
		"available_models":   totalModels,
		"registered_models":  len(s.store.ListModels()),
		"deployments_count":  len(s.store.ListDeployments()),
		"upstreams_count":    len(s.upstreams.List()),
		"endpoints_count":    len(endpoints),
		"endpoints_online":   endpointsOnline,
		"total_accelerators": totalGPUs,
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

	res, err := sess.InvokeAction(r.Context(), req.Action, req.Params, req.TimeoutMs)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"exit_code":     res.GetExitCode(),
		"stdout":        res.GetStdout(),
		"stderr":        res.GetStderr(),
		"error_message": res.GetErrorMessage(),
	})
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
	for _, up := range s.upstreams.List() {
		for _, m := range up.Models {
			models = append(models, modelEntry{
				ID:      m,
				Object:  "model",
				OwnedBy: "upstream:" + up.Name,
			})
		}
	}
	for _, ep := range s.store.ListEndpoints() {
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

// handleChatCompletions routes OpenAI-compatible chat completion requests to a
// configured third-party upstream or to the best available edge node, retrying
// the next candidate when a node fails before any response bytes are written.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return
	}

	var envelope struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &envelope)

	// 若该 API Key 绑定了允许访问的 Services 白名单，越权调用直接拒绝。
	if rec, ok := apiKeyFromContext(r.Context()); ok && !isServiceAllowed(rec, envelope.Model) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("API key %q is not authorized for service/model %q", rec.Name, envelope.Model),
		})
		return
	}

	// 1) 强制指定外部端点（运维排障用，优先于其它策略）。
	if endpointID := r.Header.Get("X-AILoom-Endpoint-ID"); endpointID != "" {
		ep, ok := s.store.GetEndpoint(endpointID)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("external endpoint %q not found", endpointID)})
			return
		}
		if ep.Status == "offline" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": fmt.Sprintf("external endpoint %q is offline", ep.Name)})
			return
		}
		if err := s.forwardEndpoint(w, r, ep, envelope.Model, body); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("external endpoint %q failed: %v", ep.Name, err)})
		}
		return
	}

	// 1.5) 统一对外服务层（逻辑模型路由）：按统一名称路由并改写 model，支持跨来源权重分流与兜底。
	targetNode := r.Header.Get("X-AILoom-Node-ID")
	if targetNode == "" && envelope.Model != "" {
		if svc, ok := s.store.FindServiceByName(envelope.Model); ok && svc.Enabled {
			s.forwardUnifiedService(w, r, svc, body)
			return
		}
	}

	// 2) 第三方 API 上游命中优先于节点路由（保持既有行为）。
	if targetNode == "" {
		if upCfg, ok := s.upstreams.Match(envelope.Model); ok {
			s.upstreams.Forward(w, r, upCfg, body)
			return
		}
	}

	// 3) 节点候选；4) 节点为空时回退到「无 Agent 的外部端点」。
	var candidates []Candidate
	if targetNode != "" {
		if sess, ok := s.registry.Get(targetNode); ok && sess.HasInferenceStream() {
			candidates = []Candidate{{NodeID: targetNode, Session: sess}}
		}
	} else {
		candidates = s.registry.FindCandidates(envelope.Model, s.routeOptions(envelope.Model))
	}
	if len(candidates) == 0 {
		if s.forwardToEndpointCandidates(w, r, envelope.Model, body) {
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no online inference node or external endpoint available"})
		return
	}

	fwdHeaders := map[string]string{
		"Content-Type": r.Header.Get("Content-Type"),
		"Accept":       r.Header.Get("Accept"),
	}
	breaker := time.Duration(s.cfg.CircuitBreakerSec) * time.Second
	var lastErr string

candidateLoop:
	for _, cand := range candidates {
		sess := cand.Session
		nodeID := cand.NodeID
		if !sess.HasInferenceStream() {
			continue
		}
		metricTarget := "node:" + nodeID

		attemptStart := time.Now()
		reqID, respCh, err := sess.StartInference(&ailoomv1.InferenceStart{
			ModelId:      envelope.Model,
			InstanceId:   cand.InstanceID,
			EndpointPath: r.URL.Path,
			Headers:      fwdHeaders,
			InitialBody:  body,
		})
		if err != nil {
			lastErr = fmt.Sprintf("node %s instance %s: %v", nodeID, instanceLabel(cand.InstanceID), err)
			s.registry.MarkModelFailure(nodeID, cand.InstanceID, envelope.Model, breaker)
			s.metrics.RecordLatency(envelope.Model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
			continue
		}
		s.logger.Infof("routing model=%s → node=%s instance=%s active=%d",
			envelope.Model, nodeID, instanceLabel(cand.InstanceID), sess.ActiveInferences())

		flusher, _ := w.(http.Flusher)
		headerWritten := false

		for {
			select {
			case <-r.Context().Done():
				sess.CancelInference(reqID, "client disconnected")
				return
			case frame, open := <-respCh:
				if !open {
					if !headerWritten {
						lastErr = fmt.Sprintf("node %s instance %s disconnected", nodeID, instanceLabel(cand.InstanceID))
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, envelope.Model, breaker)
						s.metrics.RecordLatency(envelope.Model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
						continue candidateLoop
					}
					s.metrics.RecordLatency(envelope.Model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
					return
				}
				switch p := frame.GetPayload().(type) {
				case *ailoomv1.InferenceAgentFrame_Header:
					code := int(p.Header.GetStatusCode())
					if code <= 0 {
						code = http.StatusOK
					}
					if !headerWritten && code >= 500 {
						sess.CancelInference(reqID, fmt.Sprintf("backend returned HTTP %d", code))
						lastErr = fmt.Sprintf("node %s instance %s returned HTTP %d", nodeID, instanceLabel(cand.InstanceID), code)
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, envelope.Model, breaker)
						s.metrics.RecordLatency(envelope.Model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
						continue candidateLoop
					}
					for k, v := range p.Header.GetHeaders() {
						w.Header().Set(k, v)
					}
					w.Header().Set("X-AILoom-Node-ID", nodeID)
					if cand.InstanceID != "" {
						w.Header().Set("X-AILoom-Instance-ID", cand.InstanceID)
					}
					w.WriteHeader(code)
					headerWritten = true
					if flusher != nil {
						flusher.Flush()
					}
				case *ailoomv1.InferenceAgentFrame_OutputChunk:
					if !headerWritten {
						w.Header().Set("X-AILoom-Node-ID", nodeID)
						if cand.InstanceID != "" {
							w.Header().Set("X-AILoom-Instance-ID", cand.InstanceID)
						}
						w.WriteHeader(http.StatusOK)
						headerWritten = true
					}
					_, _ = w.Write(p.OutputChunk)
					if flusher != nil {
						flusher.Flush()
					}
				case *ailoomv1.InferenceAgentFrame_End:
					endErr := p.End.GetErrorMessage()
					if endErr != "" && !headerWritten {
						lastErr = fmt.Sprintf("node %s instance %s: %s", nodeID, instanceLabel(cand.InstanceID), endErr)
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, envelope.Model, breaker)
						s.metrics.RecordLatency(envelope.Model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
						continue candidateLoop
					}
					s.metrics.RecordLatency(envelope.Model, metricTarget, time.Since(attemptStart).Milliseconds(), endErr == "")
					return
				}
			}
		}
	}

	// 所有节点都失败时，再回退到外部端点；仍不可用才报错。
	if s.forwardToEndpointCandidates(w, r, envelope.Model, body) {
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]string{"error": "all inference nodes failed: " + lastErr})
}

// instanceLabel 用于日志与错误信息：未指定实例时标注 auto（由 Agent 自选）。
func instanceLabel(instanceID string) string {
	if instanceID == "" {
		return "auto"
	}
	return instanceID
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}
