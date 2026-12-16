package agent

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"time"

	"github.com/ailoom-io/ailoom/internal/protocol"
	"github.com/ailoom-io/ailoom/pkg/security"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const defaultCertRenewLeadTime = 30 * 24 * time.Hour

// maybeRenewCert inspects the local client certificate; if remaining validity is below leadTime,
// it generates a fresh ECDSA key + CSR, renews over the authenticated mTLS gRPC connection,
// atomically replaces CertFile/KeyFile, and reloads client credentials.
func (a *Agent) maybeRenewCert(ctx context.Context, conn *grpc.ClientConn) (bool, error) {
	if a.cfg.TLS.Mode == security.ModeInsecure || a.cfg.TLS.CertFile == "" || a.cfg.TLS.KeyFile == "" {
		return false, nil
	}
	rawCert, err := os.ReadFile(a.cfg.TLS.CertFile)
	if err != nil {
		return false, nil
	}
	blk, _ := pem.Decode(rawCert)
	if blk == nil {
		return false, nil
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return false, nil
	}
	lead := a.certRenewLead
	if lead <= 0 {
		lead = defaultCertRenewLeadTime
	}
	if time.Until(cert.NotAfter) > lead {
		return false, nil
	}

	keyPEM, csrPEM, err := security.GenerateClientKeyAndCSR(a.cfg.NodeID)
	if err != nil {
		return false, err
	}
	reqBytes, _ := json.Marshal(protocol.CertRenewRequest{
		NodeID: a.cfg.NodeID,
		CSRPEM: string(csrPEM),
	})

	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var respPB wrapperspb.BytesValue
	if err := conn.Invoke(callCtx, protocol.CertRenewFullMethod, wrapperspb.Bytes(reqBytes), &respPB); err != nil {
		return false, fmt.Errorf("cert renew RPC: %w", err)
	}
	var resp protocol.CertRenewResponse
	if err := json.Unmarshal(respPB.GetValue(), &resp); err != nil || resp.ClientCertPEM == "" {
		return false, fmt.Errorf("invalid cert renew response")
	}

	if err := atomicWriteFile(a.cfg.TLS.CertFile, []byte(resp.ClientCertPEM), 0644); err != nil {
		return false, fmt.Errorf("write renewed cert: %w", err)
	}
	if err := atomicWriteFile(a.cfg.TLS.KeyFile, keyPEM, 0600); err != nil {
		return false, fmt.Errorf("write renewed key: %w", err)
	}
	if resp.CACertPEM != "" && a.cfg.TLS.CACertFile != "" {
		_ = atomicWriteFile(a.cfg.TLS.CACertFile, []byte(resp.CACertPEM), 0644)
	}

	newCreds, err := security.NewClientCredentials(a.cfg.TLS)
	if err != nil {
		return false, fmt.Errorf("reload renewed credentials: %w", err)
	}
	a.credsMu.Lock()
	a.creds = newCreds
	a.credsMu.Unlock()

	a.logger.Infof("auto-renewed mTLS client certificate (new not_after=%s); reconnecting with updated cert", resp.NotAfter)
	return true, nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
