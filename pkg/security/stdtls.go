package security

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	ModeTLS      = "tls"
	ModeInsecure = "insecure"
)

func init() {
	RegisterProvider(ModeTLS, &stdTLSProvider{})
	RegisterProvider(ModeInsecure, &insecureProvider{})
}

type insecureProvider struct{}

func (p *insecureProvider) ServerCredentials(_ Config) (credentials.TransportCredentials, error) {
	return insecure.NewCredentials(), nil
}

func (p *insecureProvider) ClientCredentials(_ Config) (credentials.TransportCredentials, error) {
	return insecure.NewCredentials(), nil
}

// stdTLSProvider implements standard TLS 1.3 with mutual TLS (mTLS) support.
type stdTLSProvider struct{}

func (p *stdTLSProvider) ServerCredentials(cfg Config) (credentials.TransportCredentials, error) {
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load server key pair: %w", err)
	}

	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}

	if cfg.RequireClientCert {
		caPool, err := loadCAPool(cfg.CACertFile)
		if err != nil {
			return nil, err
		}
		tlsCfg.ClientCAs = caPool
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return credentials.NewTLS(tlsCfg), nil
}

func (p *stdTLSProvider) ClientCredentials(cfg Config) (credentials.TransportCredentials, error) {
	caPool, err := loadCAPool(cfg.CACertFile)
	if err != nil {
		return nil, err
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    caPool,
		ServerName: cfg.ServerName,
	}

	if cfg.CertFile != "" && cfg.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client key pair: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	return credentials.NewTLS(tlsCfg), nil
}

func loadCAPool(caPath string) (*x509.CertPool, error) {
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read CA cert %q: %w", caPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("parse CA cert PEM %q", caPath)
	}
	return pool, nil
}
