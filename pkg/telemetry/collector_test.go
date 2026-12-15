package telemetry

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNvidiaSMICollectorTimeoutStderrAndStaleCacheFallback(t *testing.T) {
	if got := resolveTimeout(0); got != 8*time.Second {
		t.Fatalf("expected default timeout 8s, got %s", got)
	}

	step := 0
	col := &nvidiaSMICollector{
		timeout: 50 * time.Millisecond,
		run: func(ctx context.Context) ([]byte, string, error) {
			step++
			switch step {
			case 1:
				return []byte("0, NVIDIA GeForce RTX 5060 Laptop GPU, 2048, 8192, 35, 52\n"), "", nil
			case 2:
				<-ctx.Done()
				return nil, "", ctx.Err()
			default:
				return nil, "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver.", errors.New("exit status 1")
			}
		},
	}

	// 1. Initial sample succeeds and populates lastGood snapshot.
	m1, err := col.Collect(context.Background())
	if err != nil || len(m1) != 1 || m1[0].VRAMTotalMB != 8192 {
		t.Fatalf("expected initial GPU sample, got err=%v metrics=%+v", err, m1)
	}

	// 2. Transient wake timeout returns cached GPU snapshot + clear power-saving timeout error.
	m2, err := col.Collect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "waking from power-saving state") {
		t.Fatalf("expected power-saving timeout message, got %v", err)
	}
	if len(m2) != 1 || m2[0].Name != "NVIDIA GeForce RTX 5060 Laptop GPU" {
		t.Fatalf("expected cached GPU snapshot on transient timeout, got %+v", m2)
	}

	// 3. Stderr is surfaced clearly, and after staleCacheMaxStreak failures cache is dropped.
	var lastMetrics []Metrics
	var lastErr error
	for i := 0; i < staleCacheMaxStreak+1; i++ {
		lastMetrics, lastErr = col.Collect(context.Background())
	}
	if lastErr == nil || !strings.Contains(lastErr.Error(), "couldn't communicate with the NVIDIA driver") {
		t.Fatalf("expected stderr diagnostic in error, got %v", lastErr)
	}
	if len(lastMetrics) != 0 {
		t.Fatalf("expected stale cache cleared after exceeding streak, got %+v", lastMetrics)
	}
}
