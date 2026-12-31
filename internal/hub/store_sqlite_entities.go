package hub

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
)

// --- Models ---

func (s *SQLiteStore) ListModels() []RegisteredModel {
	rows, err := s.db.Query(`SELECT id, name, version, format, source_type, source_url, sha256, size_bytes, file_name, description, created_at FROM models ORDER BY created_at ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]RegisteredModel, 0)
	for rows.Next() {
		var m RegisteredModel
		if err := rows.Scan(&m.ID, &m.Name, &m.Version, &m.Format, &m.SourceType, &m.SourceURL, &m.SHA256, &m.SizeBytes, &m.FileName, &m.Description, &m.CreatedAt); err == nil {
			out = append(out, m)
		}
	}
	return out
}

func (s *SQLiteStore) AddModel(m RegisteredModel) RegisteredModel {
	if m.ID == "" {
		m.ID = "mdl-" + shortRandID()
	}
	if m.CreatedAt == "" {
		m.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	s.mu.Lock()
	_, _ = s.db.Exec(
		`INSERT OR REPLACE INTO models (id, name, version, format, source_type, source_url, sha256, size_bytes, file_name, description, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Name, m.Version, m.Format, m.SourceType, m.SourceURL, m.SHA256, m.SizeBytes, m.FileName, m.Description, m.CreatedAt,
	)
	s.mu.Unlock()
	return m
}

func (s *SQLiteStore) GetModel(id string) (RegisteredModel, bool) {
	var m RegisteredModel
	err := s.db.QueryRow(`SELECT id, name, version, format, source_type, source_url, sha256, size_bytes, file_name, description, created_at FROM models WHERE id = ?`, id).
		Scan(&m.ID, &m.Name, &m.Version, &m.Format, &m.SourceType, &m.SourceURL, &m.SHA256, &m.SizeBytes, &m.FileName, &m.Description, &m.CreatedAt)
	if err != nil {
		return RegisteredModel{}, false
	}
	return m, true
}

func (s *SQLiteStore) FindModelByName(nameOrID string) (RegisteredModel, bool) {
	var m RegisteredModel
	err := s.db.QueryRow(`SELECT id, name, version, format, source_type, source_url, sha256, size_bytes, file_name, description, created_at FROM models WHERE id = ? OR name = ? LIMIT 1`, nameOrID, nameOrID).
		Scan(&m.ID, &m.Name, &m.Version, &m.Format, &m.SourceType, &m.SourceURL, &m.SHA256, &m.SizeBytes, &m.FileName, &m.Description, &m.CreatedAt)
	if err != nil {
		return RegisteredModel{}, false
	}
	return m, true
}

func (s *SQLiteStore) DeleteModel(id string) bool {
	s.mu.Lock()
	res, err := s.db.Exec(`DELETE FROM models WHERE id = ?`, id)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// --- Deployments ---

func (s *SQLiteStore) ListDeployments() []ServiceDeployment {
	rows, err := s.db.Query(`SELECT data_json FROM deployments ORDER BY created_at ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]ServiceDeployment, 0)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err == nil {
			var d ServiceDeployment
			if json.Unmarshal([]byte(raw), &d) == nil {
				out = append(out, d)
			}
		}
	}
	return out
}

func (s *SQLiteStore) AddDeployment(d ServiceDeployment) ServiceDeployment {
	d = cloneDeployment(d)
	if d.ID == "" {
		d.ID = "dep-" + shortRandID()
	}
	if d.Replicas <= 0 {
		d.Replicas = 1
	}
	if d.Strategy == "" {
		d.Strategy = "spread"
	}
	if d.Weight <= 0 {
		d.Weight = 100
	}
	if d.Revision <= 0 {
		d.Revision = 1
	}
	if d.Status == "" {
		d.Status = "pending"
	}
	if d.CreatedAt == "" {
		d.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	d.UpdatedAt = d.CreatedAt
	raw, _ := json.Marshal(d)
	s.mu.Lock()
	_, _ = s.db.Exec(
		`INSERT OR REPLACE INTO deployments (id, name, model_id, status, data_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.Name, d.ModelID, d.Status, string(raw), d.CreatedAt, d.UpdatedAt,
	)
	s.mu.Unlock()
	return cloneDeployment(d)
}

func (s *SQLiteStore) UpdateDeployment(d ServiceDeployment) bool {
	d = cloneDeployment(d)
	d.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	raw, _ := json.Marshal(d)
	s.mu.Lock()
	res, err := s.db.Exec(
		`UPDATE deployments SET name = ?, model_id = ?, status = ?, data_json = ?, updated_at = ? WHERE id = ?`,
		d.Name, d.ModelID, d.Status, string(raw), d.UpdatedAt, d.ID,
	)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (s *SQLiteStore) GetDeployment(id string) (ServiceDeployment, bool) {
	var raw string
	if err := s.db.QueryRow(`SELECT data_json FROM deployments WHERE id = ?`, id).Scan(&raw); err != nil {
		return ServiceDeployment{}, false
	}
	var d ServiceDeployment
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return ServiceDeployment{}, false
	}
	return d, true
}

func (s *SQLiteStore) MutateDeployment(id string, fn func(*ServiceDeployment)) (ServiceDeployment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	if err := s.db.QueryRow(`SELECT data_json FROM deployments WHERE id = ?`, id).Scan(&raw); err != nil {
		return ServiceDeployment{}, false
	}
	var d ServiceDeployment
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return ServiceDeployment{}, false
	}
	fn(&d)
	d.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	updatedRaw, _ := json.Marshal(d)
	_, _ = s.db.Exec(
		`UPDATE deployments SET name = ?, model_id = ?, status = ?, data_json = ?, updated_at = ? WHERE id = ?`,
		d.Name, d.ModelID, d.Status, string(updatedRaw), d.UpdatedAt, d.ID,
	)
	return cloneDeployment(d), true
}

func (s *SQLiteStore) DeleteDeployment(id string) bool {
	s.mu.Lock()
	res, err := s.db.Exec(`DELETE FROM deployments WHERE id = ?`, id)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// --- Unified Upstreams / ExternalEndpoints ---

func scanUpstreamRow(scan func(dest ...any) error) (ExternalEndpoint, error) {
	var ep ExternalEndpoint
	var modelsJSON, labelsJSON string
	var hc, disabled int
	err := scan(
		&ep.ID, &ep.Name, &ep.Kind, &ep.Protocol, &ep.BaseURL, &ep.APIKey,
		&modelsJSON, &hc, &disabled, &labelsJSON, &ep.Status, &ep.LastLatencyMS,
		&ep.LastCheckAt, &ep.LastError, &ep.CreatedAt,
	)
	if err != nil {
		return ExternalEndpoint{}, err
	}
	ep.HealthCheck = hc != 0
	ep.Disabled = disabled != 0
	if ep.Disabled {
		ep.Status = "disabled"
	}
	ep.Models = []string{}
	if modelsJSON != "" {
		_ = json.Unmarshal([]byte(modelsJSON), &ep.Models)
	}
	if labelsJSON != "" && labelsJSON != "{}" {
		_ = json.Unmarshal([]byte(labelsJSON), &ep.Labels)
	}
	return ep, nil
}

func (s *SQLiteStore) ListAllUpstreams() []ExternalEndpoint {
	rows, err := s.db.Query(`SELECT id, name, kind, protocol, base_url, api_key, models_json, health_check, disabled, labels_json, status, last_latency_ms, last_check_at, last_error, created_at FROM upstreams ORDER BY created_at ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]ExternalEndpoint, 0)
	for rows.Next() {
		if ep, err := scanUpstreamRow(rows.Scan); err == nil {
			out = append(out, ep)
		}
	}
	return out
}

func (s *SQLiteStore) ListEndpoints() []ExternalEndpoint {
	rows, err := s.db.Query(`SELECT id, name, kind, protocol, base_url, api_key, models_json, health_check, disabled, labels_json, status, last_latency_ms, last_check_at, last_error, created_at FROM upstreams WHERE kind = ? ORDER BY created_at ASC`, UpstreamKindSelfHosted)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]ExternalEndpoint, 0)
	for rows.Next() {
		if ep, err := scanUpstreamRow(rows.Scan); err == nil {
			out = append(out, ep)
		}
	}
	return out
}

func (s *SQLiteStore) ListUpstreams() []config.UpstreamConfig {
	rows, err := s.db.Query(`SELECT id, name, kind, protocol, base_url, api_key, models_json, health_check, disabled, labels_json, status, last_latency_ms, last_check_at, last_error, created_at FROM upstreams WHERE kind = ? ORDER BY created_at ASC`, UpstreamKindCloudAPI)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]config.UpstreamConfig, 0)
	for rows.Next() {
		if ep, err := scanUpstreamRow(rows.Scan); err == nil {
			out = append(out, config.UpstreamConfig{
				Name:    ep.Name,
				BaseURL: ep.BaseURL,
				APIKey:  ep.APIKey,
				Models:  append([]string(nil), ep.Models...),
			})
		}
	}
	return out
}

func (s *SQLiteStore) GetEndpoint(idOrName string) (ExternalEndpoint, bool) {
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" {
		return ExternalEndpoint{}, false
	}
	row := s.db.QueryRow(`SELECT id, name, kind, protocol, base_url, api_key, models_json, health_check, disabled, labels_json, status, last_latency_ms, last_check_at, last_error, created_at FROM upstreams WHERE id = ? OR name = ? LIMIT 1`, idOrName, idOrName)
	ep, err := scanUpstreamRow(row.Scan)
	if err != nil {
		return ExternalEndpoint{}, false
	}
	return ep, true
}

func (s *SQLiteStore) SaveEndpoint(ep ExternalEndpoint) ExternalEndpoint {
	s.mu.Lock()
	defer s.mu.Unlock()

	ep = cloneEndpoint(ep)
	ep.Name = strings.TrimSpace(ep.Name)
	ep.BaseURL = strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
	if ep.Protocol == "" {
		ep.Protocol = "openai_http"
	}
	switch strings.ToLower(strings.TrimSpace(ep.Kind)) {
	case UpstreamKindCloudAPI:
		ep.Kind = UpstreamKindCloudAPI
		if ep.Status == "" {
			ep.Status = "online"
		}
	default:
		ep.Kind = UpstreamKindSelfHosted
		if !ep.HealthCheck {
			ep.HealthCheck = true
		}
		if ep.Status == "" {
			ep.Status = "unknown"
		}
	}

	if ep.Disabled {
		ep.Status = "disabled"
		ep.LastError = ""
		ep.LastLatencyMS = 0
	}

	var existing ExternalEndpoint
	found := false
	if ep.ID != "" {
		row := s.db.QueryRow(`SELECT id, name, kind, protocol, base_url, api_key, models_json, health_check, disabled, labels_json, status, last_latency_ms, last_check_at, last_error, created_at FROM upstreams WHERE id = ?`, ep.ID)
		if ex, err := scanUpstreamRow(row.Scan); err == nil {
			existing, found = ex, true
		}
	} else {
		row := s.db.QueryRow(`SELECT id, name, kind, protocol, base_url, api_key, models_json, health_check, disabled, labels_json, status, last_latency_ms, last_check_at, last_error, created_at FROM upstreams WHERE name = ? AND kind = ? LIMIT 1`, ep.Name, ep.Kind)
		if ex, err := scanUpstreamRow(row.Scan); err == nil {
			existing, found = ex, true
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if found {
		ep.ID = existing.ID
		if ep.CreatedAt == "" {
			ep.CreatedAt = existing.CreatedAt
		}
		if ep.APIKey == "" || strings.Contains(ep.APIKey, "****") {
			ep.APIKey = existing.APIKey
		}
	} else {
		if ep.ID == "" {
			prefix := "ep-"
			if ep.Kind == UpstreamKindCloudAPI {
				prefix = "up-"
			}
			ep.ID = prefix + shortRandID()
		}
		if ep.CreatedAt == "" {
			ep.CreatedAt = now
		}
	}

	modelsJSON, _ := json.Marshal(ep.Models)
	labelsJSON := []byte("{}")
	if len(ep.Labels) > 0 {
		labelsJSON, _ = json.Marshal(ep.Labels)
	}
	_, _ = s.db.Exec(
		`INSERT OR REPLACE INTO upstreams (id, name, kind, protocol, base_url, api_key, models_json, health_check, disabled, labels_json, status, last_latency_ms, last_check_at, last_error, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ep.ID, ep.Name, ep.Kind, ep.Protocol, ep.BaseURL, ep.APIKey, string(modelsJSON),
		boolToInt(ep.HealthCheck), boolToInt(ep.Disabled), string(labelsJSON), ep.Status, ep.LastLatencyMS,
		ep.LastCheckAt, ep.LastError, ep.CreatedAt,
	)
	return cloneEndpoint(ep)
}

func (s *SQLiteStore) AddUpstream(u config.UpstreamConfig) error {
	if strings.TrimSpace(u.Name) == "" || strings.TrimSpace(u.BaseURL) == "" {
		return fmt.Errorf("upstream name and base_url are required")
	}
	s.SaveEndpoint(ExternalEndpoint{
		Name:        u.Name,
		Kind:        UpstreamKindCloudAPI,
		Protocol:    "openai_http",
		BaseURL:     u.BaseURL,
		APIKey:      u.APIKey,
		Models:      u.Models,
		HealthCheck: false,
		Status:      "online",
	})
	return nil
}

func (s *SQLiteStore) UpdateEndpointHealth(id, status string, latencyMS int64, lastErr string, models []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	if len(models) > 0 {
		var existingModelsJSON string
		if err := s.db.QueryRow(`SELECT models_json FROM upstreams WHERE id = ?`, id).Scan(&existingModelsJSON); err == nil {
			var cur []string
			_ = json.Unmarshal([]byte(existingModelsJSON), &cur)
			if len(cur) == 0 {
				mJSON, _ := json.Marshal(models)
				_, _ = s.db.Exec(`UPDATE upstreams SET status = ?, last_latency_ms = ?, last_check_at = ?, last_error = ?, models_json = ? WHERE id = ?`,
					status, latencyMS, now, lastErr, string(mJSON), id)
				return
			}
		}
	}
	_, _ = s.db.Exec(`UPDATE upstreams SET status = ?, last_latency_ms = ?, last_check_at = ?, last_error = ? WHERE id = ?`,
		status, latencyMS, now, lastErr, id)
}

func (s *SQLiteStore) DeleteEndpoint(idOrName string) bool {
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" {
		return false
	}
	s.mu.Lock()
	res, err := s.db.Exec(`DELETE FROM upstreams WHERE id = ? OR name = ?`, idOrName, idOrName)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (s *SQLiteStore) DeleteUpstream(nameOrID string) bool {
	return s.DeleteEndpoint(nameOrID)
}

// --- Unified Services ---

func scanServiceRow(scan func(dest ...any) error) (UnifiedService, error) {
	var svc UnifiedService
	var enabledInt int
	var targetsJSON string
	err := scan(&svc.ID, &svc.Name, &svc.Description, &enabledInt, &targetsJSON, &svc.CreatedAt, &svc.UpdatedAt)
	if err != nil {
		return UnifiedService{}, err
	}
	svc.Enabled = enabledInt != 0
	if targetsJSON != "" {
		_ = json.Unmarshal([]byte(targetsJSON), &svc.Targets)
	}
	return svc, nil
}

func (s *SQLiteStore) ListServices() []UnifiedService {
	rows, err := s.db.Query(`SELECT id, name, description, enabled, targets_json, created_at, updated_at FROM services ORDER BY created_at ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]UnifiedService, 0)
	for rows.Next() {
		if svc, err := scanServiceRow(rows.Scan); err == nil {
			out = append(out, svc)
		}
	}
	return out
}

func (s *SQLiteStore) FindServiceByName(name string) (UnifiedService, bool) {
	row := s.db.QueryRow(`SELECT id, name, description, enabled, targets_json, created_at, updated_at FROM services WHERE name = ? LIMIT 1`, name)
	svc, err := scanServiceRow(row.Scan)
	if err != nil {
		return UnifiedService{}, false
	}
	return svc, true
}

func (s *SQLiteStore) SaveService(svc UnifiedService) UnifiedService {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc = cloneService(svc)
	now := time.Now().UTC().Format(time.RFC3339)

	var existing UnifiedService
	found := false
	if svc.ID != "" {
		row := s.db.QueryRow(`SELECT id, name, description, enabled, targets_json, created_at, updated_at FROM services WHERE id = ?`, svc.ID)
		if ex, err := scanServiceRow(row.Scan); err == nil {
			existing, found = ex, true
		}
	} else {
		row := s.db.QueryRow(`SELECT id, name, description, enabled, targets_json, created_at, updated_at FROM services WHERE name = ?`, svc.Name)
		if ex, err := scanServiceRow(row.Scan); err == nil {
			existing, found = ex, true
		}
	}

	if found {
		svc.ID = existing.ID
		if svc.CreatedAt == "" {
			svc.CreatedAt = existing.CreatedAt
		}
	} else {
		if svc.ID == "" {
			svc.ID = "svc-" + shortRandID()
		}
		if svc.CreatedAt == "" {
			svc.CreatedAt = now
		}
	}
	svc.UpdatedAt = now
	targetsJSON, _ := json.Marshal(svc.Targets)
	_, _ = s.db.Exec(
		`INSERT OR REPLACE INTO services (id, name, description, enabled, targets_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		svc.ID, svc.Name, svc.Description, boolToInt(svc.Enabled), string(targetsJSON), svc.CreatedAt, svc.UpdatedAt,
	)
	return cloneService(svc)
}

func (s *SQLiteStore) DeleteService(id string) bool {
	s.mu.Lock()
	res, err := s.db.Exec(`DELETE FROM services WHERE id = ?`, id)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}
