package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	requestLogMaxEntries = 2000
	ctxKeyRequestLogMeta = ctxKeyType(2)
)

// requestLogMeta 在单次请求生命周期内透传模型名、流式标记等推理上下文，避免中间件重复读取请求体。
type requestLogMeta struct {
	Model  string
	Stream bool
}

func requestLogMetaFromContext(ctx context.Context) *requestLogMeta {
	meta, _ := ctx.Value(ctxKeyRequestLogMeta).(*requestLogMeta)
	return meta
}

// RequestLogEntry 记录单次 /v1/* 网关访问的结构化元数据（默认不落盘聊天正文）。
type RequestLogEntry struct {
	ID               string `json:"id"`
	Timestamp        string `json:"timestamp"`
	Method           string `json:"method"`
	Path             string `json:"path"`
	Status           int    `json:"status"`
	LatencyMS        int64  `json:"latency_ms"`
	ClientIP         string `json:"client_ip"`
	CallerType       string `json:"caller_type"` // api_key | admin | root_key | anonymous
	CallerName       string `json:"caller_name"`
	CallerID         string `json:"caller_id,omitempty"`
	Model            string `json:"model,omitempty"`
	Service          string `json:"service,omitempty"`
	Target           string `json:"target,omitempty"`
	Stream           bool   `json:"stream,omitempty"`
	PromptTokens     int64  `json:"prompt_tokens,omitempty"`
	CompletionTokens int64  `json:"completion_tokens,omitempty"`
	TotalTokens      int64  `json:"total_tokens,omitempty"`
	Error            string `json:"error,omitempty"`
}

// RequestLogFilter 定义访问日志的多条件查询过滤器。
type RequestLogFilter struct {
	Model  string
	Caller string
	Status string // "" | ok | error | 4xx | 5xx | exact code (e.g. 403)
	Path   string
	Query  string
	Limit  int
	Offset int
}

// UsageDailyPoint 表示按天汇总的请求与 Token 消耗。
type UsageDailyPoint struct {
	Date        string `json:"date"` // YYYY-MM-DD (UTC)
	Requests    int64  `json:"requests"`
	Errors      int64  `json:"errors"`
	TotalTokens int64  `json:"total_tokens"`
}

// UsageKeyStat 表示按 API Key 汇总的周期用量与当日/当月消耗。
type UsageKeyStat struct {
	KeyID         string `json:"key_id"`
	KeyName       string `json:"key_name"`
	Requests      int64  `json:"requests"`
	Errors        int64  `json:"errors"`
	TotalTokens   int64  `json:"total_tokens"`
	DailyTokens   int64  `json:"daily_tokens"`
	MonthlyTokens int64  `json:"monthly_tokens"`
}

// UsageServiceStat 表示按服务/模型汇总的周期用量。
type UsageServiceStat struct {
	Service     string `json:"service"`
	Requests    int64  `json:"requests"`
	Errors      int64  `json:"errors"`
	TotalTokens int64  `json:"total_tokens"`
}

// UsageReport 汇总近 N 天的每日趋势、按 Key 与按服务维度消耗。
type UsageReport struct {
	Days         int                `json:"days"`
	TotalReqs    int64              `json:"total_requests"`
	TotalErrors  int64              `json:"total_errors"`
	TotalTokens  int64              `json:"total_tokens"`
	Daily        []UsageDailyPoint  `json:"daily"`
	ByKey        []UsageKeyStat     `json:"by_key"`
	ByService    []UsageServiceStat `json:"by_service"`
}

// RequestLogger 抽象网关请求访问日志的写入与多维查询接口（支持 SQLite 与 JSONL 两种实现）。
type RequestLogger interface {
	Record(e RequestLogEntry)
	Query(f RequestLogFilter) (items []RequestLogEntry, total int)
	KeyTokenUsageSince(keyID, sinceRFC3339 string) int64
	UsageSummary(days int, keyID string) UsageReport
}

var _ RequestLogger = (*RequestLogStore)(nil)

// RequestLogStore 用内存环形队列（最新在前，上限 2000 条）+ 独立 JSONL 追加文件持久化网关访问记录。
type RequestLogStore struct {
	mu       sync.RWMutex
	filePath string
	capacity int
	entries  []RequestLogEntry
}

func NewRequestLogStore(filePath string, capacity int) *RequestLogStore {
	if capacity <= 0 {
		capacity = requestLogMaxEntries
	}
	st := &RequestLogStore{
		filePath: strings.TrimSpace(filePath),
		capacity: capacity,
		entries:  make([]RequestLogEntry, 0, 128),
	}
	if st.filePath != "" {
		st.loadTail()
	}
	return st
}

func (r *RequestLogStore) loadTail() {
	f, err := os.Open(r.filePath)
	if err != nil {
		return
	}
	defer f.Close()

	var loaded []RequestLogEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var e RequestLogEntry
		if err := json.Unmarshal([]byte(line), &e); err == nil && e.Timestamp != "" {
			loaded = append(loaded, e)
		}
	}
	if len(loaded) > r.capacity {
		loaded = loaded[len(loaded)-r.capacity:]
	}
	// 倒序存储（最新在前）
	r.entries = make([]RequestLogEntry, len(loaded))
	for i := range loaded {
		r.entries[i] = loaded[len(loaded)-1-i]
	}
}

func (r *RequestLogStore) Record(e RequestLogEntry) {
	if e.ID == "" {
		e.ID = "req-" + shortRandID()
	}
	if e.Timestamp == "" {
		e.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	r.mu.Lock()
	r.entries = append([]RequestLogEntry{e}, r.entries...)
	if len(r.entries) > r.capacity {
		r.entries = r.entries[:r.capacity]
	}
	path := r.filePath
	r.mu.Unlock()

	if path != "" {
		if raw, err := json.Marshal(e); err == nil {
			_ = os.MkdirAll(filepath.Dir(path), 0755)
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
				_, _ = f.Write(append(raw, '\n'))
				_ = f.Close()
			}
		}
	}
}

func (r *RequestLogStore) Query(f RequestLogFilter) (items []RequestLogEntry, total int) {
	modelQ := strings.ToLower(strings.TrimSpace(f.Model))
	callerQ := strings.ToLower(strings.TrimSpace(f.Caller))
	statusQ := strings.ToLower(strings.TrimSpace(f.Status))
	pathQ := strings.TrimSpace(f.Path)
	freeQ := strings.ToLower(strings.TrimSpace(f.Query))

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

	r.mu.RLock()
	defer r.mu.RUnlock()

	matched := make([]RequestLogEntry, 0, limit)
	for _, e := range r.entries {
		if !matchRequestLog(e, modelQ, callerQ, statusQ, pathQ, freeQ) {
			continue
		}
		total++
		if total > offset && len(matched) < limit {
			matched = append(matched, e)
		}
	}
	return matched, total
}

func matchRequestLog(e RequestLogEntry, modelQ, callerQ, statusQ, pathQ, freeQ string) bool {
	if pathQ != "" && e.Path != pathQ {
		return false
	}
	if modelQ != "" {
		if !strings.Contains(strings.ToLower(e.Model), modelQ) && !strings.Contains(strings.ToLower(e.Service), modelQ) {
			return false
		}
	}
	if callerQ != "" {
		if !strings.Contains(strings.ToLower(e.CallerName), callerQ) &&
			!strings.Contains(strings.ToLower(e.CallerID), callerQ) &&
			!strings.Contains(strings.ToLower(e.CallerType), callerQ) {
			return false
		}
	}
	if statusQ != "" {
		switch statusQ {
		case "ok":
			if e.Status < 200 || e.Status >= 400 {
				return false
			}
		case "error":
			if e.Status < 400 {
				return false
			}
		case "4xx":
			if e.Status < 400 || e.Status >= 500 {
				return false
			}
		case "5xx":
			if e.Status < 500 {
				return false
			}
		default:
			if code, err := strconv.Atoi(statusQ); err == nil && e.Status != code {
				return false
			}
		}
	}
	if freeQ != "" {
		hay := strings.ToLower(strings.Join([]string{
			e.Model, e.Service, e.CallerName, e.CallerID, e.Target, e.Path, e.ClientIP, e.Error,
		}, " "))
		if !strings.Contains(hay, freeQ) {
			return false
		}
	}
	return true
}

func extractErrorSummary(status int, tail []byte) string {
	if status < 400 || len(tail) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(tail, &obj); err == nil {
		if msg, ok := obj["error"].(string); ok && msg != "" {
			return trimSummary(msg, 200)
		}
		if errObj, ok := obj["error"].(map[string]any); ok {
			if msg, ok := errObj["message"].(string); ok && msg != "" {
				return trimSummary(msg, 200)
			}
		}
	}
	return trimSummary(strings.TrimSpace(string(tail)), 200)
}

func trimSummary(s string, max int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func (r *RequestLogStore) KeyTokenUsageSince(keyID, sinceRFC3339 string) int64 {
	if keyID == "" {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var sum int64
	for _, e := range r.entries {
		if e.CallerID == keyID && e.Timestamp >= sinceRFC3339 {
			sum += e.TotalTokens
		}
	}
	return sum
}

func (r *RequestLogStore) UsageSummary(days int, keyID string) UsageReport {
	days = normalizeUsageDays(days)
	keyID = strings.TrimSpace(keyID)
	now := time.Now().UTC()
	sinceDate := now.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	sinceTS := sinceDate + "T00:00:00Z"
	todayPrefix := now.Format("2006-01-02")
	monthPrefix := now.Format("2006-01")

	dailyMap := make(map[string]*UsageDailyPoint, days)
	for i := days - 1; i >= 0; i-- {
		d := now.AddDate(0, 0, -i).Format("2006-01-02")
		dailyMap[d] = &UsageDailyPoint{Date: d}
	}
	keyMap := make(map[string]*UsageKeyStat)
	svcMap := make(map[string]*UsageServiceStat)

	var totalReqs, totalErrs, totalToks int64
	r.mu.RLock()
	for _, e := range r.entries {
		if !isInferencePath(e.Path) {
			continue
		}
		if keyID != "" && e.CallerID != keyID {
			continue
		}
		if e.CallerID != "" {
			ks, ok := keyMap[e.CallerID]
			if !ok {
				ks = &UsageKeyStat{KeyID: e.CallerID, KeyName: e.CallerName}
				keyMap[e.CallerID] = ks
			}
			if strings.HasPrefix(e.Timestamp, todayPrefix) {
				ks.DailyTokens += e.TotalTokens
			}
			if strings.HasPrefix(e.Timestamp, monthPrefix) {
				ks.MonthlyTokens += e.TotalTokens
			}
		}
		if e.Timestamp < sinceTS {
			continue
		}
		totalReqs++
		if e.Status >= 400 {
			totalErrs++
		}
		totalToks += e.TotalTokens

		if len(e.Timestamp) >= 10 {
			if dp, ok := dailyMap[e.Timestamp[:10]]; ok {
				dp.Requests++
				if e.Status >= 400 {
					dp.Errors++
				}
				dp.TotalTokens += e.TotalTokens
			}
		}
		if e.CallerID != "" {
			ks := keyMap[e.CallerID]
			ks.Requests++
			if e.Status >= 400 {
				ks.Errors++
			}
			ks.TotalTokens += e.TotalTokens
		}
		svcName := e.Service
		if svcName == "" {
			svcName = e.Model
		}
		if svcName == "" {
			svcName = "(unknown)"
		}
		ss, ok := svcMap[svcName]
		if !ok {
			ss = &UsageServiceStat{Service: svcName}
			svcMap[svcName] = ss
		}
		ss.Requests++
		if e.Status >= 400 {
			ss.Errors++
		}
		ss.TotalTokens += e.TotalTokens
	}
	r.mu.RUnlock()

	return buildUsageReport(days, totalReqs, totalErrs, totalToks, dailyMap, keyMap, svcMap)
}

func normalizeUsageDays(days int) int {
	if days <= 0 {
		return 7
	}
	if days > 90 {
		return 90
	}
	return days
}

func buildUsageReport(
	days int,
	totalReqs, totalErrs, totalToks int64,
	dailyMap map[string]*UsageDailyPoint,
	keyMap map[string]*UsageKeyStat,
	svcMap map[string]*UsageServiceStat,
) UsageReport {
	daily := make([]UsageDailyPoint, 0, len(dailyMap))
	for _, p := range dailyMap {
		daily = append(daily, *p)
	}
	sort.Slice(daily, func(i, j int) bool { return daily[i].Date < daily[j].Date })

	byKey := make([]UsageKeyStat, 0, len(keyMap))
	for _, k := range keyMap {
		byKey = append(byKey, *k)
	}
	sort.Slice(byKey, func(i, j int) bool {
		if byKey[i].TotalTokens != byKey[j].TotalTokens {
			return byKey[i].TotalTokens > byKey[j].TotalTokens
		}
		return byKey[i].Requests > byKey[j].Requests
	})

	bySvc := make([]UsageServiceStat, 0, len(svcMap))
	for _, s := range svcMap {
		bySvc = append(bySvc, *s)
	}
	sort.Slice(bySvc, func(i, j int) bool {
		if bySvc[i].TotalTokens != bySvc[j].TotalTokens {
			return bySvc[i].TotalTokens > bySvc[j].TotalTokens
		}
		return bySvc[i].Requests > bySvc[j].Requests
	})

	return UsageReport{
		Days:        days,
		TotalReqs:   totalReqs,
		TotalErrors: totalErrs,
		TotalTokens: totalToks,
		Daily:       daily,
		ByKey:       byKey,
		ByService:   bySvc,
	}
}

func (s *Server) handleUsageAnalytics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	keyID := strings.TrimSpace(r.URL.Query().Get("key_id"))
	report := s.reqLogs.UsageSummary(days, keyID)
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleRequestLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	if limit <= 0 {
		limit = 20
	}
	items, total := s.reqLogs.Query(RequestLogFilter{
		Model:  q.Get("model"),
		Caller: q.Get("caller"),
		Status: q.Get("status"),
		Path:   q.Get("path"),
		Query:  q.Get("q"),
		Limit:  limit,
		Offset: offset,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"logs":   items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}
