package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/logging"
)

func TestDownloadWeightHTTPRangeResumeAndProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("AILOOM-MODEL-WEIGHT-BLOCK-"), 4096) // ~106 KB
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	var sawRangeHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRangeHeader = r.Header.Get("Range")
		http.ServeContent(w, r, "demo.gguf", time.Now(), bytes.NewReader(payload))
	}))
	defer srv.Close()

	modelRoot := t.TempDir()
	logger, _ := logging.New("test-deployer", "", 50)
	defer logger.Close()
	dep := NewDeployer("node-dl-01", config.DockerConfig{ModelRoot: modelRoot}, config.K8sConfig{}, nil, logger)

	// Pre-populate half of the .part file to simulate an interrupted download before Agent restart
	half := len(payload) / 2
	partPath := filepath.Join(modelRoot, "demo-model.gguf.part")
	if err := os.WriteFile(partPath, payload[:half], 0600); err != nil {
		t.Fatal(err)
	}

	var stages []string
	out := dep.Deploy(context.Background(), "demo-model", srv.URL+"/demo.gguf", "vllm", wantSHA, nil, 0, 0, func(stage string, pct float32, msg string) {
		stages = append(stages, stage)
	})
	if out.Err != nil {
		t.Fatalf("deploy resume failed: %v", out.Err)
	}
	if !strings.HasPrefix(sawRangeHeader, "bytes=") {
		t.Fatalf("expected HTTP Range header for resume, got %q", sawRangeHeader)
	}

	finalPath := filepath.Join(modelRoot, "demo-model.gguf")
	gotBytes, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatalf("read finalized weight: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("resumed file content mismatch (got %d bytes, want %d)", len(gotBytes), len(payload))
	}
	if _, err := os.Stat(partPath); !os.IsNotExist(err) {
		t.Fatalf("expected .part file to be renamed away after completion")
	}
	if len(stages) < 2 {
		t.Fatalf("expected progress callbacks, got stages=%v", stages)
	}
}
