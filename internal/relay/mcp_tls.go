package relay

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
)

func parseMCPTrustCerts(raw string) ([]*x509.Certificate, error) {
	invalid := mcpFailure("mcp_input_invalid", "auth.trustCerts")
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "-----BEGIN ") && strings.HasSuffix(line, "PRIVATE KEY-----") {
			return nil, mcpFailure("mcp_trust_cert_private_key", "auth.trustCerts")
		}
	}
	if len(raw) > 32<<10 {
		return nil, invalid
	}
	var certs []*x509.Certificate
	for rest := bytes.TrimSpace([]byte(raw)); len(rest) != 0; rest = bytes.TrimSpace(rest) {
		const begin = "-----BEGIN CERTIFICATE-----"
		if len(certs) == 8 || !bytes.HasPrefix(rest, []byte(begin)) {
			return nil, invalid
		}
		block, tail := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
			bytes.Contains(rest[len(begin):len(rest)-len(tail)], []byte("-----BEGIN ")) {
			return nil, invalid
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, invalid
		}
		certs = append(certs, cert)
		rest = tail
	}
	if raw != "" && len(certs) == 0 {
		return nil, invalid
	}
	return certs, nil
}

func mcpTrustKey(certs []*x509.Certificate) string {
	digests := make([]string, 0, len(certs))
	for _, cert := range certs {
		digest := sha256.Sum256(cert.Raw)
		digests = append(digests, string(digest[:]))
	}
	slices.Sort(digests)
	key := sha256.Sum256([]byte(strings.Join(slices.Compact(digests), "")))
	return hex.EncodeToString(key[:])
}

func mcpTrustPool(certs []*x509.Certificate) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	for _, cert := range certs {
		if cert.IsCA {
			pool.AddCert(cert)
		} else {
			// A direct leaf match can terminate verification. This certificate
			// cannot be used as an issuer for any other certificate.
			pool.AddCertWithConstraint(cert, func([]*x509.Certificate) error {
				return errors.New("MCP service certificate is trusted only as a leaf")
			})
		}
	}
	return pool, nil
}

func mcpCertProblem(err error) *MCPCertProblem {
	var leaf *x509.Certificate
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var authority x509.UnknownAuthorityError
	var verification *tls.CertificateVerificationError
	problem := "issuer_unknown"
	switch {
	case errors.As(err, &hostname):
		problem, leaf = "name_mismatch", hostname.Certificate
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		problem, leaf = "expired", invalid.Cert
	case errors.As(err, &verification):
		if len(verification.UnverifiedCertificates) != 0 {
			leaf = verification.UnverifiedCertificates[0]
		}
	case errors.As(err, &authority):
		leaf = authority.Cert
	default:
		return nil
	}
	if errors.As(err, &verification) && len(verification.UnverifiedCertificates) != 0 {
		leaf = verification.UnverifiedCertificates[0]
	}
	out := &MCPCertProblem{Problem: problem, Names: []string{}}
	if leaf == nil {
		return out
	}
	if problem == "issuer_unknown" && bytes.Equal(leaf.RawIssuer, leaf.RawSubject) &&
		leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) == nil {
		out.Problem = "self_signed"
	}
	digest := sha256.Sum256(leaf.Raw)
	fingerprint := strings.ToUpper(hex.EncodeToString(digest[:]))
	var groups []string
	for i := 0; i < len(fingerprint); i += 2 {
		groups = append(groups, fingerprint[i:i+2])
	}
	out.Subject, out.Fingerprint, out.NotAfter = leaf.Subject.String(), strings.Join(groups, ":"), leaf.NotAfter.UnixMilli()
	out.Names = append(out.Names, leaf.DNSNames...)
	for _, ip := range leaf.IPAddresses {
		out.Names = append(out.Names, ip.String())
	}
	return out
}
