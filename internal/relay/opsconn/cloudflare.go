package opsconn

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type cloudflare struct{ transport }

type cloudflareZone struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Account struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"account"`
}

type cloudflareResponse struct {
	Success bool            `json:"success"`
	Result  json.RawMessage `json:"result"`
	Info    struct {
		Total int `json:"total_count"`
		Pages int `json:"total_pages"`
	} `json:"result_info"`
	Errors []struct {
		Code    json.Number `json:"code"`
		Message string      `json:"message"`
	} `json:"errors"`
}

type cloudflareDNS struct {
	Name    string `json:"name,omitempty"`
	Type    string `json:"type,omitempty"`
	Content string `json:"content,omitempty"`
	TTL     *int   `json:"ttl,omitempty"`
	Proxied *bool  `json:"proxied,omitempty"`
}

func (c cloudflare) Call(ctx context.Context, cred *OpsCredential, tool string, args json.RawMessage, _ string) (json.RawMessage, error) {
	switch tool {
	case "get_zone_settings", "set_ssl_mode", "set_always_use_https", "set_origin_pull",
		"issue_origin_certificate", "list_origin_certificates", "preview_revoke_origin_certificate", "revoke_origin_certificate":
		return c.tls(ctx, cred, tool, args)
	}
	var input struct {
		cloudflareDNS
		ZoneID    string `json:"zoneId"`
		RecordID  string `json:"recordId"`
		AccountID string `json:"accountId"`
		Kind      string `json:"kind"`
		Cursor    string `json:"cursor"`
	}
	if err := decodeArgs(args, &input); err != nil {
		return nil, err
	}
	page, err := nextPage(input.Cursor)
	if err != nil {
		return nil, err
	}
	switch tool {
	case "get_account":
		var token struct {
			Status string `json:"status"`
		}
		if _, err := c.json(ctx, cred, http.MethodGet, "/user/tokens/verify", nil, &token); err != nil {
			return nil, err
		}
		if token.Status != "active" {
			return nil, &UpstreamError{Status: http.StatusUnauthorized}
		}
		zones, _, err := c.zones(ctx, cred, 1)
		if err != nil {
			return nil, err
		}
		account := ""
		if len(zones) > 0 {
			account = zones[0].Account.Name
		}
		return json.Marshal(map[string]string{"account": account})
	case "get_billing":
		if input.AccountID == "" {
			zones, _, err := c.zones(ctx, cred, 1)
			if err != nil {
				return nil, err
			}
			if len(zones) == 0 {
				return json.Marshal(wire.OpsBilling{Status: "unsupported"})
			}
			input.AccountID = zones[0].Account.ID
		}
		if !validPathID(input.AccountID) {
			return nil, ErrInput
		}
		return c.billing(ctx, cred, input.AccountID)
	case "list_resources":
		if input.Kind != "" && input.Kind != "domain" {
			return nil, ErrInput
		}
		zones, response, err := c.zones(ctx, cred, page)
		if err != nil {
			return nil, err
		}
		view := wire.OpsResources{Status: "ok", Total: response.Info.Total, Rows: make([]wire.OpsResource, 0, len(zones))}
		for _, zone := range zones {
			view.Rows = append(view.Rows, wire.OpsResource{ID: zone.ID, Name: zone.Name, State: zone.Status, Kind: "domain", Actions: []string{}})
		}
		if page < response.Info.Pages {
			view.Next = strconv.Itoa(page + 1)
		}
		return json.Marshal(view)
	case "list_dns_records", "get_dns_record", "create_dns_record", "update_dns_record", "delete_dns_record":
		return c.dns(ctx, cred, tool, input.ZoneID, input.RecordID, input.cloudflareDNS, page)
	default:
		return nil, ErrUnknownTool
	}
}

func validPathID(id string) bool {
	return id != "" && len(id) <= 255 && id != "." && id != ".." && !strings.ContainsAny(id, "/\\?#%")
}

func (c cloudflare) dns(ctx context.Context, cred *OpsCredential, tool, zone, record string, input cloudflareDNS, page int) (json.RawMessage, error) {
	if !validPathID(zone) {
		return nil, ErrInput
	}
	base := "/zones/" + url.PathEscape(zone) + "/dns_records"
	path, method := base, http.MethodGet
	var body []byte
	switch tool {
	case "list_dns_records":
		path += "?per_page=50&page=" + strconv.Itoa(page)
	case "create_dns_record":
		if input.Name == "" || input.Type == "" || input.Content == "" {
			return nil, ErrInput
		}
		method = http.MethodPost
	case "get_dns_record", "delete_dns_record", "update_dns_record":
		if !validPathID(record) {
			return nil, ErrInput
		}
		path += "/" + url.PathEscape(record)
		if tool == "update_dns_record" {
			method = http.MethodPatch
		}
		if tool == "delete_dns_record" {
			method = http.MethodDelete
		}
	}
	if method == http.MethodPost || method == http.MethodPatch {
		body, _ = json.Marshal(input)
	}
	result, err := c.json(ctx, cred, method, path, body, nil)
	if err != nil {
		return nil, err
	}
	if tool == "list_dns_records" {
		next := ""
		if page < result.Info.Pages {
			next = strconv.Itoa(page + 1)
		}
		return json.Marshal(map[string]any{"rows": result.Result, "next": next, "total": result.Info.Total})
	}
	return result.Result, nil
}

func (c cloudflare) zones(ctx context.Context, cred *OpsCredential, page int) ([]cloudflareZone, cloudflareResponse, error) {
	var zones []cloudflareZone
	response, err := c.json(ctx, cred, http.MethodGet, "/zones?per_page=50&page="+strconv.Itoa(page), nil, &zones)
	return zones, response, err
}

func (c cloudflare) json(ctx context.Context, cred *OpsCredential, method, path string, body []byte, result any) (cloudflareResponse, error) {
	var envelope cloudflareResponse
	req, err := tokenRequest(ctx, method, "https://api.cloudflare.com/client/v4"+path, body, c.entry.Auth.Header, cred)
	if err != nil {
		return envelope, err
	}
	status, data, err := c.request(req, cred)
	if err != nil {
		return envelope, err
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return envelope, errBadReply
	}
	if status < 200 || status >= 300 || !envelope.Success {
		failure := &UpstreamError{Status: status}
		if len(envelope.Errors) > 0 {
			failure.VendorCode = string(envelope.Errors[0].Code)
			failure.Reason = envelope.Errors[0].Message
			switch failure.VendorCode {
			case "10000", "10001", "9109", "10003":
				failure.Status = http.StatusForbidden
			}
		}
		return envelope, failure
	}
	if result != nil && json.Unmarshal(envelope.Result, result) != nil {
		return envelope, errBadReply
	}
	return envelope, nil
}

type cloudflareUsage struct {
	Cost     json.Number `json:"BilledCost"`
	Currency string      `json:"BillingCurrency"`
	Service  string      `json:"ServiceName"`
}

func (c cloudflare) billing(ctx context.Context, cred *OpsCredential, account string) (json.RawMessage, error) {
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	const date = "2006-01-02"
	path := "/accounts/" + url.PathEscape(account) + "/billable-usage"
	var current, last []cloudflareUsage
	if _, err := c.json(ctx, cred, http.MethodGet, path+"?from="+monthStart.Format(date)+"&to="+now.Format(date), nil, &current); err != nil {
		return nil, err
	}
	if _, err := c.json(ctx, cred, http.MethodGet, path+"?from="+monthStart.AddDate(0, -1, 0).Format(date)+"&to="+monthStart.Format(date), nil, &last); err != nil {
		return nil, err
	}
	thisMonth, items := sumCloudflareUsage(current)
	lastMonth, _ := sumCloudflareUsage(last)
	view := wire.OpsBilling{Status: "ok", MonthToDate: thisMonth, LastMonth: lastMonth, Items: items, FetchedAt: now.Format(time.RFC3339)}
	if thisMonth != nil {
		days := monthStart.AddDate(0, 1, -1).Day()
		view.Forecast = &wire.Money{Currency: thisMonth.Currency, AmountMinor: thisMonth.AmountMinor * int64(days) / int64(now.Day())}
	}
	return json.Marshal(view)
}

func sumCloudflareUsage(rows []cloudflareUsage) (*wire.Money, []wire.OpsBillItem) {
	total := wire.Money{}
	byService := make(map[string]int64)
	for _, row := range rows {
		cost := moneyMinor(row.Cost, 1, row.Currency)
		if cost == nil {
			continue
		}
		if total.Currency != "" && total.Currency != cost.Currency {
			return nil, nil
		}
		total.Currency = cost.Currency
		total.AmountMinor += cost.AmountMinor
		byService[row.Service] += cost.AmountMinor
	}
	if total.Currency == "" {
		return nil, nil
	}
	items := make([]wire.OpsBillItem, 0, len(byService))
	for name, amount := range byService {
		items = append(items, wire.OpsBillItem{Label: name, Amount: wire.Money{Currency: total.Currency, AmountMinor: amount}})
	}
	slices.SortFunc(items, func(a, b wire.OpsBillItem) int {
		if order := cmp.Compare(b.Amount.AmountMinor, a.Amount.AmountMinor); order != 0 {
			return order
		}
		return cmp.Compare(a.Label, b.Label)
	})
	return &total, items[:min(len(items), 20)]
}
