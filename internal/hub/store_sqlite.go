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

const (
	sqliteRequestLogMaxRows   = 100000
	sqliteLogBatchSize        = 100
	sqliteLogFlushInterval    = 500 * time.Millisecond
	sqliteLogChannelCapacity  = 4096
)

// SQLiteStore 基于纯 Go SQLite（modernc.org/sqlite，零 CGO）实现 Store 与 RequestLogger。
// 所有表结构采用标准关系型 SQL（便于后续无缝迁往 PostgreSQL），并开启 WAL 模式保障并发读写。
type SQLiteStore struct {
	mu       sync.Mutex
	db       *sql.DB
	reqCount int64

	logCh     chan RequestLogEntry
	flushReq  chan chan struct{}
	stopCh    chan struct{}
	writerWG  sync.WaitGroup
	closeOnce sync.Once

	quotaMu    sync.RWMutex
	statsLoc   *time.Location   // 统计与配额切分时区（默认 time.Local，即 Hub 服务器时区）
	dayUsage   map[string]int64 // "YYYY-MM-DD\x00keyID" -> total_tokens
	monthUsage map[string]int64 // "YYYY-MM\x00keyID" -> total_tokens
}

// SetLocation 设置统计归日与配额切分使用的时区（nil 回退到 time.Local），并刷新内存配额缓存。
func (s *SQLiteStore) SetLocation(loc *time.Location) {
	s.quotaMu.Lock()
	s.statsLoc = loc
	s.dayUsage = make(map[string]int64)
	s.monthUsage = make(map[string]int64)
	s.quotaMu.Unlock()
	s.preloadQuotaCache()
}

func (s *SQLiteStore) location() *time.Location {
	s.quotaMu.RLock()
	loc := s.statsLoc
	s.quotaMu.RUnlock()
	if loc != nil {
		return loc
	}
	return time.Local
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

CREATE TABLE IF NOT EXISTS admin_sessions (
	token_hash TEXT PRIMARY KEY,
	username TEXT NOT NULL,
	role TEXT NOT NULL,
	expires_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS api_keys (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	key_hash TEXT NOT NULL UNIQUE,
	key_prefix TEXT NOT NULL,
	key_last4 TEXT NOT NULL,
	qps_limit INTEGER NOT NULL DEFAULT 60,
	daily_token_limit INTEGER NOT NULL DEFAULT 0,
	monthly_token_limit INTEGER NOT NULL DEFAULT 0,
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
	disabled INTEGER NOT NULL DEFAULT 0,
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

CREATE TABLE IF NOT EXISTS enrollment_tokens (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	token_prefix TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT 'edge',
	max_uses INTEGER NOT NULL DEFAULT 1,
	used_count INTEGER NOT NULL DEFAULT 0,
	expires_at TEXT NOT NULL,
	created_at TEXT NOT NULL,
	last_used_at TEXT NOT NULL DEFAULT '',
	revoked INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS node_certs (
	serial_hex TEXT PRIMARY KEY,
	node_id TEXT NOT NULL,
	not_after TEXT NOT NULL DEFAULT '',
	revoked INTEGER NOT NULL DEFAULT 0,
	revoked_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS usage_daily (
	day TEXT NOT NULL,
	key_id TEXT NOT NULL DEFAULT '',
	key_name TEXT NOT NULL DEFAULT '',
	service TEXT NOT NULL DEFAULT '',
	requests INTEGER NOT NULL DEFAULT 0,
	errors INTEGER NOT NULL DEFAULT 0,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (day, key_id, service)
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
CREATE INDEX IF NOT EXISTS idx_reqlogs_caller_ts ON request_logs(caller_id, timestamp);
CREATE INDEX IF NOT EXISTS idx_node_certs_node ON node_certs(node_id);
CREATE INDEX IF NOT EXISTS idx_usage_daily_key_day ON usage_daily(key_id, day);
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

	st := &SQLiteStore{
		db:         db,
		logCh:      make(chan RequestLogEntry, sqliteLogChannelCapacity),
		flushReq:   make(chan chan struct{}, 16),
		stopCh:     make(chan struct{}),
		dayUsage:   make(map[string]int64),
		monthUsage: make(map[string]int64),
	}
	// 无损增量列迁移：兼容已存在的旧版 data/ailoom.db。
	st.ensureColumn("api_keys", "daily_token_limit", "INTEGER NOT NULL DEFAULT 0")
	st.ensureColumn("api_keys", "monthly_token_limit", "INTEGER NOT NULL DEFAULT 0")
	st.ensureColumn("upstreams", "disabled", "INTEGER NOT NULL DEFAULT 0")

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
	// 首次升级若 usage_daily 为空而 request_logs 已有历史记录，自动回填汇总表。
	if st.countTable("usage_daily") == 0 && st.countTable("request_logs") > 0 {
		st.backfillUsageDaily()
	}
	st.preloadQuotaCache()
	st.writerWG.Add(1)
	go st.runLogWriter()
	return st, nil
}

func (s *SQLiteStore) backfillUsageDaily() {
	loc := s.location()
	rows, err := s.db.Query(`
		SELECT timestamp, caller_id, caller_name, service, model, status, prompt_tokens, completion_tokens, total_tokens
		FROM request_logs
		WHERE path IN ('/v1/chat/completions', '/v1/completions', '/v1/embeddings', '/v1/rerank')
	`)
	if err != nil {
		return
	}
	type aggKey struct{ day, keyID, svc string }
	type aggVal struct {
		keyName                                     string
		reqs, errs, promptToks, compToks, totalToks int64
	}
	aggs := make(map[aggKey]*aggVal)
	for rows.Next() {
		var ts, kid, kname, svc, model string
		var status int
		var ptok, ctok, ttok int64
		if rows.Scan(&ts, &kid, &kname, &svc, &model, &status, &ptok, &ctok, &ttok) != nil {
			continue
		}
		day, _ := timestampDayMonth(ts, loc)
		if day == "" {
			continue
		}
		if svc == "" {
			svc = model
		}
		if svc == "" {
			svc = "(unknown)"
		}
		k := aggKey{day: day, keyID: kid, svc: svc}
		v, ok := aggs[k]
		if !ok {
			v = &aggVal{}
			aggs[k] = v
		}
		if kname != "" {
			v.keyName = kname
		}
		v.reqs++
		if status >= 400 {
			v.errs++
		}
		v.promptToks += ptok
		v.compToks += ctok
		v.totalToks += ttok
	}
	_ = rows.Close()
	if len(aggs) == 0 {
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	stmt, err := tx.Prepare(`
		INSERT OR IGNORE INTO usage_daily (day, key_id, key_name, service, requests, errors, prompt_tokens, completion_tokens, total_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		_ = tx.Rollback()
		return
	}
	for k, v := range aggs {
		_, _ = stmt.Exec(k.day, k.keyID, v.keyName, k.svc, v.reqs, v.errs, v.promptToks, v.compToks, v.totalToks)
	}
	_ = stmt.Close()
	_ = tx.Commit()
}

func (s *SQLiteStore) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		if s.stopCh != nil {
			close(s.stopCh)
			s.writerWG.Wait()
		}
		if s.db != nil {
			closeErr = s.db.Close()
		}
	})
	return closeErr
}

func (s *SQLiteStore) preloadQuotaCache() {
	now := time.Now().In(s.location())
	today := now.Format("2006-01-02")
	month := now.Format("2006-01")
	monthStart := month + "-01"

	s.quotaMu.Lock()
	defer s.quotaMu.Unlock()
	if rows, err := s.db.Query(`
		SELECT key_id,
		       COALESCE(SUM(CASE WHEN day = ? THEN total_tokens ELSE 0 END), 0),
		       COALESCE(SUM(total_tokens), 0)
		FROM usage_daily
		WHERE key_id != '' AND day >= ?
		GROUP BY key_id
	`, today, monthStart); err == nil {
		for rows.Next() {
			var kid string
			var dTok, mTok int64
			if rows.Scan(&kid, &dTok, &mTok) == nil {
				if dTok > 0 {
					s.dayUsage[today+"\x00"+kid] = dTok
				}
				if mTok > 0 {
					s.monthUsage[month+"\x00"+kid] = mTok
				}
			}
		}
		_ = rows.Close()
	}
}

func (s *SQLiteStore) ensureColumn(table, column, definition string) {
	rows, err := s.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil && name == column {
			return
		}
	}
	_, _ = s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition))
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
			`INSERT OR IGNORE INTO api_keys (id, name, key_hash, key_prefix, key_last4, qps_limit, daily_token_limit, monthly_token_limit, allowed_services_json, request_count, error_count, prompt_tokens, completion_tokens, total_tokens, last_used_at, active, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			k.ID, k.Name, k.KeyHash, k.KeyPrefix, k.KeyLast4, k.QPSLimit, k.DailyTokenLimit, k.MonthlyTokenLimit, string(scopeJSON),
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

func (s *SQLiteStore) SaveAdminSession(tokenHash, username, role string, expiresAt time.Time) {
	if tokenHash == "" {
		return
	}
	s.mu.Lock()
	_, _ = s.db.Exec(
		`INSERT INTO admin_sessions (token_hash, username, role, expires_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(token_hash) DO UPDATE SET username = excluded.username, role = excluded.role, expires_at = excluded.expires_at`,
		tokenHash, username, role, expiresAt.UTC().Format(time.RFC3339),
	)
	s.mu.Unlock()
}

func (s *SQLiteStore) FindAdminSession(tokenHash string) (AdminSessionRecord, bool) {
	if tokenHash == "" {
		return AdminSessionRecord{}, false
	}
	var rec AdminSessionRecord
	err := s.db.QueryRow(
		`SELECT token_hash, username, role, expires_at FROM admin_sessions WHERE token_hash = ?`,
		tokenHash,
	).Scan(&rec.TokenHash, &rec.Username, &rec.Role, &rec.ExpiresAt)
	if err != nil {
		return AdminSessionRecord{}, false
	}
	if subtle.ConstantTimeCompare([]byte(rec.TokenHash), []byte(tokenHash)) != 1 {
		return AdminSessionRecord{}, false
	}
	if exp, err := time.Parse(time.RFC3339, rec.ExpiresAt); err != nil || !time.Now().UTC().Before(exp) {
		return AdminSessionRecord{}, false
	}
	return rec, true
}

func (s *SQLiteStore) DeleteAdminSession(tokenHash string) {
	if tokenHash == "" {
		return
	}
	s.mu.Lock()
	_, _ = s.db.Exec(`DELETE FROM admin_sessions WHERE token_hash = ?`, tokenHash)
	s.mu.Unlock()
}

func (s *SQLiteStore) PruneExpiredAdminSessions(now time.Time) {
	s.mu.Lock()
	_, _ = s.db.Exec(`DELETE FROM admin_sessions WHERE expires_at <= ?`, now.UTC().Format(time.RFC3339))
	s.mu.Unlock()
}

// --- Dynamic Gateway API Keys ---

func scanAPIKeyRow(scan func(dest ...any) error) (APIKeyRecord, error) {
	var rec APIKeyRecord
	var scopeJSON string
	var activeInt int
	err := scan(
		&rec.ID, &rec.Name, &rec.KeyHash, &rec.KeyPrefix, &rec.KeyLast4,
		&rec.QPSLimit, &rec.DailyTokenLimit, &rec.MonthlyTokenLimit,
		&scopeJSON, &rec.RequestCount, &rec.ErrorCount,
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
	rows, err := s.db.Query(`SELECT id, name, key_hash, key_prefix, key_last4, qps_limit, daily_token_limit, monthly_token_limit, allowed_services_json, request_count, error_count, prompt_tokens, completion_tokens, total_tokens, last_used_at, active, created_at FROM api_keys ORDER BY created_at ASC`)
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
	row := s.db.QueryRow(`SELECT id, name, key_hash, key_prefix, key_last4, qps_limit, daily_token_limit, monthly_token_limit, allowed_services_json, request_count, error_count, prompt_tokens, completion_tokens, total_tokens, last_used_at, active, created_at FROM api_keys WHERE key_hash = ? AND active = 1`, hash)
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

func (s *SQLiteStore) UpdateAPIKeyLimits(id string, dailyTokenLimit, monthlyTokenLimit int64) bool {
	if dailyTokenLimit < 0 {
		dailyTokenLimit = 0
	}
	if monthlyTokenLimit < 0 {
		monthlyTokenLimit = 0
	}
	s.mu.Lock()
	res, err := s.db.Exec(`UPDATE api_keys SET daily_token_limit = ?, monthly_token_limit = ? WHERE id = ?`, dailyTokenLimit, monthlyTokenLimit, id)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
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

// --- Node Enrollment Tokens ---

func (s *SQLiteStore) ListEnrollmentTokens() []EnrollmentToken {
	rows, err := s.db.Query(`SELECT id, name, token_hash, token_prefix, role, max_uses, used_count, expires_at, created_at, last_used_at, revoked FROM enrollment_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]EnrollmentToken, 0)
	for rows.Next() {
		var tok EnrollmentToken
		var rev int
		if err := rows.Scan(&tok.ID, &tok.Name, &tok.TokenHash, &tok.TokenPrefix, &tok.Role, &tok.MaxUses, &tok.UsedCount, &tok.ExpiresAt, &tok.CreatedAt, &tok.LastUsedAt, &rev); err == nil {
			tok.Revoked = rev != 0
			out = append(out, tok)
		}
	}
	return out
}

func (s *SQLiteStore) CreateEnrollmentToken(name, role string, maxUses int, ttl time.Duration) (EnrollmentToken, string) {
	if strings.TrimSpace(name) == "" {
		name = "node-join"
	}
	role = normalizeNodeRole(role)
	if maxUses < 0 {
		maxUses = 1
	}
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	secret := "enr-" + longRandToken()
	now := time.Now().UTC()
	rec := EnrollmentToken{
		ID:          "enr-" + shortRandID(),
		Name:        strings.TrimSpace(name),
		TokenHash:   HashAPIKey(secret),
		TokenPrefix: secret[:10],
		Role:        role,
		MaxUses:     maxUses,
		UsedCount:   0,
		ExpiresAt:   now.Add(ttl).Format(time.RFC3339),
		CreatedAt:   now.Format(time.RFC3339),
	}
	s.mu.Lock()
	_, _ = s.db.Exec(
		`INSERT INTO enrollment_tokens (id, name, token_hash, token_prefix, role, max_uses, used_count, expires_at, created_at, last_used_at, revoked) VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, '', 0)`,
		rec.ID, rec.Name, rec.TokenHash, rec.TokenPrefix, rec.Role, rec.MaxUses, rec.ExpiresAt, rec.CreatedAt,
	)
	s.mu.Unlock()
	return rec, secret
}

func (s *SQLiteStore) ValidateEnrollmentToken(tokenHash string) (EnrollmentToken, error) {
	if tokenHash == "" {
		return EnrollmentToken{}, fmt.Errorf("enrollment token required")
	}
	var tok EnrollmentToken
	var rev int
	err := s.db.QueryRow(
		`SELECT id, name, token_hash, token_prefix, role, max_uses, used_count, expires_at, created_at, last_used_at, revoked FROM enrollment_tokens WHERE token_hash = ?`,
		tokenHash,
	).Scan(&tok.ID, &tok.Name, &tok.TokenHash, &tok.TokenPrefix, &tok.Role, &tok.MaxUses, &tok.UsedCount, &tok.ExpiresAt, &tok.CreatedAt, &tok.LastUsedAt, &rev)
	if err != nil {
		return EnrollmentToken{}, fmt.Errorf("invalid enrollment token")
	}
	tok.Revoked = rev != 0
	if subtle.ConstantTimeCompare([]byte(tok.TokenHash), []byte(tokenHash)) != 1 {
		return EnrollmentToken{}, fmt.Errorf("invalid enrollment token")
	}
	if tok.Revoked {
		return EnrollmentToken{}, fmt.Errorf("enrollment token has been revoked")
	}
	if exp, err := time.Parse(time.RFC3339, tok.ExpiresAt); err == nil && time.Now().UTC().After(exp) {
		return EnrollmentToken{}, fmt.Errorf("enrollment token has expired")
	}
	if tok.MaxUses > 0 && tok.UsedCount >= tok.MaxUses {
		return EnrollmentToken{}, fmt.Errorf("enrollment token usage limit reached")
	}
	return tok, nil
}

func (s *SQLiteStore) ConsumeEnrollmentToken(tokenHash string) (EnrollmentToken, error) {
	if tokenHash == "" {
		return EnrollmentToken{}, fmt.Errorf("enrollment token required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var tok EnrollmentToken
	var rev int
	err := s.db.QueryRow(
		`SELECT id, name, token_hash, token_prefix, role, max_uses, used_count, expires_at, created_at, last_used_at, revoked FROM enrollment_tokens WHERE token_hash = ?`,
		tokenHash,
	).Scan(&tok.ID, &tok.Name, &tok.TokenHash, &tok.TokenPrefix, &tok.Role, &tok.MaxUses, &tok.UsedCount, &tok.ExpiresAt, &tok.CreatedAt, &tok.LastUsedAt, &rev)
	if err != nil {
		return EnrollmentToken{}, fmt.Errorf("invalid enrollment token")
	}
	tok.Revoked = rev != 0
	if subtle.ConstantTimeCompare([]byte(tok.TokenHash), []byte(tokenHash)) != 1 {
		return EnrollmentToken{}, fmt.Errorf("invalid enrollment token")
	}
	if tok.Revoked {
		return EnrollmentToken{}, fmt.Errorf("enrollment token has been revoked")
	}
	now := time.Now().UTC()
	if exp, err := time.Parse(time.RFC3339, tok.ExpiresAt); err == nil && now.After(exp) {
		return EnrollmentToken{}, fmt.Errorf("enrollment token has expired")
	}
	if tok.MaxUses > 0 && tok.UsedCount >= tok.MaxUses {
		return EnrollmentToken{}, fmt.Errorf("enrollment token usage limit reached")
	}
	tok.UsedCount++
	tok.LastUsedAt = now.Format(time.RFC3339)
	_, _ = s.db.Exec(`UPDATE enrollment_tokens SET used_count = ?, last_used_at = ? WHERE id = ?`, tok.UsedCount, tok.LastUsedAt, tok.ID)
	return tok, nil
}

func (s *SQLiteStore) RevokeEnrollmentToken(id string) bool {
	s.mu.Lock()
	res, err := s.db.Exec(`DELETE FROM enrollment_tokens WHERE id = ?`, id)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// --- Node Client Certificates & Revocation ---

func (s *SQLiteStore) RecordNodeCert(rec NodeCertRecord) {
	rec.SerialHex = strings.ToLower(strings.TrimSpace(rec.SerialHex))
	if rec.SerialHex == "" {
		return
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	s.mu.Lock()
	_, _ = s.db.Exec(
		`INSERT INTO node_certs (serial_hex, node_id, not_after, revoked, revoked_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(serial_hex) DO UPDATE SET node_id = excluded.node_id, not_after = excluded.not_after, revoked = excluded.revoked, revoked_at = excluded.revoked_at`,
		rec.SerialHex, rec.NodeID, rec.NotAfter, boolToInt(rec.Revoked), rec.RevokedAt, rec.CreatedAt,
	)
	s.mu.Unlock()
}

func (s *SQLiteStore) IsCertRevoked(serialHex string) bool {
	serialHex = strings.ToLower(strings.TrimSpace(serialHex))
	if serialHex == "" {
		return false
	}
	var rev int
	if err := s.db.QueryRow(`SELECT revoked FROM node_certs WHERE serial_hex = ?`, serialHex).Scan(&rev); err != nil {
		return false
	}
	return rev != 0
}

func (s *SQLiteStore) RevokeNodeCerts(nodeID, extraSerialHex string) int {
	now := time.Now().UTC().Format(time.RFC3339)
	extraSerialHex = strings.ToLower(strings.TrimSpace(extraSerialHex))
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	if nodeID != "" {
		if res, err := s.db.Exec(`UPDATE node_certs SET revoked = 1, revoked_at = ? WHERE node_id = ? AND revoked = 0`, now, nodeID); err == nil {
			n, _ := res.RowsAffected()
			total += int(n)
		}
	}
	if extraSerialHex != "" {
		var existing int
		err := s.db.QueryRow(`SELECT revoked FROM node_certs WHERE serial_hex = ?`, extraSerialHex).Scan(&existing)
		if err != nil {
			_, _ = s.db.Exec(
				`INSERT INTO node_certs (serial_hex, node_id, not_after, revoked, revoked_at, created_at) VALUES (?, ?, '', 1, ?, ?)`,
				extraSerialHex, nodeID, now, now,
			)
			total++
		} else if existing == 0 {
			_, _ = s.db.Exec(`UPDATE node_certs SET revoked = 1, revoked_at = ? WHERE serial_hex = ?`, now, extraSerialHex)
			total++
		}
	}
	return total
}

func (s *SQLiteStore) ListNodeCerts() []NodeCertRecord {
	rows, err := s.db.Query(`SELECT serial_hex, node_id, not_after, revoked, revoked_at, created_at FROM node_certs ORDER BY created_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]NodeCertRecord, 0)
	for rows.Next() {
		var rec NodeCertRecord
		var rev int
		if rows.Scan(&rec.SerialHex, &rec.NodeID, &rec.NotAfter, &rev, &rec.RevokedAt, &rec.CreatedAt) == nil {
			rec.Revoked = rev != 0
			out = append(out, rec)
		}
	}
	return out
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

// --- Gateway Request Logs (SQLite Async Batched Writer + In-Memory Quota Cache) ---

func (s *SQLiteStore) Record(e RequestLogEntry) {
	if e.ID == "" {
		e.ID = "req-" + shortRandID()
	}
	if e.Timestamp == "" {
		e.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	// 同步更新内存配额缓存（微秒级无盘 I/O），保证高并发下的日/月额度拦截即时准确。
	if isInferencePath(e.Path) && e.CallerID != "" && e.TotalTokens > 0 {
		if day, month := timestampDayMonth(e.Timestamp, s.location()); day != "" {
			s.quotaMu.Lock()
			s.dayUsage[day+"\x00"+e.CallerID] += e.TotalTokens
			s.monthUsage[month+"\x00"+e.CallerID] += e.TotalTokens
			s.quotaMu.Unlock()
		}
	}
	if s.logCh == nil {
		s.writeLogBatch([]RequestLogEntry{e})
		return
	}
	select {
	case s.logCh <- e:
	default:
		// 极端洪峰缓冲满时降级直写，避免丢日志
		s.writeLogBatch([]RequestLogEntry{e})
	}
}

// Flush 阻塞直到异步写入队列中的所有日志已提交到 SQLite。
func (s *SQLiteStore) Flush() {
	if s.flushReq == nil {
		return
	}
	done := make(chan struct{})
	select {
	case s.flushReq <- done:
		select {
		case <-done:
		case <-s.stopCh:
		}
	case <-s.stopCh:
	}
}

func (s *SQLiteStore) runLogWriter() {
	defer s.writerWG.Done()
	ticker := time.NewTicker(sqliteLogFlushInterval)
	defer ticker.Stop()

	batch := make([]RequestLogEntry, 0, sqliteLogBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.writeLogBatch(batch)
		batch = batch[:0]
	}

	for {
		select {
		case e := <-s.logCh:
			batch = append(batch, e)
			if len(batch) >= sqliteLogBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case done := <-s.flushReq:
			for {
				select {
				case e := <-s.logCh:
					batch = append(batch, e)
				default:
					flush()
					close(done)
					goto nextLoop
				}
			}
		case <-s.stopCh:
			for {
				select {
				case e := <-s.logCh:
					batch = append(batch, e)
				default:
					flush()
					return
				}
			}
		}
	nextLoop:
	}
}

func (s *SQLiteStore) writeLogBatch(batch []RequestLogEntry) {
	if len(batch) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	insLog, err1 := tx.Prepare(`INSERT INTO request_logs (id, timestamp, method, path, status, latency_ms, client_ip, caller_type, caller_name, caller_id, model, service, target, stream, prompt_tokens, completion_tokens, total_tokens, error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	insDaily, err2 := tx.Prepare(`INSERT INTO usage_daily (day, key_id, key_name, service, requests, errors, prompt_tokens, completion_tokens, total_tokens)
		 VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?)
		 ON CONFLICT(day, key_id, service) DO UPDATE SET
		   key_name = CASE WHEN excluded.key_name != '' THEN excluded.key_name ELSE usage_daily.key_name END,
		   requests = usage_daily.requests + 1,
		   errors = usage_daily.errors + excluded.errors,
		   prompt_tokens = usage_daily.prompt_tokens + excluded.prompt_tokens,
		   completion_tokens = usage_daily.completion_tokens + excluded.completion_tokens,
		   total_tokens = usage_daily.total_tokens + excluded.total_tokens`)
	if err1 != nil || err2 != nil {
		if insLog != nil {
			_ = insLog.Close()
		}
		if insDaily != nil {
			_ = insDaily.Close()
		}
		_ = tx.Rollback()
		return
	}
	prevCount := s.reqCount
	for _, e := range batch {
		_, _ = insLog.Exec(
			e.ID, e.Timestamp, e.Method, e.Path, e.Status, e.LatencyMS, e.ClientIP,
			e.CallerType, e.CallerName, e.CallerID, e.Model, e.Service, e.Target,
			boolToInt(e.Stream), e.PromptTokens, e.CompletionTokens, e.TotalTokens, e.Error,
		)
		if isInferencePath(e.Path) {
			day, _ := timestampDayMonth(e.Timestamp, s.location())
			if day == "" {
				continue
			}
			svc := e.Service
			if svc == "" {
				svc = e.Model
			}
			if svc == "" {
				svc = "(unknown)"
			}
			errInc := int64(0)
			if e.Status >= 400 {
				errInc = 1
			}
			_, _ = insDaily.Exec(day, e.CallerID, e.CallerName, svc, errInc, e.PromptTokens, e.CompletionTokens, e.TotalTokens)
		}
		s.reqCount++
	}
	_ = insLog.Close()
	_ = insDaily.Close()
	if s.reqCount/500 > prevCount/500 {
		_, _ = tx.Exec(`DELETE FROM request_logs WHERE seq NOT IN (SELECT seq FROM request_logs ORDER BY seq DESC LIMIT ?)`, sqliteRequestLogMaxRows)
	}
	_ = tx.Commit()
}

func (s *SQLiteStore) Query(f RequestLogFilter) ([]RequestLogEntry, int) {
	s.Flush()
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

func (s *SQLiteStore) KeyTokenUsageSince(keyID, sinceRFC3339 string) int64 {
	if keyID == "" {
		return 0
	}
	loc := s.location()
	sinceDay, _ := timestampDayMonth(sinceRFC3339, loc)
	if sinceDay == "" {
		sinceDay = sinceRFC3339
	}
	now := time.Now().In(loc)
	today := now.Format("2006-01-02")
	month := now.Format("2006-01")
	monthStart := month + "-01"

	// 热点路径直接命中内存计数器（O(1)，零 SQLite 锁竞争）
	if sinceDay == today {
		s.quotaMu.RLock()
		v := s.dayUsage[today+"\x00"+keyID]
		s.quotaMu.RUnlock()
		return v
	}
	if sinceDay == monthStart {
		s.quotaMu.RLock()
		v := s.monthUsage[month+"\x00"+keyID]
		s.quotaMu.RUnlock()
		return v
	}

	s.Flush()
	var sum sql.NullInt64
	_ = s.db.QueryRow(
		`SELECT COALESCE(SUM(total_tokens), 0) FROM usage_daily WHERE key_id = ? AND day >= ?`,
		keyID, sinceDay,
	).Scan(&sum)
	return sum.Int64
}

func (s *SQLiteStore) UsageSummary(days int, keyID string) UsageReport {
	s.Flush()
	days = normalizeUsageDays(days)
	keyID = strings.TrimSpace(keyID)
	loc := s.location()
	now := time.Now().In(loc)
	sinceDate := now.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	todayDay := now.Format("2006-01-02")
	monthStartDay := now.Format("2006-01") + "-01"

	dailyMap := make(map[string]*UsageDailyPoint, days)
	for i := days - 1; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		dailyMap[d] = &UsageDailyPoint{Date: d}
	}
	keyMap := make(map[string]*UsageKeyStat)
	svcMap := make(map[string]*UsageServiceStat)

	var totalReqs, totalErrs, totalToks int64
	keyFilterSQL := ""
	var keyFilterArgs []any
	if keyID != "" {
		keyFilterSQL = " AND key_id = ?"
		keyFilterArgs = []any{keyID}
	}

	// 1. 每日趋势（直接查持久化汇总表 usage_daily，不受 request_logs 裁剪影响）
	dailyArgs := append([]any{sinceDate}, keyFilterArgs...)
	if rows, err := s.db.Query(`
		SELECT day,
		       COALESCE(SUM(requests), 0),
		       COALESCE(SUM(errors), 0),
		       COALESCE(SUM(total_tokens), 0)
		FROM usage_daily
		WHERE day >= ?`+keyFilterSQL+`
		GROUP BY day
	`, dailyArgs...); err == nil {
		for rows.Next() {
			var day string
			var reqs, errs, toks int64
			if rows.Scan(&day, &reqs, &errs, &toks) == nil {
				if dp, ok := dailyMap[day]; ok {
					dp.Requests = reqs
					dp.Errors = errs
					dp.TotalTokens = toks
				}
				totalReqs += reqs
				totalErrs += errs
				totalToks += toks
			}
		}
		_ = rows.Close()
	}

	// 2. 按 API Key 汇总周期用量 + 当日/当月 Token 消耗
	keyArgs := append([]any{sinceDate, sinceDate, sinceDate, todayDay, monthStartDay, sinceDate, monthStartDay}, keyFilterArgs...)
	if rows, err := s.db.Query(`
		SELECT key_id,
		       MAX(key_name) AS name,
		       COALESCE(SUM(CASE WHEN day >= ? THEN requests ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN day >= ? THEN errors ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN day >= ? THEN total_tokens ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN day = ? THEN total_tokens ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN day >= ? THEN total_tokens ELSE 0 END), 0)
		FROM usage_daily
		WHERE key_id != '' AND (day >= ? OR day >= ?)`+keyFilterSQL+`
		GROUP BY key_id
	`, keyArgs...); err == nil {
		for rows.Next() {
			var ks UsageKeyStat
			if rows.Scan(&ks.KeyID, &ks.KeyName, &ks.Requests, &ks.Errors, &ks.TotalTokens, &ks.DailyTokens, &ks.MonthlyTokens) == nil {
				cp := ks
				keyMap[ks.KeyID] = &cp
			}
		}
		_ = rows.Close()
	}

	// 3. 按服务/模型汇总
	svcArgs := append([]any{sinceDate}, keyFilterArgs...)
	if rows, err := s.db.Query(`
		SELECT service,
		       COALESCE(SUM(requests), 0),
		       COALESCE(SUM(errors), 0),
		       COALESCE(SUM(total_tokens), 0)
		FROM usage_daily
		WHERE day >= ?`+keyFilterSQL+`
		GROUP BY service
	`, svcArgs...); err == nil {
		for rows.Next() {
			var ss UsageServiceStat
			if rows.Scan(&ss.Service, &ss.Requests, &ss.Errors, &ss.TotalTokens) == nil {
				cp := ss
				svcMap[ss.Service] = &cp
			}
		}
		_ = rows.Close()
	}

	report := buildUsageReport(days, totalReqs, totalErrs, totalToks, dailyMap, keyMap, svcMap)
	report.Timezone = formatLocationLabel(loc, now)
	return report
}
