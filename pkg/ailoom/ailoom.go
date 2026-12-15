// Package ailoom exposes the public Go SDK facade for embedding and extending
// AILoom Hub and Agent in downstream applications.
package ailoom

import (
	"context"
	"net/http"

	"github.com/ailoom-io/ailoom/internal/agent"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/hub"
	"github.com/ailoom-io/ailoom/pkg/extension"
)

type (
	AuthConfig      = config.AuthConfig
	UpstreamConfig  = config.UpstreamConfig
	HubConfig       = config.HubConfig
	AIBackendConfig = config.AIBackendConfig
	DockerConfig    = config.DockerConfig
	K8sConfig       = config.K8sConfig
	ParamRule       = config.ParamRule
	ActionConfig    = config.ActionConfig
	AgentConfig     = config.AgentConfig
)

// Hub wraps the AILoom cloud control plane and unified gateway.
type Hub struct {
	srv *hub.Server
}

// Agent wraps the AILoom edge node outbound tunnel client.
type Agent struct {
	ag *agent.Agent
}

func LoadHubConfig(path string) (*HubConfig, error) {
	return config.LoadHubConfig(path)
}

func LoadAgentConfig(path string) (*AgentConfig, error) {
	return config.LoadAgentConfig(path)
}

func NewHub(cfg *HubConfig) (*Hub, error) {
	srv, err := hub.New(cfg)
	if err != nil {
		return nil, err
	}
	return &Hub{srv: srv}, nil
}

func (h *Hub) Run(ctx context.Context) error {
	return h.srv.Run(ctx)
}

func (h *Hub) GRPCAddr() string {
	return h.srv.GRPCAddr()
}

func (h *Hub) HTTPAddr() string {
	return h.srv.HTTPAddr()
}

func (h *Hub) AdminAddr() string {
	return h.srv.AdminAddr()
}

// UseExtension registers a third-party backend and/or Web UI extension on this Hub.
func (h *Hub) UseExtension(ext extension.HubExtension) error {
	return h.srv.UseExtension(ext)
}

// RegisterHTTPRoute mounts a custom HTTP handler directly on Hub's unified server.
func (h *Hub) RegisterHTTPRoute(pattern string, handler http.Handler) {
	h.srv.RegisterHTTPRoute(pattern, handler)
}

// RegisterWebModule mounts a static Web UI module at /ext/<id>/ and adds it to Hub's nav bar.
func (h *Hub) RegisterWebModule(mod extension.WebModule) error {
	return h.srv.RegisterWebModule(mod)
}

func NewAgent(cfg *AgentConfig) (*Agent, error) {
	ag, err := agent.New(cfg)
	if err != nil {
		return nil, err
	}
	return &Agent{ag: ag}, nil
}

func (a *Agent) Run(ctx context.Context) error {
	return a.ag.Run(ctx)
}
