package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultTimeoutSec   = 8
	staleCacheMaxStreak = 4
	staleCacheMaxAge    = 2 * time.Minute
)

// Metrics represents a single accelerator's runtime telemetry (GPU, NPU, TPU, Apple Silicon, or custom hardware).
type Metrics struct {
	Index              int     `json:"index"`
	Name               string  `json:"name"`
	VRAMUsedMB         uint64  `json:"vram_used_mb"`
	VRAMTotalMB        uint64  `json:"vram_total_mb"`
	UtilizationPercent float32 `json:"utilization_percent"`
	TemperatureC       float32 `json:"temperature_c"`
}

// Config configures a pluggable hardware/accelerator telemetry collector on an edge agent.
type Config struct {
	Driver     string            `json:"driver"` // "auto" | "nvidia_smi" | "exec_json" | "http_json" | custom driver
	Command    []string          `json:"command,omitempty"`
	Endpoint   string            `json:"endpoint,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	Options    map[string]string `json:"options,omitempty"`
}

// Collector retrieves accelerator metrics (GPU, NPU, TPU, Apple Silicon, or custom hardware).
type Collector interface {
	Collect(ctx context.Context) ([]Metrics, error)
}

// Factory creates a Collector from configuration.
type Factory func(cfg Config) (Collector, error)

var (
	regMu     sync.RWMutex
	factories = map[string]Factory{}
)

// Register registers a custom telemetry driver by name so downstream projects
// can plug in proprietary GPU/NPU/domain hardware collectors without modifying core.
func Register(driver string, f Factory) {
	if driver == "" || f == nil {
		panic("telemetry: driver and factory must be non-empty")
	}
	regMu.Lock()
	defer regMu.Unlock()
	factories[driver] = f
}

// New builds a Collector for the given config.
func New(cfg Config) (Collector, error) {
	driver := cfg.Driver
	if driver == "" {
		driver = "auto"
	}
	regMu.RLock()
	f, ok := factories[driver]
	regMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("telemetry: unknown driver %q", driver)
	}
	return f(cfg)
}

func init() {
	Register("auto", func(cfg Config) (Collector, error) {
		if _, err := exec.LookPath("nvidia-smi"); err == nil {
			return newNvidiaSMICollector(resolveTimeout(cfg.TimeoutSec)), nil
		}
		return &noopCollector{}, nil
	})
	Register("noop", func(_ Config) (Collector, error) {
		return &noopCollector{}, nil
	})
	Register("nvidia_smi", func(cfg Config) (Collector, error) {
		return newNvidiaSMICollector(resolveTimeout(cfg.TimeoutSec)), nil
	})
	Register("exec_json", func(cfg Config) (Collector, error) {
		if len(cfg.Command) == 0 || cfg.Command[0] == "" {
			return nil, fmt.Errorf("telemetry exec_json: command is required")
		}
		return &execJSONCollector{
			command: cfg.Command,
			timeout: resolveTimeout(cfg.TimeoutSec),
		}, nil
	})
	Register("http_json", func(cfg Config) (Collector, error) {
		if cfg.Endpoint == "" {
			return nil, fmt.Errorf("telemetry http_json: endpoint is required")
		}
		return &httpJSONCollector{
			endpoint: cfg.Endpoint,
			client:   &http.Client{Timeout: resolveTimeout(cfg.TimeoutSec)},
		}, nil
	})
}

func resolveTimeout(sec int) time.Duration {
	if sec <= 0 {
		return defaultTimeoutSec * time.Second
	}
	return time.Duration(sec) * time.Second
}

type noopCollector struct{}

func (c *noopCollector) Collect(_ context.Context) ([]Metrics, error) {
	return nil, nil
}

// nvidiaSMICollector parses standard nvidia-smi CSV output without cgo/NVML dependencies,
// and retains the last valid GPU snapshot across transient dGPU wake timeouts.
type nvidiaSMICollector struct {
	timeout time.Duration
	run     func(ctx context.Context) ([]byte, string, error)

	mu         sync.Mutex
	lastGood   []Metrics
	lastGoodAt time.Time
	failStreak int
}

func newNvidiaSMICollector(timeout time.Duration) *nvidiaSMICollector {
	return &nvidiaSMICollector{
		timeout: timeout,
		run: func(ctx context.Context) ([]byte, string, error) {
			cmd := exec.CommandContext(ctx,
				"nvidia-smi",
				"--query-gpu=index,name,memory.used,memory.total,utilization.gpu,temperature.gpu",
				"--format=csv,noheader,nounits",
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			return stdout.Bytes(), strings.TrimSpace(stderr.String()), err
		},
	}
}

func formatExecError(bin string, timeout time.Duration, runCtxErr error, err error, stderr string) error {
	if errors.Is(runCtxErr, context.DeadlineExceeded) {
		return fmt.Errorf("%s timed out after %s (GPU may be waking from power-saving state)", bin, timeout)
	}
	if stderr != "" {
		firstLine := stderr
		if idx := strings.IndexAny(firstLine, "\r\n"); idx >= 0 {
			firstLine = strings.TrimSpace(firstLine[:idx])
		}
		if firstLine != "" {
			return fmt.Errorf("%s failed (%v): %s", bin, err, firstLine)
		}
	}
	return fmt.Errorf("%s failed: %w", bin, err)
}

func (c *nvidiaSMICollector) Collect(ctx context.Context) ([]Metrics, error) {
	runCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	out, stderr, err := c.run(runCtx)
	if err != nil {
		wrapped := formatExecError("nvidia-smi", c.timeout, runCtx.Err(), err, stderr)
		c.mu.Lock()
		c.failStreak++
		var fallback []Metrics
		if len(c.lastGood) > 0 && c.failStreak <= staleCacheMaxStreak && time.Since(c.lastGoodAt) <= staleCacheMaxAge {
			fallback = append([]Metrics(nil), c.lastGood...)
		}
		c.mu.Unlock()
		return fallback, wrapped
	}

	parsed := parseNvidiaCSV(string(out))
	c.mu.Lock()
	c.failStreak = 0
	c.lastGood = append([]Metrics(nil), parsed...)
	c.lastGoodAt = time.Now()
	c.mu.Unlock()
	return parsed, nil
}

func parseNvidiaCSV(raw string) []Metrics {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	res := make([]Metrics, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 6 {
			continue
		}
		idx, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
		used, _ := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 64)
		total, _ := strconv.ParseUint(strings.TrimSpace(parts[3]), 10, 64)
		util, _ := strconv.ParseFloat(strings.TrimSpace(parts[4]), 32)
		temp, _ := strconv.ParseFloat(strings.TrimSpace(parts[5]), 32)
		res = append(res, Metrics{
			Index:              idx,
			Name:               strings.TrimSpace(parts[1]),
			VRAMUsedMB:         used,
			VRAMTotalMB:        total,
			UtilizationPercent: float32(util),
			TemperatureC:       float32(temp),
		})
	}
	return res
}

// execJSONCollector executes any local command/script (ROCm, Ascend NPU, Apple Silicon, etc.)
// that prints a JSON array of Metrics to stdout.
type execJSONCollector struct {
	command []string
	timeout time.Duration
}

func (c *execJSONCollector) Collect(ctx context.Context) ([]Metrics, error) {
	runCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, c.command[0], c.command[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, formatExecError(c.command[0], c.timeout, runCtx.Err(), err, strings.TrimSpace(stderr.String()))
	}
	var metrics []Metrics
	if err := json.Unmarshal(stdout.Bytes(), &metrics); err != nil {
		return nil, fmt.Errorf("parse exec_json telemetry: %w", err)
	}
	return metrics, nil
}

// httpJSONCollector polls a local HTTP endpoint returning a JSON array of Metrics.
type httpJSONCollector struct {
	endpoint string
	client   *http.Client
}

func (c *httpJSONCollector) Collect(ctx context.Context) ([]Metrics, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telemetry endpoint returned HTTP %d", resp.StatusCode)
	}
	var metrics []Metrics
	if err := json.NewDecoder(resp.Body).Decode(&metrics); err != nil {
		return nil, fmt.Errorf("decode http_json telemetry: %w", err)
	}
	return metrics, nil
}
