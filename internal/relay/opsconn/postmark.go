package opsconn

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/lumenlanai/kite/wire"
)

type postmark struct{ transport }

type InputFieldError struct{ Field string }

func (e *InputFieldError) Error() string { return ErrInput.Error() }
func (e *InputFieldError) Unwrap() error { return ErrInput }

type postmarkResource struct {
	ID                 int64  `json:"ID"`
	Name               string `json:"Name"`
	SPFVerified        bool   `json:"SPFVerified"`
	DKIMVerified       bool   `json:"DKIMVerified"`
	ReturnPathVerified bool   `json:"ReturnPathDomainVerified"`
}

type postmarkDomain struct {
	postmarkResource
	DKIMHost              string `json:"DKIMHost"`
	DKIMTextValue         string `json:"DKIMTextValue"`
	DKIMPendingHost       string `json:"DKIMPendingHost"`
	DKIMPendingTextValue  string `json:"DKIMPendingTextValue"`
	ReturnPathDomain      string `json:"ReturnPathDomain"`
	ReturnPathDomainCNAME string `json:"ReturnPathDomainCNAMEValue"`
}

func (p postmark) Call(ctx context.Context, cred *OpsCredential, tool string, args json.RawMessage, _ string) (json.RawMessage, error) {
	if tool == "list_resources" {
		var input struct {
			Kind   json.RawMessage `json:"kind"`
			Cursor json.RawMessage `json:"cursor"`
		}
		if err := decodeArgs(args, &input); err != nil {
			return nil, err
		}
		var kind, cursor string
		if len(input.Kind) != 0 && (input.Kind[0] != '"' || json.Unmarshal(input.Kind, &kind) != nil) {
			return nil, &InputFieldError{Field: "kind"}
		}
		if len(input.Cursor) != 0 && (input.Cursor[0] != '"' || json.Unmarshal(input.Cursor, &cursor) != nil) {
			return nil, &InputFieldError{Field: "cursor"}
		}
		return p.resources(ctx, cred, kind, cursor)
	}
	var input struct {
		DomainID int64  `json:"domainId"`
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		Cursor   string `json:"cursor"`
	}
	if err := decodeArgs(args, &input); err != nil {
		return nil, err
	}
	if tool == "get_account" {
		var response struct {
			Total   int                `json:"TotalCount"`
			Domains []postmarkResource `json:"Domains"`
		}
		err := p.json(ctx, cred, http.MethodGet, "/domains?count=1&offset=0", nil, &response)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"domains": response.Total, "verification": response.Domains})
	}
	method, path := http.MethodGet, "/domains"
	var body []byte
	if tool == "create_domain" {
		if input.Name == "" {
			return nil, &InputFieldError{Field: "name"}
		}
		method = http.MethodPost
		body, _ = json.Marshal(map[string]string{"Name": input.Name})
	} else {
		if input.DomainID <= 0 {
			return nil, &InputFieldError{Field: "domainId"}
		}
		path += "/" + strconv.FormatInt(input.DomainID, 10)
		switch tool {
		case "get_domain":
		case "verify_dkim":
			method, path = http.MethodPut, path+"/verifyDkim"
		case "verify_return_path":
			method, path = http.MethodPut, path+"/verifyReturnPath"
		case "delete_domain":
			method = http.MethodDelete
		default:
			return nil, ErrUnknownTool
		}
	}
	var result postmarkDomain
	if err := p.json(ctx, cred, method, path, body, &result); err != nil {
		return nil, err
	}
	if method == http.MethodDelete {
		return json.Marshal(map[string]int64{"id": input.DomainID})
	}
	return json.Marshal(result)
}

func (p postmark) resources(ctx context.Context, cred *OpsCredential, kind, cursor string) (json.RawMessage, error) {
	const pageSize = 50
	if kind != "" && kind != "mail_domain" {
		return nil, &InputFieldError{Field: "kind"}
	}
	page, err := nextPage(cursor)
	if err != nil {
		return nil, &InputFieldError{Field: "cursor"}
	}
	result := wire.OpsResources{Status: "ok", Rows: make([]wire.OpsResource, 0, pageSize)}
	offset := (page - 1) * pageSize
	var response struct {
		Total   int                `json:"TotalCount"`
		Domains []postmarkResource `json:"Domains"`
	}
	if err := p.json(ctx, cred, http.MethodGet, postmarkPage("/domains", pageSize, offset), nil, &response); err != nil {
		return nil, err
	}
	result.Total = response.Total
	for _, row := range response.Domains {
		state := "unverified"
		if row.SPFVerified && row.DKIMVerified && row.ReturnPathVerified {
			state = "verified"
		}
		detail := "SPF: " + postmarkVerification(row.SPFVerified) + " · DKIM: " + postmarkVerification(row.DKIMVerified) +
			" · Return-Path: " + postmarkVerification(row.ReturnPathVerified)
		result.Rows = append(result.Rows, wire.OpsResource{ID: strconv.FormatInt(row.ID, 10), Kind: "mail_domain",
			Name: row.Name, State: state, Detail: detail, Actions: []string{"delete"}})
	}
	if offset+len(result.Rows) < result.Total {
		result.Next = strconv.Itoa(page + 1)
	}
	return json.Marshal(result)
}

func postmarkVerification(verified bool) string {
	if verified {
		return "✓"
	}
	return "—"
}

func postmarkPage(path string, count, offset int) string {
	return path + "?count=" + strconv.Itoa(count) + "&offset=" + strconv.Itoa(offset)
}

func (p postmark) json(ctx context.Context, cred *OpsCredential, method, path string, body []byte, result any) error {
	req, err := tokenRequest(ctx, method, "https://api.postmarkapp.com"+path, body, p.entry.Auth.Header, cred)
	if err != nil {
		return err
	}
	status, data, err := p.request(req, cred)
	if err != nil {
		return err
	}
	defer clear(data)
	if status < 200 || status >= 300 {
		var failure struct {
			Code    int    `json:"ErrorCode"`
			Message string `json:"Message"`
		}
		_ = json.Unmarshal(data, &failure)
		return &UpstreamError{Status: status, VendorCode: strconv.Itoa(failure.Code), Reason: failure.Message}
	}
	if json.Unmarshal(data, result) != nil {
		return errBadReply
	}
	return nil
}
