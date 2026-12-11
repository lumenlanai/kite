package opsconn

import (
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

type cloudflareTLSInput struct {
	ZoneID       string   `json:"zoneId"`
	CertID       string   `json:"certId"`
	Cursor       string   `json:"cursor"`
	Mode         string   `json:"mode"`
	Enabled      *bool    `json:"enabled"`
	CSR          string   `json:"csr"`
	Hostnames    []string `json:"hostnames"`
	ValidityDays int      `json:"validityDays"`
}

type cloudflareSetting struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type cloudflareOriginCertificate struct {
	ID          string   `json:"id"`
	Certificate string   `json:"certificate,omitempty"`
	Hostnames   []string `json:"hostnames,omitempty"`
	ExpiresOn   string   `json:"expires_on,omitempty"`
}

func (c cloudflare) tls(ctx context.Context, cred *OpsCredential, tool string, args json.RawMessage) (json.RawMessage, error) {
	var in cloudflareTLSInput
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	if tool == "revoke_origin_certificate" || tool == "preview_revoke_origin_certificate" {
		if !validPathID(in.CertID) {
			return nil, ErrInput
		}
		var cert cloudflareOriginCertificate
		path := "/certificates/" + url.PathEscape(in.CertID)
		if tool == "preview_revoke_origin_certificate" {
			if _, err := c.json(ctx, cred, http.MethodGet, path, nil, &cert); err != nil {
				return nil, err
			}
			if cert.ID != in.CertID {
				return nil, errBadReply
			}
			names := strings.Join(cert.Hostnames, ", ")
			return json.Marshal(wire.OpsPreview{
				Summary: opsLocalized("ops.certificate.revoke", nil),
				Lines:   []wire.LocalText{{ZH: names, EN: names}},
				Deletes: []wire.OpsPreviewItem{{Kind: "certificate", Name: cert.ID}},
			})
		}
		_, err := c.json(ctx, cred, http.MethodDelete, path, nil, &cert)
		if err != nil {
			return nil, err
		}
		return json.Marshal(struct {
			ID string `json:"id"`
		}{cert.ID})
	}
	if !validPathID(in.ZoneID) {
		return nil, ErrInput
	}
	zonePath := "/zones/" + url.PathEscape(in.ZoneID)
	switch tool {
	case "get_zone_settings":
		values := make(map[string]any)
		for _, name := range []string{"ssl", "always_use_https", "tls_client_auth"} {
			setting, err := c.setting(ctx, cred, zonePath, name, "")
			if err != nil {
				return nil, err
			}
			values[name] = setting.Value
		}
		var packs []struct {
			ID     string `json:"id"`
			Type   string `json:"type"`
			Status string `json:"status"`
		}
		if _, err := c.json(ctx, cred, http.MethodGet, zonePath+"/ssl/certificate_packs?status=all", nil, &packs); err != nil {
			return nil, err
		}
		values["edgeCertificates"] = packs
		return json.Marshal(values)
	case "set_ssl_mode":
		if in.Mode != "full" && in.Mode != "strict" {
			return nil, ErrInput
		}
		return c.setAndReadBack(ctx, cred, zonePath, "ssl", in.Mode)
	case "set_always_use_https", "set_origin_pull":
		if in.Enabled == nil {
			return nil, ErrInput
		}
		name := "always_use_https"
		if tool == "set_origin_pull" {
			name = "tls_client_auth"
		}
		value := "off"
		if *in.Enabled {
			value = "on"
		}
		return c.setAndReadBack(ctx, cred, zonePath, name, value)
	case "issue_origin_certificate":
		return c.issueOriginCertificate(ctx, cred, in)
	case "list_origin_certificates":
		page, err := nextPage(in.Cursor)
		if err != nil {
			return nil, err
		}
		var certs []cloudflareOriginCertificate
		result, err := c.json(ctx, cred, http.MethodGet, "/certificates?zone_id="+url.QueryEscape(in.ZoneID)+"&per_page=50&page="+strconv.Itoa(page), nil, &certs)
		if err != nil {
			return nil, err
		}
		next := ""
		if page < result.Info.Pages {
			next = strconv.Itoa(page + 1)
		}
		return json.Marshal(map[string]any{"rows": certs, "next": next, "total": result.Info.Total})
	}
	return nil, ErrUnknownTool
}

func (c cloudflare) setting(ctx context.Context, cred *OpsCredential, zonePath, name, value string) (cloudflareSetting, error) {
	var setting cloudflareSetting
	method := http.MethodGet
	var body []byte
	if value != "" {
		method = http.MethodPatch
		body, _ = json.Marshal(map[string]string{"value": value})
	}
	_, err := c.json(ctx, cred, method, zonePath+"/settings/"+name, body, &setting)
	if err == nil && (setting.ID != name || setting.Value == "") {
		err = errBadReply
	}
	return setting, err
}

func (c cloudflare) setAndReadBack(ctx context.Context, cred *OpsCredential, zonePath, name, value string) (json.RawMessage, error) {
	if _, err := c.setting(ctx, cred, zonePath, name, value); err != nil {
		return nil, err
	}
	setting, err := c.setting(ctx, cred, zonePath, name, "")
	if err != nil {
		return nil, err
	}
	if setting.Value != value {
		return nil, &UpstreamError{Status: http.StatusConflict, VendorCode: "ops_readback_mismatch"}
	}
	return json.Marshal(setting)
}

func (c cloudflare) issueOriginCertificate(ctx context.Context, cred *OpsCredential, in cloudflareTLSInput) (json.RawMessage, error) {
	block, rest := pem.Decode([]byte(strings.TrimSpace(in.CSR)))
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(strings.TrimSpace(string(rest))) != 0 ||
		!strings.HasPrefix(strings.TrimSpace(in.CSR), "-----BEGIN CERTIFICATE REQUEST-----") ||
		!slices.Contains([]int{7, 30, 90, 365, 730, 1095, 5475}, in.ValidityDays) || len(in.Hostnames) == 0 || len(in.Hostnames) > 200 {
		return nil, ErrInput
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || csr.CheckSignature() != nil {
		return nil, ErrInput
	}
	requestType := ""
	switch csr.PublicKey.(type) {
	case *ecdsa.PublicKey:
		requestType = "origin-ecc"
	case *rsa.PublicKey:
		requestType = "origin-rsa"
	default:
		return nil, ErrInput
	}
	if len(csr.DNSNames) != len(in.Hostnames) || len(csr.IPAddresses)+len(csr.EmailAddresses)+len(csr.URIs) != 0 {
		return nil, ErrInput
	}
	var zone cloudflareZone
	if _, err := c.json(ctx, cred, http.MethodGet, "/zones/"+url.PathEscape(in.ZoneID), nil, &zone); err != nil {
		return nil, err
	}
	if zone.ID != in.ZoneID || zone.Name == "" {
		return nil, errBadReply
	}
	domain := strings.ToLower(zone.Name)
	requestNames := make([]string, len(in.Hostnames))
	for i, name := range in.Hostnames {
		name = strings.ToLower(name)
		if name != domain && !strings.HasSuffix(name, "."+domain) {
			return nil, ErrInput
		}
		requestNames[i] = name
	}
	csrNames := make([]string, len(csr.DNSNames))
	for i, name := range csr.DNSNames {
		csrNames[i] = strings.ToLower(name)
	}
	slices.Sort(requestNames)
	slices.Sort(csrNames)
	if !slices.Equal(requestNames, csrNames) {
		return nil, ErrInput
	}
	body, _ := json.Marshal(map[string]any{"csr": in.CSR, "hostnames": requestNames, "request_type": requestType, "requested_validity": in.ValidityDays})
	var cert cloudflareOriginCertificate
	if _, err := c.json(ctx, cred, http.MethodPost, "/certificates", body, &cert); err != nil {
		return nil, err
	}
	if cert.ID == "" || cert.Certificate == "" {
		return nil, errBadReply
	}
	return json.Marshal(cert)
}
