package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/logging"
	"github.com/ailoom-io/ailoom/internal/protocol"
)

const builtinAgentLogsAction = "__ailoom_logs"

func (s *Server) registerAdminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/auth/login", s.handleAuthLogin)
	mux.HandleFunc("/api/v1/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("/api/v1/auth/password", s.handleAuthPassword)
	mux.HandleFunc("/api/v1/auth/status", s.handleAuthStatus)
	mux.HandleFunc("/api/v1/models", s.handleAdminModels)
	mux.HandleFunc("/api/v1/models/upload", s.handleUploadModel)
	mux.HandleFunc("/api/v1/models/download", s.handleDownloadModel)
	mux.HandleFunc("/api/v1/models/resolve", s.handleResolveModelURL)
	mux.HandleFunc("/api/v1/deployments", s.handleAdminDeployments)
	mux.HandleFunc("/api/v1/deployments/weight", s.handleDeploymentWeight)
	mux.HandleFunc("/api/v1/deployments/restart", s.handleDeploymentRestart)
	mux.HandleFunc("/api/v1/deployments/retry", s.handleDeploymentRetry)
	mux.HandleFunc("/api/v1/services", s.handleAdminServices)
	mux.HandleFunc("/api/v1/keys", s.handleAdminKeys)
	mux.HandleFunc("/api/v1/usage", s.handleUsageAnalytics)
	mux.HandleFunc("/api/v1/enrollment-tokens", s.handleEnrollmentTokens)
	mux.HandleFunc("/api/v1/nodes/enroll", s.handleNodeEnroll)
	mux.HandleFunc("/api/v1/upstreams", s.handleAdminUpstreams)
	mux.HandleFunc("/api/v1/upstreams/test", s.handleTestUpstream)
	mux.HandleFunc("/api/v1/endpoints", s.handleAdminEndpoints)
	mux.HandleFunc("/api/v1/metrics", s.handleMetrics)
	mux.HandleFunc("/api/v1/alerts", s.handleAlerts)
	mux.HandleFunc("/api/v1/alerts/ack", s.handleAckAlert)
	mux.HandleFunc("/api/v1/alerts/webhook", s.handleAlertWebhook)
	mux.HandleFunc("/api/v1/request-logs", s.handleRequestLogs)
	mux.HandleFunc("/api/v1/logs", s.handleHubLogs)
}

func (s *Server) isAuthEnabled() bool {
	if len(s.cfg.Auth.APIKeys) > 0 {
		return true
	}
	if len(s.store.ListUsers()) > 0 {
		return true
	}
	return len(s.store.ListAPIKeys()) > 0
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	enabled := s.isAuthEnabled()
	token := extractAPIKey(r)
	authenticated := !enabled || s.isAdminCredential(token)
	mustChange := false
	username := ""
	if sess, ok := s.lookupAdminSession(token); ok {
		username = sess.Username
		if user, uok := s.store.FindUser(sess.Username); uok {
			mustChange = user.MustChangePassword
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"auth_enabled":         enabled,
		"admin_login":          len(s.store.ListUsers()) > 0,
		"authenticated":        authenticated,
		"must_change_password": mustChange,
		"username":             username,
		"security_mode":        s.creds.Info().SecurityProtocol,
	})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	clientIP := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		clientIP = host
	}
	// 防爆破限流：单 IP 每分钟最多 10 次登录尝试（突发 10 次）。
	if !s.loginLimiter.AllowRate("login:"+clientIP, 10, 10.0/60.0) {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many login attempts, please retry later"})
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		APIKey   string `json:"api_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}

	// Option 1: login directly with a static root API Key configured in hub.json.
	if req.APIKey != "" {
		if !s.isAdminCredential(req.APIKey) {
			if s.isDynamicAPIKey(req.APIKey) {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "inference API keys are only valid for /v1/* gateway calls, not admin console login",
				})
				return
			}
			s.logger.Warnf("failed API key login from %s", r.RemoteAddr)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid API key"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"token": req.APIKey, "type": "api_key"})
		return
	}

	// Option 2: login with persisted admin account (salted PBKDF2-SHA256) -> issue 24h session token.
	if len(s.store.ListUsers()) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "admin username/password login is not configured"})
		return
	}
	user, ok := s.store.VerifyUserPassword(req.Username, req.Password)
	if !ok {
		s.logger.Warnf("failed admin login user=%q from %s", req.Username, r.RemoteAddr)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}

	token := "sess-" + longRandToken()
	expiresAt := time.Now().Add(24 * time.Hour)
	s.sessMu.Lock()
	s.adminSessions[token] = adminSession{
		Username:  user.Username,
		Role:      user.Role,
		ExpiresAt: expiresAt,
	}
	s.sessMu.Unlock()
	s.store.SaveAdminSession(HashAPIKey(token), user.Username, user.Role, expiresAt)

	s.logger.Infof("admin logged in user=%q from %s", user.Username, r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{
		"token":                token,
		"type":                 "session",
		"username":             user.Username,
		"role":                 user.Role,
		"must_change_password": user.MustChangePassword,
		"expires_in":           86400,
	})
}

func (s *Server) handleAuthPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	sess, ok := s.lookupAdminSession(extractAPIKey(r))
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin session required"})
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if len(req.NewPassword) < 8 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "new password must be at least 8 characters"})
		return
	}
	if req.NewPassword == req.CurrentPassword {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "new password must differ from current password"})
		return
	}
	if isDefaultWeakPassword(req.NewPassword) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "new password is too weak; please choose a stronger password"})
		return
	}
	if _, valid := s.store.VerifyUserPassword(sess.Username, req.CurrentPassword); !valid {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "current password is incorrect"})
		return
	}
	if err := s.store.UpdateUserPassword(sess.Username, req.NewPassword); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.logger.Infof("admin password updated user=%q from %s", sess.Username, r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":               "password_updated",
		"must_change_password": false,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	token := extractAPIKey(r)
	if token != "" {
		s.sessMu.Lock()
		delete(s.adminSessions, token)
		s.sessMu.Unlock()
		s.store.DeleteAdminSession(HashAPIKey(token))
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

func (s *Server) handleAdminDeployments(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"deployments": s.store.ListDeployments()})
	case http.MethodPost:
		var req struct {
			Name       string `json:"name"`
			ModelID    string `json:"model_id"`
			TargetNode string `json:"target_node"`
			Backend    string `json:"backend"`
			Engine     string `json:"engine"`
			GPUs       []int  `json:"gpus"`
			Replicas   int    `json:"replicas"`
			Strategy   string `json:"strategy"`
			Weight     *int   `json:"weight"`
			SourceURL  string `json:"source_url"`
			SHA256     string `json:"sha256"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.ModelID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name and model_id are required"})
			return
		}
		req.Engine = normalizeEngineName(req.Engine)
		// 若模型已在模型库注册，自动补齐 source_url / sha256 并校验「模型格式 ↔ 推理引擎」兼容性。
		if regModel, found := s.store.FindModelByName(req.ModelID); found {
			if req.Engine != "" && !isEngineCompatible(regModel.Format, req.Engine) {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": fmt.Sprintf("engine %q is not compatible with model format %q (supported: %s)",
						req.Engine, regModel.Format, strings.Join(compatibleEngines(regModel.Format), ", ")),
				})
				return
			}
			if strings.TrimSpace(req.SHA256) == "" {
				req.SHA256 = regModel.SHA256
			}
			if strings.TrimSpace(req.SourceURL) == "" && regModel.SourceURL != "" {
				req.SourceURL = s.resolveHubDownloadURL(regModel.SourceURL, r.Host, r.TLS != nil)
			}
		}
		if req.TargetNode == "" {
			req.TargetNode = "auto"
		}
		if req.Backend == "" {
			req.Backend = "edge_grpc"
		}
		if req.Strategy == "" {
			req.Strategy = "spread"
		}
		if req.Strategy != "spread" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported strategy; only \"spread\" is available"})
			return
		}
		if req.Replicas < 0 || req.Replicas > 32 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "replicas must be between 1 and 32"})
			return
		}
		weight := 100
		if req.Weight != nil {
			if *req.Weight < 1 || *req.Weight > 100 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "weight must be between 1 and 100"})
				return
			}
			weight = *req.Weight
		}

		dep := ServiceDeployment{
			Name:       req.Name,
			ModelID:    req.ModelID,
			TargetNode: req.TargetNode,
			Backend:    req.Backend,
			Engine:     req.Engine,
			GPUs:       req.GPUs,
			Replicas:   req.Replicas,
			Strategy:   req.Strategy,
			Weight:     weight,
			Revision:   1,
			SourceURL:  strings.TrimSpace(req.SourceURL),
			SHA256:     strings.TrimSpace(req.SHA256),
			Status:     "pending",
			Endpoint:   fmt.Sprintf("http://%s/v1/chat/completions", r.Host),
		}

		replicas, err := s.placeReplicas(&dep, dep.Replicas)
		if err != nil {
			dep.Status = "failed"
			dep.LastError = err.Error()
			created := s.store.AddDeployment(dep)
			s.alerts.Raise(AlertDeployFailed, dep.ModelID, "warning",
				fmt.Sprintf("deployment %s rejected: %s", dep.Name, err))
			s.logger.Warnf("deployment rejected name=%s model=%s reason=%s", req.Name, req.ModelID, err)
			writeJSON(w, http.StatusAccepted, created)
			return
		}
		for i := range replicas {
			replicas[i].InstanceID = protocol.DeployedInstanceID(replicas[i].NodeID, dep.ModelID, i)
			replicas[i].Status = "deploying"
		}
		dep.ReplicaSet = replicas
		dep.AggregateReplicas()

		created := s.store.AddDeployment(dep)
		s.logger.Infof("deployment accepted id=%s name=%s model=%s replicas=%d strategy=%s weight=%d",
			created.ID, created.Name, created.ModelID, created.Replicas, created.Strategy, created.Weight)

		if r.URL.Query().Get("sync") == "1" {
			s.executeDeployment(r.Context(), created)
			created, _ = s.store.GetDeployment(created.ID)
			writeJSON(w, http.StatusCreated, created)
			return
		}
		// 默认异步下发：立即返回 202 Accepted，避免大镜像拉取/rollout 阻塞 HTTP 请求或因客户端超时被中断。
		go s.executeDeployment(s.backgroundCtx(), created)
		writeJSON(w, http.StatusAccepted, created)

	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
			return
		}
		dep, ok := s.store.GetDeployment(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "deployment not found"})
			return
		}
		if r.URL.Query().Get("purge") == "1" {
			s.store.DeleteDeployment(id)
			writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
			return
		}
		// 逐个副本卸载：副本可能分散在不同节点，单条 unload 只能作用于一个实例。
		for i := range dep.ReplicaSet {
			replica := &dep.ReplicaSet[i]
			sess, online := s.registry.Get(replica.NodeID)
			if !online || replica.Status == "stopped" || replica.Status == "failed" {
				replica.Status = "stopped"
				continue
			}
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			res, err := sess.Unload(ctx, &ailoomv1.UnloadModelRequest{
				ModelId:      dep.ModelID,
				PurgeRuntime: true,
				ReplicaIndex: int32(i),
			})
			cancel()
			switch {
			case err != nil:
				replica.LastError = err.Error()
			case !res.GetOk():
				replica.LastError = res.GetError()
			default:
				replica.LastError = ""
			}
			replica.Status = "stopped"
		}
		// 无副本集的旧记录保留原单实例卸载路径
		if len(dep.ReplicaSet) == 0 {
			if sess, online := s.registry.Get(dep.NodeID); online && dep.Status != "stopped" {
				ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
				res, err := sess.Unload(ctx, &ailoomv1.UnloadModelRequest{
					ModelId:      dep.ModelID,
					PurgeRuntime: true,
				})
				cancel()
				switch {
				case err != nil:
					dep.LastError = err.Error()
				case !res.GetOk():
					dep.LastError = res.GetError()
				default:
					dep.LastError = ""
				}
			}
		}
		dep.Status = "stopped"
		dep.Degraded = false
		s.store.UpdateDeployment(dep)
		s.logger.Infof("deployment stopped id=%s model=%s nodes=%s", dep.ID, dep.ModelID, dep.ReplicaSummary())
		writeJSON(w, http.StatusOK, map[string]any{
			"id":         dep.ID,
			"status":     dep.Status,
			"last_error": dep.LastError,
		})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// executeDeployment 在后台（或 sync=1 时同步）完成全部副本下发，并更新告警与日志。
func (s *Server) executeDeployment(ctx context.Context, created ServiceDeployment) {
	s.deployReplicaSet(ctx, created)
	updated, ok := s.store.GetDeployment(created.ID)
	if !ok {
		return
	}
	switch {
	case updated.Status == "failed":
		s.alerts.Raise(AlertDeployFailed, updated.ModelID, "warning",
			fmt.Sprintf("deployment %s (%s) failed: %s", updated.Name, updated.ID, updated.FirstReplicaError()))
	case updated.Degraded:
		s.alerts.Raise(AlertDeployFailed, updated.ModelID, "warning",
			fmt.Sprintf("deployment %s (%s) degraded: %s", updated.Name, updated.ID, updated.FirstReplicaError()))
	default:
		s.alerts.Resolve(AlertDeployFailed, updated.ModelID)
	}
	s.logger.Infof("deployment id=%s name=%s model=%s status=%s degraded=%v replicas=%s",
		updated.ID, updated.Name, updated.ModelID, updated.Status, updated.Degraded, updated.ReplicaSummary())
}

// deployReplicaSet 并发下发全部副本，并逐个把回执写回副本状态。
// 副本分散在不同节点时互不阻塞；父记录状态在每次回写后重新汇总。
func (s *Server) deployReplicaSet(ctx context.Context, dep ServiceDeployment) {
	timeout := time.Duration(s.cfg.DeploymentTimeoutSec) * time.Second
	var wg sync.WaitGroup
	for i := range dep.ReplicaSet {
		replica := dep.ReplicaSet[i]
		wg.Add(1)
		go func(index int, replica DeploymentReplica) {
			defer wg.Done()
			out := s.deployOne(ctx, dep, index, replica, timeout)
			s.store.MutateDeployment(dep.ID, func(d *ServiceDeployment) {
				if index >= len(d.ReplicaSet) {
					return
				}
				r := &d.ReplicaSet[index]
				r.Status, r.Runtime, r.Port, r.InstanceID, r.LastError = out.Status, out.Runtime, out.Port, out.InstanceID, out.LastError
				d.AggregateReplicas()
			})
			if out.Status != "running" {
				s.logger.Warnf("replica deploy failed deployment=%s model=%s node=%s index=%d: %s",
					dep.ID, dep.ModelID, replica.NodeID, index, out.LastError)
			}
		}(i, replica)
	}
	wg.Wait()
}

// replicaDeployResult 是单副本下发的归一化结果。
type replicaDeployResult struct {
	Status     string
	Runtime    string
	Port       int
	InstanceID string
	LastError  string
}

// deployOne 向指定节点下发一个副本；Port 由 Agent 回传，Hub 据此让实例可被路由。
func (s *Server) deployOne(ctx context.Context, dep ServiceDeployment, index int, replica DeploymentReplica, timeout time.Duration) replicaDeployResult {
	instanceID := replica.InstanceID
	if instanceID == "" {
		instanceID = protocol.DeployedInstanceID(replica.NodeID, dep.ModelID, index)
	}
	sess, online := s.registry.Get(replica.NodeID)
	if !online {
		return replicaDeployResult{Status: "failed", InstanceID: instanceID, LastError: "node went offline before deploy"}
	}
	res, err := sess.DeployWithIdleTimeout(ctx, &ailoomv1.DeployModelRequest{
		ModelId:      dep.ModelID,
		SourceUrl:    s.signModelDownloadURL(dep.SourceURL, 12*time.Hour),
		Sha256:       dep.SHA256,
		Backend:      dep.Backend,
		Engine:       dep.Engine,
		Gpus:         toInt32Slice(replica.GPUs),
		ReplicaIndex: int32(index),
	}, timeout)
	switch {
	case err != nil:
		return replicaDeployResult{Status: "failed", InstanceID: instanceID, LastError: err.Error()}
	case !res.GetOk():
		return replicaDeployResult{Status: "failed", Runtime: res.GetRuntime(), InstanceID: instanceID, LastError: res.GetError()}
	}
	return replicaDeployResult{
		Status:     "running",
		Runtime:    res.GetRuntime(),
		Port:       int(res.GetPort()),
		InstanceID: instanceID,
	}
}

// handleDeploymentWeight 调整灰度权重：100 为全量，0 表示该部署的副本暂时不接流量。
func (s *Server) handleDeploymentWeight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		ID     string `json:"id"`
		Weight int    `json:"weight"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	if req.Weight < 0 || req.Weight > 100 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "weight must be between 0 and 100"})
		return
	}
	updated, ok := s.store.MutateDeployment(req.ID, func(d *ServiceDeployment) {
		d.Weight = req.Weight
	})
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "deployment not found"})
		return
	}
	s.logger.Infof("deployment weight updated id=%s model=%s weight=%d", updated.ID, updated.ModelID, updated.Weight)
	writeJSON(w, http.StatusOK, updated)
}

// updateDeploymentProgress 将 Agent 上报的实时下载/校验/启动进度同步到正在部署中的记录。
func (s *Server) updateDeploymentProgress(nodeID, modelID, stage string, pct float32, msg string) {
	if modelID == "" {
		return
	}
	for _, dep := range s.store.ListDeployments() {
		if dep.ModelID != modelID || dep.Status != "deploying" {
			continue
		}
		matched := dep.NodeID == nodeID
		if !matched {
			for _, r := range dep.ReplicaSet {
				if r.NodeID == nodeID {
					matched = true
					break
				}
			}
		}
		if !matched {
			continue
		}
		s.store.MutateDeployment(dep.ID, func(d *ServiceDeployment) {
			if d.Status != "deploying" {
				return
			}
			d.Stage = stage
			d.Progress = pct
			d.ProgressMsg = msg
		})
	}
}

// handleDeploymentRetry 重新下发失败的部署副本（Agent 会自动基于本地 .part 文件执行 HTTP Range 断点续传）。
func (s *Server) handleDeploymentRetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	dep, ok := s.store.GetDeployment(req.ID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "deployment not found"})
		return
	}
	updated, _ := s.store.MutateDeployment(dep.ID, func(d *ServiceDeployment) {
		d.Status = "deploying"
		d.Stage = "retrying"
		d.Progress = 0
		d.ProgressMsg = "re-dispatching to node (resuming partial download if present)..."
		d.LastError = ""
		for i := range d.ReplicaSet {
			if d.ReplicaSet[i].Status != "running" {
				d.ReplicaSet[i].Status = "deploying"
				d.ReplicaSet[i].LastError = ""
			}
		}
	})
	go s.executeDeployment(s.backgroundCtx(), updated)
	s.logger.Infof("deployment retry accepted id=%s model=%s", updated.ID, updated.ModelID)
	writeJSON(w, http.StatusAccepted, updated)
}

// handleDeploymentRestart 滚动重启：逐个副本「卸载 → 按原落点重新拉起」。
//
// 失败处理：立即停止滚动（后续副本保持旧版本继续服务），并尝试一次回滚把刚拆掉的
// 副本按旧配置拉回来；父记录标 degraded 并告警，Revision 不前移。
func (s *Server) handleDeploymentRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	dep, ok := s.store.GetDeployment(req.ID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "deployment not found"})
		return
	}
	if len(dep.ReplicaSet) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "deployment has no replicas to restart"})
		return
	}
	timeout := time.Duration(s.cfg.DeploymentTimeoutSec) * time.Second

	rolled, failed := 0, 0
	for i := range dep.ReplicaSet {
		replica := dep.ReplicaSet[i]
		if replica.NodeID == "" {
			continue
		}
		sess, online := s.registry.Get(replica.NodeID)
		if !online {
			s.markReplica(dep.ID, i, replicaDeployResult{
				Status:     "failed",
				InstanceID: replica.InstanceID,
				LastError:  "node offline during rolling restart",
			})
			failed++
			break
		}

		// 1) 拆掉旧副本：同名容器必须让位，才能在同一端口重新拉起。
		unloadCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		res, err := sess.Unload(unloadCtx, &ailoomv1.UnloadModelRequest{
			ModelId:      dep.ModelID,
			PurgeRuntime: true,
			ReplicaIndex: int32(i),
		})
		cancel()
		if unloadErr := unloadFailure(res, err); unloadErr != "" {
			s.markReplica(dep.ID, i, replicaDeployResult{
				Status:     "failed",
				InstanceID: replica.InstanceID,
				LastError:  "unload before restart: " + unloadErr,
			})
			failed++
			break
		}

		// 2) 按原落点、原卡位、原副本序号重新拉起（Revision 不变）。
		out := s.deployOne(r.Context(), dep, i, replica, timeout)
		if out.Status != "running" {
			origErr := out.LastError
			// 3) 回滚：旧版本立即重试一次，尽量把副本恢复成可用状态。
			rollback := s.deployOne(r.Context(), dep, i, replica, timeout)
			if rollback.Status == "running" {
				out = rollback
				out.LastError = "rolling restart failed, rolled back to previous revision: " + origErr
			} else {
				out.LastError = fmt.Sprintf("rolling restart failed: %s; rollback failed: %s", origErr, rollback.LastError)
			}
			s.markReplica(dep.ID, i, out)
			failed++
			break
		}
		s.markReplica(dep.ID, i, out)
		rolled++
	}

	current, _ := s.store.GetDeployment(dep.ID)
	if failed > 0 {
		current, _ = s.store.MutateDeployment(dep.ID, func(d *ServiceDeployment) { d.Degraded = true })
		s.alerts.Raise(AlertDeployFailed, dep.ModelID, "warning",
			fmt.Sprintf("deployment %s (%s) rolling restart degraded after %d replicas: %s",
				dep.Name, dep.ID, rolled, current.FirstReplicaError()))
		s.logger.Warnf("rolling restart degraded id=%s model=%s rolled=%d", dep.ID, dep.ModelID, rolled)
	} else {
		// 全部副本成功才前移 Revision，失败的滚动不会让「已发布版本」虚高。
		current, _ = s.store.MutateDeployment(dep.ID, func(d *ServiceDeployment) {
			d.Revision++
			d.Degraded = false
			d.AggregateReplicas()
		})
		s.alerts.Resolve(AlertDeployFailed, dep.ModelID)
		s.logger.Infof("rolling restart completed id=%s model=%s revision=%d", dep.ID, dep.ModelID, current.Revision)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":       current.ID,
		"status":   current.Status,
		"degraded": current.Degraded,
		"revision": current.Revision,
		"replicas": current.ReplicaSet,
	})
}

// markReplica 回写单个副本结果并重新汇总父记录状态。
func (s *Server) markReplica(depID string, index int, out replicaDeployResult) {
	s.store.MutateDeployment(depID, func(d *ServiceDeployment) {
		if index >= len(d.ReplicaSet) {
			return
		}
		r := &d.ReplicaSet[index]
		r.Status, r.Runtime, r.Port, r.LastError = out.Status, out.Runtime, out.Port, out.LastError
		if out.InstanceID != "" {
			r.InstanceID = out.InstanceID
		}
		d.AggregateReplicas()
	})
}

// unloadFailure 把 unload 的两种失败形式归一化为错误字符串；空串表示成功。
func unloadFailure(res *ailoomv1.DeployResult, err error) string {
	switch {
	case err != nil:
		return err.Error()
	case res != nil && !res.GetOk():
		return res.GetError()
	default:
		return ""
	}
}

func toInt32Slice(in []int) []int32 {
	if len(in) == 0 {
		return nil
	}
	out := make([]int32, len(in))
	for i, v := range in {
		out[i] = int32(v)
	}
	return out
}

func (s *Server) handleAdminKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// 哈希也不出网：列表只暴露前缀与后四位，并动态补齐当日/当月 Token 消耗。
		list := s.store.ListAPIKeys()
		loc := s.statsLoc
		if loc == nil {
			loc = time.Local
		}
		nowLoc := time.Now().In(loc)
		dayStart := time.Date(nowLoc.Year(), nowLoc.Month(), nowLoc.Day(), 0, 0, 0, 0, loc).Format(time.RFC3339)
		monthStart := time.Date(nowLoc.Year(), nowLoc.Month(), 1, 0, 0, 0, 0, loc).Format(time.RFC3339)
		for i := range list {
			list[i].KeyHash = ""
			if s.reqLogs != nil {
				list[i].DailyTokens = s.reqLogs.KeyTokenUsageSince(list[i].ID, dayStart)
				list[i].MonthlyTokens = s.reqLogs.KeyTokenUsageSince(list[i].ID, monthStart)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"keys": list})
	case http.MethodPost:
		var req struct {
			Name              string   `json:"name"`
			QPSLimit          int      `json:"qps_limit"`
			DailyTokenLimit   int64    `json:"daily_token_limit"`
			MonthlyTokenLimit int64    `json:"monthly_token_limit"`
			AllowedServices   []string `json:"allowed_services"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if strings.TrimSpace(req.Name) == "" {
			req.Name = "app-client"
		}
		rec, secret := s.store.CreateAPIKey(req.Name, req.QPSLimit, req.AllowedServices)
		if req.DailyTokenLimit > 0 || req.MonthlyTokenLimit > 0 {
			s.store.UpdateAPIKeyLimits(rec.ID, req.DailyTokenLimit, req.MonthlyTokenLimit)
			rec.DailyTokenLimit = req.DailyTokenLimit
			rec.MonthlyTokenLimit = req.MonthlyTokenLimit
		}
		s.logger.Infof("issued API key id=%s name=%s prefix=%s scope=%v daily_limit=%d monthly_limit=%d",
			rec.ID, rec.Name, rec.KeyPrefix, rec.AllowedServices, rec.DailyTokenLimit, rec.MonthlyTokenLimit)
		// 明文 Key 只在这里返回一次，并禁止缓存。
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, map[string]any{
			"id":                  rec.ID,
			"name":                rec.Name,
			"qps_limit":           rec.QPSLimit,
			"daily_token_limit":   rec.DailyTokenLimit,
			"monthly_token_limit": rec.MonthlyTokenLimit,
			"allowed_services":    rec.AllowedServices,
			"active":              rec.Active,
			"created_at":          rec.CreatedAt,
			"key_prefix":          rec.KeyPrefix,
			"key_last4":           rec.KeyLast4,
			"secret":              secret,
		})
	case http.MethodPatch, http.MethodPut:
		var req struct {
			ID                string `json:"id"`
			DailyTokenLimit   int64  `json:"daily_token_limit"`
			MonthlyTokenLimit int64  `json:"monthly_token_limit"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if strings.TrimSpace(req.ID) == "" || !s.store.UpdateAPIKeyLimits(req.ID, req.DailyTokenLimit, req.MonthlyTokenLimit) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "key not found"})
			return
		}
		s.logger.Infof("updated API key quota id=%s daily_limit=%d monthly_limit=%d", req.ID, req.DailyTokenLimit, req.MonthlyTokenLimit)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":                  req.ID,
			"daily_token_limit":   req.DailyTokenLimit,
			"monthly_token_limit": req.MonthlyTokenLimit,
		})
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" || !s.store.RevokeAPIKey(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "key not found"})
			return
		}
		s.logger.Infof("revoked API key id=%s", id)
		writeJSON(w, http.StatusOK, map[string]string{"revoked": id})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func maskSecret(secret string) string {
	if len(secret) > 6 {
		return secret[:4] + "****" + secret[len(secret)-2:]
	}
	if secret != "" {
		return "****"
	}
	return ""
}

func (s *Server) handleHubLogs(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source": "hub",
		"logs":   s.logger.Tail(limit),
	})
}

func (s *Server) handleNodeLogs(w http.ResponseWriter, r *http.Request, nodeID string) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	sess, ok := s.registry.Get(nodeID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "node not online"})
		return
	}
	limit := r.URL.Query().Get("limit")
	if limit == "" {
		limit = "200"
	}
	res, err := sess.InvokeAction(r.Context(), builtinAgentLogsAction, map[string]string{"limit": limit}, 5000)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	var entries []logging.Entry
	if err := json.Unmarshal([]byte(res.GetStdout()), &entries); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "invalid agent logs payload"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source": "agent:" + nodeID,
		"logs":   entries,
	})
}
