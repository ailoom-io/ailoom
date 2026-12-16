package hub

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	_ "modernc.org/sqlite"
)

const sqliteRequestLogMaxRows = 100000

// SQLiteStore 基于纯 Go SQLite（modernc.org/sqlite，零 CGO）实现 Store 与 RequestLogger。
// 所有表结构采用标准关系型 SQL（便于后续无缝迁往 PostgreSQL），并开启 WAL 模式保障并发读写。
type SQLiteStore struct {
	mu       sync.Mutex
	db       *sql.DB
	reqCount int64
}

var (
	_ Store         = (*SQLiteStore)(nil)
	_ RequestLogger = (*SQLiteStore)(nil)
)

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	username TEXT NOT NULL UNIQUE,
	role TEXT NOT NULL,
	password_salt TEXT NOT NULL,
	password_hash TEXT NOT NULL,
	must_change_password INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS api_keys (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	key_hash TEXT NOT NULL UNIQUE,
	key_prefix TEXT NOT NULL,
	key_last4 TEXT NOT NULL,
	qps_limit INTEGER NOT NULL DEFAULT 60,
	allowed_services_json TEXT NOT NULL DEFAULT '[]',
	request_count INTEGER NOT NULL DEFAULT 0,
	error_count INTEGER NOT NULL DEFAULT 0,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens INTEGER NOT NULL DEFAULT 0,
	last_used_at TEXT NOT NULL DEFAULT '',
	active INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS models (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	version TEXT NOT NULL,
	format TEXT NOT NULL,
	source_type TEXT NOT NULL DEFAULT '',
	source_url TEXT NOT NULL DEFAULT '',
	sha256 TEXT NOT NULL DEFAULT '',
	size_bytes INTEGER NOT NULL DEFAULT 0,
	file_name TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS deployments (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	model_id TEXT NOT NULL,
	status TEXT NOT NULL,
	data_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS upstreams (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	kind TEXT NOT NULL,
	protocol TEXT NOT NULL,
	base_url TEXT NOT NULL,
	api_key TEXT NOT NULL DEFAULT '',
	models_json TEXT NOT NULL DEFAULT '[]',
	health_check INTEGER NOT NULL DEFAULT 0,
	labels_json TEXT NOT NULL DEFAULT '{}',
	status TEXT NOT NULL DEFAULT 'online',
	last_latency_ms INTEGER NOT NULL DEFAULT 0,
	last_check_at TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS services (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	description TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	targets_json TEXT NOT NULL DEFAULT '[]',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS alerts (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	category TEXT NOT NULL,
	target TEXT NOT NULL,
	severity TEXT NOT NULL,
	status TEXT NOT NULL,
	message TEXT NOT NULL,
	count INTEGER NOT NULL DEFAULT 1,
	first_seen_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	acked_at TEXT NOT NULL DEFAULT '',
	resolved_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS request_logs (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL,
	timestamp TEXT NOT NULL,
	method TEXT NOT NULL,
	path TEXT NOT NULL,
	status INTEGER NOT NULL,
	latency_ms INTEGER NOT NULL,
	client_ip TEXT NOT NULL DEFAULT '',
	caller_type TEXT NOT NULL DEFAULT '',
	caller_name TEXT NOT NULL DEFAULT '',
	caller_id TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	service TEXT NOT NULL DEFAULT '',
	target TEXT NOT NULL DEFAULT '',
	stream INTEGER NOT NULL DEFAULT 0,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_reqlogs_status ON request_logs(status);
CREATE INDEX IF NOT EXISTS idx_reqlogs_model ON request_logs(model);
CREATE INDEX IF NOT EXISTS idx_reqlogs_caller ON request_logs(caller_name);
CREATE INDEX IF NOT EXISTS idx_reqlogs_path ON request_logs(path);
`

func NewSQLiteStore(dbPath, legacyStatePath, legacyAccessLogPath string, initialUpstreams []config.UpstreamConfig) (*SQLiteStore, error) {
	dsn := strings.TrimSpace(dbPath)
	if dsn == "" {
		dsn = ":memory:"
	}
	if dsn != ":memory:" && !strings.HasPrefix(dsn, "file:") {
		if err := os.MkdirAll(filepath.Dir(dsn), 0755); err != nil {
			return nil, fmt.Errorf("prepare sqlite dir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", dsn, err)
	}
	// 单连接串行写入 + WAL 模式，彻底避免 SQLITE_BUSY 锁冲突
	db.SetMaxOpenConns(1)
	if dsn != ":memory:" {
		_, _ = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000;`)
	}
	if _, err := db.Exec(sqliteSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema: %w", err)
	}

	st := &SQLiteStore{db: db}

	// 首次初始化为空库时，自动无损导入旧版 hub-state.json 与 access.jsonl
	if st.isCoreEmpty() && strings.TrimSpace(legacyStatePath) != "" {
		if _, statErr := os.Stat(legacyStatePath); statErr == nil {
			if legacy, err := NewStateStore(legacyStatePath, initialUpstreams); err == nil {
				st.importFromLegacyState(legacy)
			}
		}
	}
	if st.countTable("request_logs") == 0 && strings.TrimSpace(legacyAccessLogPath) != "" {
		if _, statErr := os.Stat(legacyAccessLogPath); statErr == nil {
			legacyLogs := NewRequestLogStore(legacyAccessLogPath, requestLogMaxEntries)
			items, _ := legacyLogs.Query(RequestLogFilter{Limit: requestLogMaxEntries})
			// 逆序写入，保持 seq 从旧到新递增
			for i := len(items) - 1; i >= 0; i-- {
				st.Record(items[i])
			}
		}
	}

	// 若仍无 cloud_api 上游，导入配置文件初始 upstreams
	if len(st.ListUpstreams()) == 0 && len(initialUpstreams) > 0 {
		for _, u := range initialUpstreams {
			_ = st.AddUpstream(u)
		}
	}
	return st, nil
}

func (s *SQLiteStore) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *SQLiteStore) countTable(table string) int {
	var n int
	_ = s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n)
	return n
}

func (s *SQLiteStore) isCoreEmpty() bool {
	return s.countTable("users") == 0 &&
		s.countTable("models") == 0 &&
		s.countTable("deployments") == 0 &&
		s.countTable("upstreams") == 0 &&
		s.countTable("services") == 0 &&
		s.countTable("api_keys") == 0
}

func (s *SQLiteStore) importFromLegacyState(legacy *StateStore) {
	for _, u := range legacy.ListUsers() {
		_, _ = s.db.Exec(
			`INSERT OR IGNORE INTO users (id, username, role, password_salt, password_hash, must_change_password, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			u.ID, u.Username, u.Role, u.PasswordSalt, u.PasswordHash, boolToInt(u.MustChangePassword), u.CreatedAt, u.UpdatedAt,
		)
	}
	for _, k := range legacy.ListAPIKeys() {
		scopeJSON, _ := json.Marshal(k.AllowedServices)
		if len(k.AllowedServices) == 0 {
			scopeJSON = []byte("[]")
		}
		_, _ = s.db.Exec(
			`INSERT OR IGNORE INTO api_keys (id, name, key_hash, key_prefix, key_last4, qps_limit, allowed_services_json, request_count, error_count, prompt_tokens, completion_tokens, total_tokens, last_used_at, active, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			k.ID, k.Name, k.KeyHash, k.KeyPrefix, k.KeyLast4, k.QPSLimit, string(scopeJSON),
			k.RequestCount, k.ErrorCount, k.PromptTokens, k.CompletionTokens, k.TotalTokens, k.LastUsedAt, boolToInt(k.Active), k.CreatedAt,
		)
	}
	for _, m := range legacy.ListModels() {
		s.AddModel(m)
	}
	for _, d := range legacy.ListDeployments() {
		s.AddDeployment(d)
	}
	for _, ep := range legacy.ListAllUpstreams() {
		s.SaveEndpoint(ep)
	}
	for _, svc := range legacy.ListServices() {
		s.SaveService(svc)
	}
	if alerts := legacy.ListAlerts(); len(alerts) > 0 {
		s.SaveAlerts(alerts)
	}
	if wh := legacy.GetAlertWebhookURL(); wh != "" {
		s.SetAlertWebhookURL(wh)
	}
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// --- Users & Admin Auth ---

func (s *SQLiteStore) EnsureInitialAdmin(username, password string, mustChange bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.countTable("users") > 0 {
		return false, nil
	}
	saltHex, hashHex, err := hashPassword(password)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = s.db.Exec(
		`INSERT INTO users (id, username, role, password_salt, password_hash, must_change_password, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"usr-"+shortRandID(), username, "admin", saltHex, hashHex, boolToInt(mustChange), now, now,
	)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *SQLiteStore) ListUsers() []UserRecord {
	rows, err := s.db.Query(`SELECT id, username, role, password_salt, password_hash, must_change_password, created_at, updated_at FROM users ORDER BY created_at ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]UserRecord, 0)
	for rows.Next() {
		var u UserRecord
		var mc int
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.PasswordSalt, &u.PasswordHash, &mc, &u.CreatedAt, &u.UpdatedAt); err == nil {
			u.MustChangePassword = mc != 0
			out = append(out, u)
		}
	}
	return out
}

func (s *SQLiteStore) FindUser(username string) (UserRecord, bool) {
	for _, u := range s.ListUsers() {
		if subtle.ConstantTimeCompare([]byte(u.Username), []byte(username)) == 1 {
			return u, true
		}
	}
	return UserRecord{}, false
}

func (s *SQLiteStore) VerifyUserPassword(username, password string) (UserRecord, bool) {
	u, ok := s.FindUser(username)
	if !ok {
		return UserRecord{}, false
	}
	if !verifyPasswordHash(password, u.PasswordSalt, u.PasswordHash) {
		return UserRecord{}, false
	}
	return u, true
}

func (s *SQLiteStore) UpdateUserPassword(username, newPassword string) error {
	saltHex, hashHex, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(
		`UPDATE users SET password_salt = ?, password_hash = ?, must_change_password = 0, updated_at = ? WHERE username = ?`,
		saltHex, hashHex, time.Now().UTC().Format(time.RFC3339), username,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("user %q not found", username)
	}
	return nil
}

// --- Dynamic Gateway API Keys ---

func scanAPIKeyRow(scan func(dest ...any) error) (APIKeyRecord, error) {
	var rec APIKeyRecord
	var scopeJSON string
	var activeInt int
	err := scan(
		&rec.ID, &rec.Name, &rec.KeyHash, &rec.KeyPrefix, &rec.KeyLast4,
		&rec.QPSLimit, &scopeJSON, &rec.RequestCount, &rec.ErrorCount,
		&rec.PromptTokens, &rec.CompletionTokens, &rec.TotalTokens,
		&rec.LastUsedAt, &activeInt, &rec.CreatedAt,
	)
	if err != nil {
		return APIKeyRecord{}, err
	}
	rec.Active = activeInt != 0
	if scopeJSON != "" && scopeJSON != "[]" {
		_ = json.Unmarshal([]byte(scopeJSON), &rec.AllowedServices)
	}
	return rec, nil
}

func (s *SQLiteStore) ListAPIKeys() []APIKeyRecord {
	rows, err := s.db.Query(`SELECT id, name, key_hash, key_prefix, key_last4, qps_limit, allowed_services_json, request_count, error_count, prompt_tokens, completion_tokens, total_tokens, last_used_at, active, created_at FROM api_keys ORDER BY created_at ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]APIKeyRecord, 0)
	for rows.Next() {
		if rec, err := scanAPIKeyRow(rows.Scan); err == nil {
			out = append(out, rec)
		}
	}
	return out
}

func (s *SQLiteStore) FindAPIKeyByHash(hash string) (APIKeyRecord, bool) {
	if hash == "" {
		return APIKeyRecord{}, false
	}
	row := s.db.QueryRow(`SELECT id, name, key_hash, key_prefix, key_last4, qps_limit, allowed_services_json, request_count, error_count, prompt_tokens, completion_tokens, total_tokens, last_used_at, active, created_at FROM api_keys WHERE key_hash = ? AND active = 1`, hash)
	rec, err := scanAPIKeyRow(row.Scan)
	if err != nil {
		return APIKeyRecord{}, false
	}
	if subtle.ConstantTimeCompare([]byte(rec.KeyHash), []byte(hash)) != 1 {
		return APIKeyRecord{}, false
	}
	return rec, true
}

func (s *SQLiteStore) CreateAPIKey(name string, qps int, allowedServices []string) (APIKeyRecord, string) {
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
	scopeJSON, _ := json.Marshal(cleanScope)
	if len(cleanScope) == 0 {
		scopeJSON = []byte("[]")
	}
	s.mu.Lock()
	_, _ = s.db.Exec(
		`INSERT INTO api_keys (id, name, key_hash, key_prefix, key_last4, qps_limit, allowed_services_json, active, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		rec.ID, rec.Name, rec.KeyHash, rec.KeyPrefix, rec.KeyLast4, rec.QPSLimit, string(scopeJSON), rec.CreatedAt,
	)
	s.mu.Unlock()
	return cloneAPIKey(rec), secret
}

func (s *SQLiteStore) RecordAPIKeyUsage(id string, failed bool, promptTokens, completionTokens, totalTokens int64) {
	if id == "" {
		return
	}
	errInc := int64(0)
	if failed {
		errInc = 1
	}
	if totalTokens <= 0 && promptTokens+completionTokens > 0 {
		totalTokens = promptTokens + completionTokens
	}
	s.mu.Lock()
	_, _ = s.db.Exec(
		`UPDATE api_keys SET request_count = request_count + 1, error_count = error_count + ?, prompt_tokens = prompt_tokens + ?, completion_tokens = completion_tokens + ?, total_tokens = total_tokens + ?, last_used_at = ? WHERE id = ?`,
		errInc, promptTokens, completionTokens, totalTokens, time.Now().UTC().Format(time.RFC3339), id,
	)
	s.mu.Unlock()
}

func (s *SQLiteStore) RevokeAPIKey(id string) bool {
	s.mu.Lock()
	res, err := s.db.Exec(`DELETE FROM api_keys WHERE id = ?`, id)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// --- Alerts & Settings ---

func (s *SQLiteStore) GetAlertWebhookURL() string {
	var val string
	_ = s.db.QueryRow(`SELECT value FROM settings WHERE key = 'alert_webhook_url'`).Scan(&val)
	return val
}

func (s *SQLiteStore) SetAlertWebhookURL(rawURL string) {
	s.mu.Lock()
	_, _ = s.db.Exec(`INSERT INTO settings (key, value) VALUES ('alert_webhook_url', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, strings.TrimSpace(rawURL))
	s.mu.Unlock()
}

func (s *SQLiteStore) ListAlerts() []Alert {
	rows, err := s.db.Query(`SELECT id, category, target, severity, status, message, count, first_seen_at, last_seen_at, acked_at, resolved_at FROM alerts ORDER BY seq ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]Alert, 0)
	for rows.Next() {
		var al Alert
		if err := rows.Scan(&al.ID, &al.Category, &al.Target, &al.Severity, &al.Status, &al.Message, &al.Count, &al.FirstSeenAt, &al.LastSeenAt, &al.AckedAt, &al.ResolvedAt); err == nil {
			out = append(out, al)
		}
	}
	return out
}

func (s *SQLiteStore) SaveAlerts(alerts []Alert) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	_, _ = tx.Exec(`DELETE FROM alerts`)
	stmt, err := tx.Prepare(`INSERT INTO alerts (id, category, target, severity, status, message, count, first_seen_at, last_seen_at, acked_at, resolved_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err == nil {
		for _, al := range alerts {
			_, _ = stmt.Exec(al.ID, al.Category, al.Target, al.Severity, al.Status, al.Message, al.Count, al.FirstSeenAt, al.LastSeenAt, al.AckedAt, al.ResolvedAt)
		}
		_ = stmt.Close()
	}
	_ = tx.Commit()
}

// --- Gateway Request Logs (SQLite) ---

func (s *SQLiteStore) Record(e RequestLogEntry) {
	if e.ID == "" {
		e.ID = "req-" + shortRandID()
	}
	if e.Timestamp == "" {
		e.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(
		`INSERT INTO request_logs (id, timestamp, method, path, status, latency_ms, client_ip, caller_type, caller_name, caller_id, model, service, target, stream, prompt_tokens, completion_tokens, total_tokens, error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.Timestamp, e.Method, e.Path, e.Status, e.LatencyMS, e.ClientIP,
		e.CallerType, e.CallerName, e.CallerID, e.Model, e.Service, e.Target,
		boolToInt(e.Stream), e.PromptTokens, e.CompletionTokens, e.TotalTokens, e.Error,
	)
	s.reqCount++
	if s.reqCount%500 == 0 {
		_, _ = s.db.Exec(`DELETE FROM request_logs WHERE seq NOT IN (SELECT seq FROM request_logs ORDER BY seq DESC LIMIT ?)`, sqliteRequestLogMaxRows)
	}
}

func (s *SQLiteStore) Query(f RequestLogFilter) ([]RequestLogEntry, int) {
	where := make([]string, 0, 5)
	args := make([]any, 0, 8)

	if p := strings.TrimSpace(f.Path); p != "" {
		where = append(where, "path = ?")
		args = append(args, p)
	}
	if m := strings.ToLower(strings.TrimSpace(f.Model)); m != "" {
		like := "%" + m + "%"
		where = append(where, "(LOWER(model) LIKE ? OR LOWER(service) LIKE ?)")
		args = append(args, like, like)
	}
	if c := strings.ToLower(strings.TrimSpace(f.Caller)); c != "" {
		like := "%" + c + "%"
		where = append(where, "(LOWER(caller_name) LIKE ? OR LOWER(caller_id) LIKE ? OR LOWER(caller_type) LIKE ?)")
		args = append(args, like, like, like)
	}
	if st := strings.ToLower(strings.TrimSpace(f.Status)); st != "" {
		switch st {
		case "ok":
			where = append(where, "status >= 200 AND status < 400")
		case "error":
			where = append(where, "status >= 400")
		case "4xx":
			where = append(where, "status >= 400 AND status < 500")
		case "5xx":
			where = append(where, "status >= 500")
		default:
			if code, err := strconv.Atoi(st); err == nil {
				where = append(where, "status = ?")
				args = append(args, code)
			}
		}
	}
	if q := strings.ToLower(strings.TrimSpace(f.Query)); q != "" {
		like := "%" + q + "%"
		where = append(where, "(LOWER(model) LIKE ? OR LOWER(service) LIKE ? OR LOWER(caller_name) LIKE ? OR LOWER(target) LIKE ? OR LOWER(error) LIKE ? OR LOWER(client_ip) LIKE ?)")
		args = append(args, like, like, like, like, like, like)
	}

	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	_ = s.db.QueryRow("SELECT COUNT(*) FROM request_logs"+whereSQL, args...).Scan(&total)

	limit := f.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.Query(
		`SELECT id, timestamp, method, path, status, latency_ms, client_ip, caller_type, caller_name, caller_id, model, service, target, stream, prompt_tokens, completion_tokens, total_tokens, error
		 FROM request_logs`+whereSQL+` ORDER BY seq DESC LIMIT ? OFFSET ?`,
		queryArgs...,
	)
	if err != nil {
		return []RequestLogEntry{}, total
	}
	defer rows.Close()

	out := make([]RequestLogEntry, 0, limit)
	for rows.Next() {
		var e RequestLogEntry
		var streamInt int
		if err := rows.Scan(
			&e.ID, &e.Timestamp, &e.Method, &e.Path, &e.Status, &e.LatencyMS, &e.ClientIP,
			&e.CallerType, &e.CallerName, &e.CallerID, &e.Model, &e.Service, &e.Target,
			&streamInt, &e.PromptTokens, &e.CompletionTokens, &e.TotalTokens, &e.Error,
		); err == nil {
			e.Stream = streamInt != 0
			out = append(out, e)
		}
	}
	return out, total
}
