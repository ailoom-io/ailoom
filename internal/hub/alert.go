package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ailoom-io/ailoom/internal/logging"
)

const alertHistoryLimit = 200

const (
	AlertNodeOffline  = "node_offline"  // 节点断连
	AlertGPUOverload  = "gpu_overload"  // GPU 利用率持续过载
	AlertDeployFailed = "deploy_failed" // 部署失败
	AlertLatencySLA   = "latency_sla"   // 推理时延 P95 超 SLA
)

// Alert 是去重后的一条告警。同一 (category, target) 未解决前只会有一条记录，
// 重复触发只累加 Count 与 LastSeenAt，避免刷屏。
type Alert struct {
	ID          string `json:"id"`
	Category    string `json:"category"`
	Target      string `json:"target"`
	Severity    string `json:"severity"` // warning | critical
	Status      string `json:"status"`   // firing | acked | resolved
	Message     string `json:"message"`
	Count       int    `json:"count"`
	FirstSeenAt string `json:"first_seen_at"`
	LastSeenAt  string `json:"last_seen_at"`
	AckedAt     string `json:"acked_at,omitempty"`
	ResolvedAt  string `json:"resolved_at,omitempty"`
}

// AlertManager 负责告警的去重、抑制、持久化与可选 Webhook 外发通知。
type AlertManager struct {
	mu             sync.Mutex
	store          *StateStore
	logger         *logging.Logger
	defaultWebhook string
	httpClient     *http.Client
	alerts         []Alert // 新告警在前，最多 alertHistoryLimit 条
}

func NewAlertManager(store *StateStore, logger *logging.Logger, defaultWebhook ...string) *AlertManager {
	loaded := store.ListAlerts()
	if loaded == nil {
		loaded = []Alert{}
	}
	wh := ""
	if len(defaultWebhook) > 0 {
		wh = strings.TrimSpace(defaultWebhook[0])
	}
	return &AlertManager{
		store:          store,
		logger:         logger,
		defaultWebhook: wh,
		httpClient:     &http.Client{Timeout: 5 * time.Second},
		alerts:         loaded,
	}
}

func (a *AlertManager) WebhookURL() string {
	if u := a.store.GetAlertWebhookURL(); u != "" {
		return u
	}
	return a.defaultWebhook
}

func (a *AlertManager) sendWebhook(ctx context.Context, targetURL, event string, al Alert) error {
	targetURL = strings.TrimSpace(targetURL)
	if targetURL == "" {
		return nil
	}
	summary := fmt.Sprintf("[AILoom %s] %s (%s/%s): %s",
		strings.ToUpper(event), al.Category, al.Target, al.Severity, al.Message)
	// 同时兼容通用 Webhook、Slack（text）、飞书（msg_type+content.text）与钉钉/企微（msgtype+text.content）
	payload := map[string]any{
		"event":    event,
		"alert":    al,
		"text":     summary,
		"msg_type": "text",
		"content":  map[string]string{"text": summary},
		"msgtype":  "text",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (a *AlertManager) dispatchWebhookAsync(event string, al Alert) {
	targetURL := a.WebhookURL()
	if targetURL == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.sendWebhook(ctx, targetURL, event, al); err != nil {
			a.logger.Warnf("alert webhook delivery failed event=%s category=%s: %v", event, al.Category, err)
		}
	}()
}

func (a *AlertManager) List() []Alert {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Alert, len(a.alerts))
	copy(out, a.alerts)
	return out
}

func (a *AlertManager) Counts() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	counts := map[string]int{"firing": 0, "acked": 0, "resolved": 0, "total": len(a.alerts)}
	for _, al := range a.alerts {
		counts[al.Status]++
	}
	return counts
}

// Raise 触发告警：已有同键未解决记录时累加计数，否则新建。
func (a *AlertManager) Raise(category, target, severity, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)

	for i := range a.alerts {
		al := &a.alerts[i]
		if al.Category != category || al.Target != target || al.Status == "resolved" {
			continue
		}
		al.Count++
		al.LastSeenAt = now
		al.Message = message
		refired := false
		if al.Status == "acked" {
			// 已确认的告警再次触发时回到 firing，提示仍未恢复。
			al.Status = "firing"
			al.AckedAt = ""
			refired = true
		}
		copied := *al
		a.persistLocked()
		a.logger.Warnf("alert refired category=%s target=%s count=%d message=%s", category, target, al.Count, message)
		if refired {
			a.dispatchWebhookAsync("firing", copied)
		}
		return
	}

	alert := Alert{
		ID:          "alert-" + shortRandID(),
		Category:    category,
		Target:      target,
		Severity:    severity,
		Status:      "firing",
		Message:     message,
		Count:       1,
		FirstSeenAt: now,
		LastSeenAt:  now,
	}
	a.alerts = append([]Alert{alert}, a.alerts...)
	if len(a.alerts) > alertHistoryLimit {
		a.alerts = a.alerts[:alertHistoryLimit]
	}
	a.persistLocked()
	a.logger.Warnf("alert fired category=%s target=%s severity=%s message=%s", category, target, severity, message)
	a.dispatchWebhookAsync("firing", alert)
}

// Resolve 把同键的未解决告警置为 resolved；不存在时静默返回。
func (a *AlertManager) Resolve(category, target string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	for i := range a.alerts {
		al := &a.alerts[i]
		if al.Category != category || al.Target != target || al.Status == "resolved" {
			continue
		}
		al.Status = "resolved"
		al.ResolvedAt = now
		al.LastSeenAt = now
		copied := *al
		a.persistLocked()
		a.logger.Infof("alert resolved category=%s target=%s", category, target)
		a.dispatchWebhookAsync("resolved", copied)
		return
	}
}

// Ack 确认一条告警，返回 false 表示不存在或已解决。
func (a *AlertManager) Ack(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.alerts {
		al := &a.alerts[i]
		if al.ID != id {
			continue
		}
		if al.Status == "resolved" {
			return false
		}
		al.Status = "acked"
		al.AckedAt = time.Now().UTC().Format(time.RFC3339)
		a.persistLocked()
		a.logger.Infof("alert acked category=%s target=%s id=%s", al.Category, al.Target, id)
		return true
	}
	return false
}

func (a *AlertManager) persistLocked() {
	alerts := make([]Alert, len(a.alerts))
	copy(alerts, a.alerts)
	a.store.SaveAlerts(alerts)
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"alerts": s.alerts.List(),
		"counts": s.alerts.Counts(),
	})
}

func (s *Server) handleAckAlert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	if !s.alerts.Ack(req.ID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("alert %q not found or already resolved", req.ID)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"acked": req.ID})
}

func (s *Server) handleAlertWebhook(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]string{"url": s.alerts.WebhookURL()})
	case http.MethodPost:
		var req struct {
			URL  string `json:"url"`
			Test bool   `json:"test"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		rawURL := strings.TrimSpace(req.URL)
		if rawURL != "" {
			u, err := url.Parse(rawURL)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "webhook url must start with http:// or https://"})
				return
			}
		}
		if req.Test {
			if rawURL == "" {
				rawURL = s.alerts.WebhookURL()
			}
			if rawURL == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "webhook url is required to test"})
				return
			}
			testAlert := Alert{
				ID:       "alert-test",
				Category: "webhook_test",
				Target:   "ailoom-hub",
				Severity: "info",
				Status:   "firing",
				Message:  "Test alert notification from AILoom Hub",
			}
			if err := s.alerts.sendWebhook(r.Context(), rawURL, "test", testAlert); err != nil {
				writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Test notification delivered"})
			return
		}
		s.store.SetAlertWebhookURL(rawURL)
		s.logger.Infof("alert webhook updated configured=%v", rawURL != "")
		writeJSON(w, http.StatusOK, map[string]string{"url": s.alerts.WebhookURL()})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}
