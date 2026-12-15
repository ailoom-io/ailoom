package hub

import "strings"

func (s *StateStore) GetAlertWebhookURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.AlertWebhookURL
}

func (s *StateStore) SetAlertWebhookURL(rawURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.AlertWebhookURL = strings.TrimSpace(rawURL)
	s.saveLocked()
}

func (s *StateStore) ListAlerts() []Alert {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Alert, len(s.state.Alerts))
	copy(out, s.state.Alerts)
	return out
}

// SaveAlerts 用内存中的告警列表覆盖持久化副本（数量上限由告警管理器控制）。
func (s *StateStore) SaveAlerts(alerts []Alert) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]Alert, len(alerts))
	copy(copied, alerts)
	s.state.Alerts = copied
	s.saveLocked()
}
