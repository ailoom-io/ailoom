package hub

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ailoom-io/ailoom/internal/logging"
	"github.com/ailoom-io/ailoom/internal/protocol"
)

const (
	metricsSampleInterval   = 15 * time.Second // 采样周期
	metricsHistoryPoints    = 120              // 15s × 120 = 最近 30 分钟
	latencyWindowSize       = 500              // 时延环形窗口长度
	defaultLatencySLAMillis = 5000             // 推理首字延迟（TTFT）P95 默认 SLA（5s）
	gpuOverloadPercent      = 90.0             // GPU 过载阈值
	gpuOverloadStreak       = 3                // 连续 3 个采样点超阈值才告警
	latencySLASampleMin     = 20               // 少于该样本数不做 SLA 判定
)

// nodeSample 是一个采样点上单个节点的聚合指标。
type nodeSample struct {
	GPUUtil     float64 `json:"gpu_util"`
	VRAMUsedMB  uint64  `json:"vram_used_mb"`
	VRAMTotalMB uint64  `json:"vram_total_mb"`
	Inflight    int64   `json:"inflight"`
}

type metricSample struct {
	TS    int64                 `json:"ts"`
	Nodes map[string]nodeSample `json:"nodes"`
}

// latencySample 记录一次推理调用的端到端耗时（流式请求为整个流的时长）。
type latencySample struct {
	TS     int64  `json:"ts"`
	Model  string `json:"model"`
	Target string `json:"target"` // node:<id> 或 endpoint:<name>
	Millis int64  `json:"millis"`
	OK     bool   `json:"ok"`
}

type latencySummary struct {
	Samples  int   `json:"samples"`
	P50      int64 `json:"p50_ms"`
	P95      int64 `json:"p95_ms"`
	P99      int64 `json:"p99_ms"`
	Avg      int64 `json:"avg_ms"`
	SLAMs    int64 `json:"sla_ms"`
	Breached bool  `json:"sla_breached"`
}

type nodeSeries struct {
	NodeID     string    `json:"node_id"`
	GPUUtil    []float64 `json:"gpu_util"`     // -1 表示该采样点节点不在线
	Inflight   []int64   `json:"inflight"`     // -1 同上
	VRAMUsedMB []int64   `json:"vram_used_mb"` // -1 同上
}

type metricSeries struct {
	Timestamps []int64      `json:"timestamps"`
	Nodes      []nodeSeries `json:"nodes"`
}

type metricKPIs struct {
	OnlineNodes     int     `json:"online_nodes"`
	AvgGPUUtil      float64 `json:"avg_gpu_util"`
	VRAMUsedMB      uint64  `json:"vram_used_mb"`
	VRAMTotalMB     uint64  `json:"vram_total_mb"`
	Inflight        int64   `json:"inflight"`
	LatencyP50      int64   `json:"latency_p50_ms"`
	LatencyP95      int64   `json:"latency_p95_ms"`
	LatencySamples  int     `json:"latency_samples"`
	FiringAlerts    int     `json:"firing_alerts"`
	EndpointsOnline int     `json:"endpoints_online"`
	EndpointsTotal  int     `json:"endpoints_total"`
}

type metricsSnapshot struct {
	SampledAt         string         `json:"sampled_at"`
	SampleIntervalSec int            `json:"sample_interval_sec"`
	SampleCount       int            `json:"sample_count"`
	KPIs              metricKPIs     `json:"kpis"`
	Series            metricSeries   `json:"series"`
	Latency           latencySummary `json:"latency"`
}

// MetricsCollector 用内存环形结构维护节点资源曲线与推理时延窗口，
// 并在采样时评估 GPU 过载 / 时延 SLA 两类告警。
type MetricsCollector struct {
	mu       sync.Mutex
	registry *Registry
	store    Store
	alerts   *AlertManager
	logger   *logging.Logger

	samples   []metricSample
	latencies []latencySample
	overload  map[string]int // nodeID → 连续过载采样次数
	slaMs     int64          // TTFT P95 告警阈值（ms），<=0 关闭
	slaFiring bool
}

func NewMetricsCollector(registry *Registry, store Store, alerts *AlertManager, logger *logging.Logger, slaMs ...int64) *MetricsCollector {
	limit := int64(defaultLatencySLAMillis)
	if len(slaMs) > 0 {
		limit = slaMs[0]
	}
	return &MetricsCollector{
		registry: registry,
		store:    store,
		alerts:   alerts,
		logger:   logger,
		overload: make(map[string]int),
		slaMs:    limit,
	}
}

// Run 启动周期采样与告警评估，随 Hub 上下文退出。
func (m *MetricsCollector) Run(ctx context.Context) {
	m.collect()
	ticker := time.NewTicker(metricsSampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.collect()
			m.evaluateGPUOverload()
			m.evaluateLatencySLA()
		}
	}
}

// SampleNow 立即采一次节点快照（用于节点刚上线或首次上报 GPU 时立即刷新曲线）。
func (m *MetricsCollector) SampleNow() {
	m.collect()
}

func (m *MetricsCollector) collect() {
	nodes := m.registry.List()
	sample := metricSample{
		TS:    time.Now().UnixMilli(),
		Nodes: make(map[string]nodeSample, len(nodes)),
	}
	for _, info := range nodes {
		util, used, total := gpuTotals(info)
		sample.Nodes[info.NodeID] = nodeSample{
			GPUUtil:     util,
			VRAMUsedMB:  used,
			VRAMTotalMB: total,
			Inflight:    info.ActiveInferences,
		}
	}
	m.mu.Lock()
	m.samples = append(m.samples, sample)
	if len(m.samples) > metricsHistoryPoints {
		m.samples = m.samples[len(m.samples)-metricsHistoryPoints:]
	}
	m.mu.Unlock()
}

// RecordLatency 追加一次推理耗时样本（derived P95 由快照计算）。
func (m *MetricsCollector) RecordLatency(model, target string, millis int64, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latencies = append(m.latencies, latencySample{
		TS:     time.Now().UnixMilli(),
		Model:  model,
		Target: target,
		Millis: millis,
		OK:     ok,
	})
	if len(m.latencies) > latencyWindowSize {
		m.latencies = m.latencies[len(m.latencies)-latencyWindowSize:]
	}
}

func (m *MetricsCollector) evaluateGPUOverload() {
	m.mu.Lock()
	var latest metricSample
	if len(m.samples) > 0 {
		latest = m.samples[len(m.samples)-1]
	}
	type fire struct {
		node   string
		streak int
	}
	var fires []fire
	var resolves []string
	for nodeID := range m.overload {
		if _, online := latest.Nodes[nodeID]; !online {
			delete(m.overload, nodeID)
			resolves = append(resolves, nodeID)
		}
	}
	for nodeID, s := range latest.Nodes {
		if s.GPUUtil >= gpuOverloadPercent {
			m.overload[nodeID]++
			if m.overload[nodeID] == gpuOverloadStreak {
				fires = append(fires, fire{node: nodeID, streak: m.overload[nodeID]})
			}
			continue
		}
		if m.overload[nodeID] > 0 {
			m.overload[nodeID] = 0
			resolves = append(resolves, nodeID)
		}
	}
	m.mu.Unlock()

	for _, f := range fires {
		m.alerts.Raise(AlertGPUOverload, f.node, "warning",
			fmt.Sprintf("node %s GPU utilization >= %.0f%% for %d consecutive samples", f.node, gpuOverloadPercent, f.streak))
	}
	for _, nodeID := range resolves {
		m.alerts.Resolve(AlertGPUOverload, nodeID)
	}
}

func (m *MetricsCollector) evaluateLatencySLA() {
	if m.slaMs <= 0 {
		if m.slaFiring {
			m.slaFiring = false
			m.alerts.Resolve(AlertLatencySLA, "cluster")
		}
		return
	}
	summary := m.LatencySummary()
	if summary.Samples < latencySLASampleMin {
		return
	}
	if summary.P95 > m.slaMs {
		// 仅在状态首次越限时触发一次告警，避免持续超限时每 15s 重复 refire 刷屏。
		if !m.slaFiring {
			m.slaFiring = true
			m.alerts.Raise(AlertLatencySLA, "cluster", "warning",
				fmt.Sprintf("inference TTFT P95 latency %dms exceeds SLA %dms (%d samples)", summary.P95, m.slaMs, summary.Samples))
		}
		return
	}
	if m.slaFiring {
		m.slaFiring = false
		m.alerts.Resolve(AlertLatencySLA, "cluster")
	}
}

func (m *MetricsCollector) LatencySummary() latencySummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	return latencySummaryLocked(m.latencies, m.slaMs)
}

func latencySummaryLocked(samples []latencySample, slaMs int64) latencySummary {
	summary := latencySummary{Samples: len(samples), SLAMs: slaMs}
	if len(samples) == 0 {
		return summary
	}
	values := make([]int64, 0, len(samples))
	var sum int64
	for _, s := range samples {
		values = append(values, s.Millis)
		sum += s.Millis
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	summary.P50 = percentile(values, 50)
	summary.P95 = percentile(values, 95)
	summary.P99 = percentile(values, 99)
	summary.Avg = sum / int64(len(values))
	summary.Breached = slaMs > 0 && summary.Samples >= latencySLASampleMin && summary.P95 > slaMs
	return summary
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p / 100.0)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// Snapshot 生成前端所需的曲线、KPI 与时延分位数。
func (m *MetricsCollector) Snapshot() metricsSnapshot {
	m.mu.Lock()
	samples := make([]metricSample, len(m.samples))
	copy(samples, m.samples)
	latency := latencySummaryLocked(m.latencies, m.slaMs)
	m.mu.Unlock()

	snapshot := metricsSnapshot{
		SampledAt:         time.Now().UTC().Format(time.RFC3339),
		SampleIntervalSec: int(metricsSampleInterval / time.Second),
		SampleCount:       len(samples),
		Latency:           latency,
	}
	snapshot.Series.Timestamps = make([]int64, 0, len(samples))
	nodeIDs := make(map[string]struct{})
	for _, s := range samples {
		snapshot.Series.Timestamps = append(snapshot.Series.Timestamps, s.TS)
		for id := range s.Nodes {
			nodeIDs[id] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(nodeIDs))
	for id := range nodeIDs {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)

	for _, id := range ordered {
		series := nodeSeries{
			NodeID:     id,
			GPUUtil:    make([]float64, len(samples)),
			Inflight:   make([]int64, len(samples)),
			VRAMUsedMB: make([]int64, len(samples)),
		}
		for i, s := range samples {
			n, ok := s.Nodes[id]
			if !ok {
				series.GPUUtil[i] = -1
				series.Inflight[i] = -1
				series.VRAMUsedMB[i] = -1
				continue
			}
			series.GPUUtil[i] = n.GPUUtil
			series.Inflight[i] = n.Inflight
			series.VRAMUsedMB[i] = int64(n.VRAMUsedMB)
		}
		snapshot.Series.Nodes = append(snapshot.Series.Nodes, series)
	}

	// KPI 取最后一个采样点（实时值），时延取滚动窗口分位数。
	online := m.registry.List()
	snapshot.KPIs.OnlineNodes = len(online)
	var utilSum float64
	var utilCount int
	for _, info := range online {
		util, used, total := gpuTotals(info)
		if len(info.GPUs) > 0 {
			utilSum += util
			utilCount++
		}
		snapshot.KPIs.VRAMUsedMB += used
		snapshot.KPIs.VRAMTotalMB += total
		snapshot.KPIs.Inflight += info.ActiveInferences
	}
	if utilCount > 0 {
		snapshot.KPIs.AvgGPUUtil = utilSum / float64(utilCount)
	}
	snapshot.KPIs.LatencyP50 = latency.P50
	snapshot.KPIs.LatencyP95 = latency.P95
	snapshot.KPIs.LatencySamples = latency.Samples
	snapshot.KPIs.FiringAlerts = m.alerts.Counts()["firing"]
	for _, ep := range m.store.ListEndpoints() {
		snapshot.KPIs.EndpointsTotal++
		if ep.Status == "online" {
			snapshot.KPIs.EndpointsOnline++
		}
	}
	return snapshot
}

func gpuTotals(info protocol.NodeInfo) (avgUtil float64, usedMB, totalMB uint64) {
	for _, g := range info.GPUs {
		avgUtil += float64(g.UtilizationPercent)
		usedMB += g.VRAMUsedMB
		totalMB += g.VRAMTotalMB
	}
	if len(info.GPUs) > 0 {
		avgUtil /= float64(len(info.GPUs))
	}
	return avgUtil, usedMB, totalMB
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	writeJSON(w, http.StatusOK, s.metrics.Snapshot())
}

func promEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return strings.ReplaceAll(s, "\n", `\n`)
}

// handlePrometheusMetrics 以标准 Prometheus 文本格式暴露集群与 API Key 指标（GET /metrics）。
func (s *Server) handlePrometheusMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	snap := s.metrics.Snapshot()
	nodes := s.registry.List()
	keys := s.store.ListAPIKeys()

	var b strings.Builder
	b.WriteString("# HELP ailoom_nodes_online Number of online compute nodes.\n")
	b.WriteString("# TYPE ailoom_nodes_online gauge\n")
	fmt.Fprintf(&b, "ailoom_nodes_online %d\n", snap.KPIs.OnlineNodes)

	totalGPUs := 0
	for _, n := range nodes {
		totalGPUs += len(n.GPUs)
	}
	b.WriteString("# HELP ailoom_accelerators_total Total authorized GPUs/NPUs across online nodes.\n")
	b.WriteString("# TYPE ailoom_accelerators_total gauge\n")
	fmt.Fprintf(&b, "ailoom_accelerators_total %d\n", totalGPUs)

	b.WriteString("# HELP ailoom_node_gpu_utilization_percent Average GPU utilization per node.\n")
	b.WriteString("# TYPE ailoom_node_gpu_utilization_percent gauge\n")
	b.WriteString("# HELP ailoom_node_vram_used_bytes VRAM used in bytes per node.\n")
	b.WriteString("# TYPE ailoom_node_vram_used_bytes gauge\n")
	b.WriteString("# HELP ailoom_node_inflight_requests Active inference requests per node.\n")
	b.WriteString("# TYPE ailoom_node_inflight_requests gauge\n")
	for _, n := range nodes {
		util, usedMB, _ := gpuTotals(n)
		lbl := promEscape(n.NodeID)
		fmt.Fprintf(&b, "ailoom_node_gpu_utilization_percent{node=%q} %.2f\n", lbl, util)
		fmt.Fprintf(&b, "ailoom_node_vram_used_bytes{node=%q} %d\n", lbl, usedMB*1024*1024)
		fmt.Fprintf(&b, "ailoom_node_inflight_requests{node=%q} %d\n", lbl, n.ActiveInferences)
	}

	b.WriteString("# HELP ailoom_inference_latency_ms Inference latency percentiles in milliseconds.\n")
	b.WriteString("# TYPE ailoom_inference_latency_ms gauge\n")
	fmt.Fprintf(&b, "ailoom_inference_latency_ms{quantile=\"0.5\"} %d\n", snap.Latency.P50)
	fmt.Fprintf(&b, "ailoom_inference_latency_ms{quantile=\"0.95\"} %d\n", snap.Latency.P95)
	fmt.Fprintf(&b, "ailoom_inference_latency_ms{quantile=\"0.99\"} %d\n", snap.Latency.P99)

	b.WriteString("# HELP ailoom_alerts_firing Currently firing alerts count.\n")
	b.WriteString("# TYPE ailoom_alerts_firing gauge\n")
	fmt.Fprintf(&b, "ailoom_alerts_firing %d\n", snap.KPIs.FiringAlerts)

	b.WriteString("# HELP ailoom_apikey_requests_total Total inference requests per API key.\n")
	b.WriteString("# TYPE ailoom_apikey_requests_total counter\n")
	b.WriteString("# HELP ailoom_apikey_errors_total Total failed inference requests per API key.\n")
	b.WriteString("# TYPE ailoom_apikey_errors_total counter\n")
	b.WriteString("# HELP ailoom_apikey_tokens_total Total tokens consumed per API key.\n")
	b.WriteString("# TYPE ailoom_apikey_tokens_total counter\n")
	for _, k := range keys {
		idLbl := promEscape(k.ID)
		nameLbl := promEscape(k.Name)
		fmt.Fprintf(&b, "ailoom_apikey_requests_total{key_id=%q,name=%q} %d\n", idLbl, nameLbl, k.RequestCount)
		fmt.Fprintf(&b, "ailoom_apikey_errors_total{key_id=%q,name=%q} %d\n", idLbl, nameLbl, k.ErrorCount)
		fmt.Fprintf(&b, "ailoom_apikey_tokens_total{key_id=%q,name=%q} %d\n", idLbl, nameLbl, k.TotalTokens)
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}
