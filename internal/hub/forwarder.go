package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
)

func (s *Server) httpClient() *http.Client {
	if s.endpointClient != nil {
		return s.endpointClient
	}
	return http.DefaultClient
}

func (s *Server) recordLatency(model, target string, millis int64, ok bool) {
	if s.metrics != nil {
		s.metrics.RecordLatency(model, target, millis, ok)
	}
}

func upstreamMetricTarget(ep ExternalEndpoint) string {
	if ep.Kind == UpstreamKindCloudAPI {
		return "upstream:" + ep.Name
	}
	return "endpoint:" + ep.Name
}

// instanceLabel 用于日志与错误信息：未指定实例时标注 auto（由 Agent 自选）。
func instanceLabel(instanceID string) string {
	if instanceID == "" {
		return "auto"
	}
	return instanceID
}

// matchCloudUpstream 匹配声明了该模型的 cloud_api 上游。
func (s *Server) matchCloudUpstream(modelID string) (ExternalEndpoint, bool) {
	if modelID == "" {
		return ExternalEndpoint{}, false
	}
	for _, ep := range s.store.ListAllUpstreams() {
		if ep.Disabled || ep.Kind != UpstreamKindCloudAPI || (ep.HealthCheck && ep.Status == "offline") {
			continue
		}
		for _, m := range ep.Models {
			if m == modelID {
				return ep, true
			}
		}
	}
	return ExternalEndpoint{}, false
}

// findSelfHostedCandidates 返回可承接该模型的在线 self_hosted 外部端点：
// 优先精确声明了该模型的端点，其次是不限定模型（models 为空）的通配端点。
func (s *Server) findSelfHostedCandidates(modelID string) []ExternalEndpoint {
	var exact, anyModel []ExternalEndpoint
	for _, ep := range s.store.ListEndpoints() {
		if ep.Disabled || ep.Status != "online" || (ep.Protocol != "" && ep.Protocol != "openai_http") {
			continue
		}
		if len(ep.Models) == 0 {
			anyModel = append(anyModel, ep)
			continue
		}
		for _, m := range ep.Models {
			if m == modelID {
				exact = append(exact, ep)
				break
			}
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return anyModel
}

// forwardHTTPUpstream 是统一的外部 HTTP OpenAI 兼容流式转发器（收口 cloud_api 与 self_hosted）。
// 当尚未向客户端写出任何字节且连接失败（或 failOn5xx=true 时遇到上游 5xx）时返回 error，供上层自动容错切换。
func (s *Server) forwardHTTPUpstream(w http.ResponseWriter, r *http.Request, ep ExternalEndpoint, model string, body []byte, failOn5xx bool) error {
	targetURL := strings.TrimRight(ep.BaseURL, "/") + "/" + strings.TrimLeft(r.URL.Path, "/")
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	req.Header.Set("Content-Type", ct)
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if ep.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}

	start := time.Now()
	metricTarget := upstreamMetricTarget(ep)
	resp, err := s.httpClient().Do(req)
	if err != nil {
		s.recordLatency(model, metricTarget, time.Since(start).Milliseconds(), false)
		return err
	}
	defer resp.Body.Close()

	if failOn5xx && resp.StatusCode >= 500 {
		s.recordLatency(model, metricTarget, time.Since(start).Milliseconds(), false)
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	if respCT := resp.Header.Get("Content-Type"); respCT != "" {
		w.Header().Set("Content-Type", respCT)
	}
	w.Header().Set("X-AILoom-Upstream", ep.Name)
	if ep.ID != "" {
		w.Header().Set("X-AILoom-Endpoint-ID", ep.ID)
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	var ttftMs int64
	ttftRecorded := false
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if !ttftRecorded {
				ttftMs = time.Since(start).Milliseconds()
				ttftRecorded = true
			}
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
	if !ttftRecorded {
		ttftMs = time.Since(start).Milliseconds()
	}
	s.recordLatency(model, metricTarget, ttftMs, resp.StatusCode < 500)
	if s.logger != nil {
		s.logger.Infof("routing model=%s → %s status=%d", model, metricTarget, resp.StatusCode)
	}
	return nil
}

// forwardToSelfHostedCandidates 依次尝试在线 self_hosted 外部端点；返回 true 表示已向客户端写出响应。
func (s *Server) forwardToSelfHostedCandidates(w http.ResponseWriter, r *http.Request, model string, body []byte) bool {
	candidates := s.findSelfHostedCandidates(model)
	var lastErr error
	for _, ep := range candidates {
		if err := s.forwardHTTPUpstream(w, r, ep, model, body, true); err != nil {
			lastErr = err
			if s.logger != nil {
				s.logger.Warnf("external upstream failed: name=%s model=%s error=%v", ep.Name, model, err)
			}
			continue
		}
		return true
	}
	if lastErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "all external endpoints failed: " + lastErr.Error()})
		return true
	}
	return false
}

// forwardNodeCandidates 统一按候选列表经反向 gRPC 隧道尝试节点推理，包含首字节前 5xx 熔断与自动重试。
// written=true 表示已写出响应字节（或客户端主动断开）。
func (s *Server) forwardNodeCandidates(w http.ResponseWriter, r *http.Request, model string, body []byte, candidates []Candidate) (written bool, lastErr string) {
	fwdHeaders := map[string]string{
		"Content-Type": r.Header.Get("Content-Type"),
		"Accept":       r.Header.Get("Accept"),
	}
	breaker := time.Duration(s.cfg.CircuitBreakerSec) * time.Second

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
			ModelId:      model,
			InstanceId:   cand.InstanceID,
			EndpointPath: r.URL.Path,
			Headers:      fwdHeaders,
			InitialBody:  body,
		})
		if err != nil {
			lastErr = fmt.Sprintf("node %s instance %s: %v", nodeID, instanceLabel(cand.InstanceID), err)
			s.registry.MarkModelFailure(nodeID, cand.InstanceID, model, breaker)
			s.recordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
			continue
		}
		if s.logger != nil {
			s.logger.Infof("routing model=%s → node=%s instance=%s active=%d",
				model, nodeID, instanceLabel(cand.InstanceID), sess.ActiveInferences())
		}

		flusher, _ := w.(http.Flusher)
		headerWritten := false
		var ttftMs int64
		ttftRecorded := false

		for {
			select {
			case <-r.Context().Done():
				sess.CancelInference(reqID, "client disconnected")
				return true, ""
			case frame, open := <-respCh:
				if !open {
					if !headerWritten {
						lastErr = fmt.Sprintf("node %s instance %s disconnected", nodeID, instanceLabel(cand.InstanceID))
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, model, breaker)
						s.recordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
						continue candidateLoop
					}
					s.recordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
					return true, ""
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
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, model, breaker)
						s.recordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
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
					if len(p.OutputChunk) > 0 && !ttftRecorded {
						ttftMs = time.Since(attemptStart).Milliseconds()
						ttftRecorded = true
					}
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
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, model, breaker)
						s.recordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
						continue candidateLoop
					}
					if !ttftRecorded {
						ttftMs = time.Since(attemptStart).Milliseconds()
					}
					s.recordLatency(model, metricTarget, ttftMs, endErr == "")
					return true, ""
				}
			}
		}
	}
	return false, lastErr
}

// handleChatCompletions 统一承接 /v1/chat/completions、/v1/completions、/v1/embeddings、/v1/rerank。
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
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &envelope)
	if meta := requestLogMetaFromContext(r.Context()); meta != nil {
		meta.Model = envelope.Model
		meta.Stream = envelope.Stream
	}
	// 流式聊天/补全请求默认自动注入 stream_options.include_usage=true，
	// 以便 vLLM / LM Studio / Ollama / OpenAI 在尾帧返回 Token usage，确保配额与用量统计准确。
	if envelope.Stream && (r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/completions") {
		body = ensureStreamIncludeUsage(body)
	}

	// API Key 服务作用域校验
	if rec, ok := apiKeyFromContext(r.Context()); ok && !isServiceAllowed(rec, envelope.Model) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("API key %q is not authorized for service/model %q", rec.Name, envelope.Model),
		})
		return
	}

	// 1) 强制指定外部上游/端点（运维排障用，优先于其它策略）。
	if endpointID := r.Header.Get("X-AILoom-Endpoint-ID"); endpointID != "" {
		ep, ok := s.store.GetEndpoint(endpointID)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("external endpoint %q not found", endpointID)})
			return
		}
		if ep.Disabled {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": fmt.Sprintf("external endpoint %q is disabled", ep.Name)})
			return
		}
		if ep.Status == "offline" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": fmt.Sprintf("external endpoint %q is offline", ep.Name)})
			return
		}
		if err := s.forwardHTTPUpstream(w, r, ep, envelope.Model, body, false); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("external endpoint %q failed: %v", ep.Name, err)})
		}
		return
	}

	// 2) 统一对外服务层（逻辑模型路由）：按统一名称路由并改写 model，支持跨来源权重分流与兜底。
	targetNode := r.Header.Get("X-AILoom-Node-ID")
	if targetNode == "" && envelope.Model != "" {
		if svc, ok := s.store.FindServiceByName(envelope.Model); ok && svc.Enabled {
			s.forwardUnifiedService(w, r, svc, body)
			return
		}
	}

	// 3) 第三方云 API 上游直连匹配。
	if targetNode == "" {
		if up, ok := s.matchCloudUpstream(envelope.Model); ok {
			if err := s.forwardHTTPUpstream(w, r, up, envelope.Model, body, false); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream request failed: " + err.Error()})
			}
			return
		}
	}

	// 4) 在线计算节点候选；节点为空或全部失败时回退到 self_hosted 外部端点。
	var candidates []Candidate
	if targetNode != "" {
		if sess, ok := s.registry.Get(targetNode); ok && sess.HasInferenceStream() {
			candidates = []Candidate{{NodeID: targetNode, Session: sess}}
		}
	} else {
		candidates = s.registry.FindCandidates(envelope.Model, s.routeOptions(envelope.Model))
	}
	if len(candidates) == 0 {
		if s.forwardToSelfHostedCandidates(w, r, envelope.Model, body) {
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no online inference node or external endpoint available"})
		return
	}

	written, lastErr := s.forwardNodeCandidates(w, r, envelope.Model, body, candidates)
	if written {
		return
	}
	if s.forwardToSelfHostedCandidates(w, r, envelope.Model, body) {
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]string{"error": "all inference nodes failed: " + lastErr})
}

// ensureStreamIncludeUsage injects {"stream_options": {"include_usage": true}} into a streaming
// OpenAI JSON payload if stream_options is not already set by the caller.
func ensureStreamIncludeUsage(body []byte) []byte {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return body
	}
	if existing, ok := obj["stream_options"]; ok && existing != nil {
		if m, ok := existing.(map[string]any); ok {
			if _, has := m["include_usage"]; has {
				return body
			}
			m["include_usage"] = true
			if out, err := json.Marshal(obj); err == nil {
				return out
			}
		}
		return body
	}
	obj["stream_options"] = map[string]any{"include_usage": true}
	if out, err := json.Marshal(obj); err == nil {
		return out
	}
	return body
}
