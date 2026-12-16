package protocol

// CertRenewFullMethod is the gRPC unary method used by Agents to renew their mTLS client
// certificate over the existing authenticated mTLS gRPC connection before expiration.
const CertRenewFullMethod = "/ailoom.v1.CertService/Renew"

type CertRenewRequest struct {
	NodeID string `json:"node_id"`
	CSRPEM string `json:"csr_pem"`
}

type CertRenewResponse struct {
	ClientCertPEM string `json:"client_cert_pem"`
	CACertPEM     string `json:"ca_cert_pem,omitempty"`
	NotAfter      string `json:"not_after"`
}
