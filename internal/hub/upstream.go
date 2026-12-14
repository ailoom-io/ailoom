package hub

import (
	"bytes"
	"net/http"
	"strings"
	"sync"

	"github.com/ailoom-io/ailoom/internal/config"
)

type upstreamRouter struct {
	mu         sync.RWMutex
	byModel    map[string]config.UpstreamConfig
	upstreams  []config.UpstreamConfig
	httpClient *http.Client
}

func newUpstreamRouter(cfgs []config.UpstreamConfig) *upstreamRouter {
	r := &upstreamRouter{
		httpClient: &http.Client{Timeout: 0}, // Streaming controlled by request context.
	}
	r.Reload(cfgs)
	return r
}

func (u *upstreamRouter) Reload(cfgs []config.UpstreamConfig) {
	byModel := make(map[string]config.UpstreamConfig)
	copied := make([]config.UpstreamConfig, len(cfgs))
	copy(copied, cfgs)
	for _, item := range copied {
		for _, m := range item.Models {
			byModel[m] = item
		}
	}
	u.mu.Lock()
	u.byModel = byModel
	u.upstreams = copied
	u.mu.Unlock()
}

func (u *upstreamRouter) List() []config.UpstreamConfig {
	u.mu.RLock()
	defer u.mu.RUnlock()
	out := make([]config.UpstreamConfig, len(u.upstreams))
	copy(out, u.upstreams)
	return out
}

func (u *upstreamRouter) ModelCount() int {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return len(u.byModel)
}

func (u *upstreamRouter) Match(modelID string) (config.UpstreamConfig, bool) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	cfg, ok := u.byModel[modelID]
	return cfg, ok
}

func (u *upstreamRouter) Forward(w http.ResponseWriter, r *http.Request, target config.UpstreamConfig, body []byte) {
	targetURL := strings.TrimRight(target.BaseURL, "/") + "/" + strings.TrimLeft(r.URL.Path, "/")
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "build upstream request: " + err.Error()})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if target.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+target.APIKey)
	} else if auth := r.Header.Get("Authorization"); auth != "" {
		req.Header.Set("Authorization", auth)
	}

	resp, err := u.httpClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream request failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}
