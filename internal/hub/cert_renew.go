package hub

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	"github.com/ailoom-io/ailoom/internal/protocol"
	"github.com/ailoom-io/ailoom/pkg/security"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const certExpiryAlertLeadTime = 30 * 24 * time.Hour

type certRenewHandler interface {
	Renew(ctx context.Context, req *wrapperspb.BytesValue) (*wrapperspb.BytesValue, error)
}

type certRenewService struct {
	hub *Server
}

var certServiceDesc = grpc.ServiceDesc{
	ServiceName: "ailoom.v1.CertService",
	HandlerType: (*certRenewHandler)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "Renew",
			Handler: func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
				in := new(wrapperspb.BytesValue)
				if err := dec(in); err != nil {
					return nil, err
				}
				if interceptor == nil {
					return srv.(certRenewHandler).Renew(ctx, in)
				}
				info := &grpc.UnaryServerInfo{
					Server:     srv,
					FullMethod: protocol.CertRenewFullMethod,
				}
				handler := func(ctx context.Context, req any) (any, error) {
					return srv.(certRenewHandler).Renew(ctx, req.(*wrapperspb.BytesValue))
				}
				return interceptor(ctx, in, info, handler)
			},
		},
	},
}

func (c *certRenewService) Renew(ctx context.Context, in *wrapperspb.BytesValue) (*wrapperspb.BytesValue, error) {
	var req protocol.CertRenewRequest
	if err := json.Unmarshal(in.GetValue(), &req); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cert renew payload: %v", err)
	}
	req.NodeID = strings.TrimSpace(req.NodeID)
	if req.NodeID == "" || strings.TrimSpace(req.CSRPEM) == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id and csr_pem are required")
	}

	ts := &tunnelService{hub: c.hub}
	serialHex, err := ts.verifyPeerNodeCert(ctx, req.NodeID)
	if err != nil {
		return nil, err
	}
	if serialHex == "" {
		return nil, status.Error(codes.Unauthenticated, "mTLS client certificate is required for renewal")
	}

	caBundle, err := c.hub.loadHubCABundle()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "hub CA unavailable: %v", err)
	}
	certPEM, err := security.SignClientCSR(caBundle, []byte(req.CSRPEM), req.NodeID, 365*24*time.Hour)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "CSR signing failed: %v", err)
	}

	notAfter := time.Now().UTC().Add(365 * 24 * time.Hour).Format(time.RFC3339)
	if blk, _ := pem.Decode(certPEM); blk != nil {
		if parsed, perr := x509.ParseCertificate(blk.Bytes); perr == nil {
			notAfter = parsed.NotAfter.UTC().Format(time.RFC3339)
			c.hub.store.RecordNodeCert(NodeCertRecord{
				SerialHex: strings.ToLower(parsed.SerialNumber.Text(16)),
				NodeID:    req.NodeID,
				NotAfter:  notAfter,
				Revoked:   false,
				CreatedAt: time.Now().UTC().Format(time.RFC3339),
			})
		}
	}
	c.hub.alerts.Resolve(AlertCertExpiring, req.NodeID)
	c.hub.logger.Infof("renewed client certificate node=%s old_serial=%s not_after=%s", req.NodeID, serialHex, notAfter)

	rawResp, _ := json.Marshal(protocol.CertRenewResponse{
		ClientCertPEM: string(certPEM),
		CACertPEM:     string(caBundle.CertPEM),
		NotAfter:      notAfter,
	})
	return wrapperspb.Bytes(rawResp), nil
}

func checkCertExpiryAlert(alerts *AlertManager, nodeID string, cert *x509.Certificate) {
	if alerts == nil || cert == nil || nodeID == "" {
		return
	}
	rem := time.Until(cert.NotAfter)
	if rem < certExpiryAlertLeadTime {
		days := int(rem.Hours() / 24)
		if days < 0 {
			days = 0
		}
		alerts.Raise(
			AlertCertExpiring,
			nodeID,
			"warning",
			fmt.Sprintf("node %s mTLS certificate expires in %d day(s) (%s)", nodeID, days, cert.NotAfter.UTC().Format("2006-01-02")),
		)
	} else {
		alerts.Resolve(AlertCertExpiring, nodeID)
	}
}
