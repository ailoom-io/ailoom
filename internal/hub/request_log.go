package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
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

// RequestLogger 抽象网关请求访问日志的写入与多维查询接口（支持 SQLite 与 JSONL 两种实现）。
type RequestLogger interface {
	Record(e RequestLogEntry)
	Query(f RequestLogFilter) (items []RequestLogEntry, total int)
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
