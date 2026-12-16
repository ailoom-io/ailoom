package security

import (
	"fmt"
	"sync"

	"google.golang.org/grpc/credentials"
)

// Config defines transport security settings for Hub and Agent.
// Mode defaults to "tls" (standard TLS 1.3 / mTLS). Set Mode to "insecure"
// only for local development. External extensions can register custom modes
// via RegisterProvider and pass provider-specific settings in Options.
type Config struct {
	Mode              string            `json:"mode"` // "tls" (default) | "insecure" | custom provider name
	CACertFile        string            `json:"ca_cert_file,omitempty"`
	CAKeyFile         string            `json:"ca_key_file,omitempty"` // 可选：供 Hub 签发 Agent 接入证书使用；留空时自动尝试同目录 ca.key
	CertFile          string            `json:"cert_file,omitempty"`
	KeyFile           string            `json:"key_file,omitempty"`
	RequireClientCert bool              `json:"require_client_cert,omitempty"`
	ServerName        string            `json:"server_name,omitempty"`
	Options           map[string]string `json:"options,omitempty"`
}

// Provider builds gRPC TransportCredentials for a named security mode.
// Downstream applications can register custom enterprise or compliance
// transport providers without modifying AILoom core.
type Provider interface {
	ServerCredentials(cfg Config) (credentials.TransportCredentials, error)
	ClientCredentials(cfg Config) (credentials.TransportCredentials, error)
}

var (
	registryMu sync.RWMutex
	providers  = map[string]Provider{}
)

// RegisterProvider registers a transport security provider by mode name.
func RegisterProvider(mode string, p Provider) {
	if mode == "" || p == nil {
		panic("security: mode and provider must be non-empty")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	providers[mode] = p
}

// NewServerCredentials resolves the configured provider and returns gRPC server credentials.
func NewServerCredentials(cfg Config) (credentials.TransportCredentials, error) {
	p, err := lookupProvider(cfg.Mode)
	if err != nil {
		return nil, err
	}
	return p.ServerCredentials(cfg)
}

// NewClientCredentials resolves the configured provider and returns gRPC client credentials.
func NewClientCredentials(cfg Config) (credentials.TransportCredentials, error) {
	p, err := lookupProvider(cfg.Mode)
	if err != nil {
		return nil, err
	}
	return p.ClientCredentials(cfg)
}

func lookupProvider(mode string) (Provider, error) {
	if mode == "" {
		mode = ModeTLS
	}
	registryMu.RLock()
	p, ok := providers[mode]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("security: unknown transport security mode %q", mode)
	}
	return p, nil
}
