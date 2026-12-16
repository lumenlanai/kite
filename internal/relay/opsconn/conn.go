package opsconn

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/opscatalog"
	"github.com/lumenlanai/kite/internal/relay/opsredact"
	"github.com/lumenlanai/kite/wire"
)

type OpsCredential = ext.OpsCredential

func redactJSON(data []byte, credential *OpsCredential) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, errBadReply
	}
	var fields [][]byte
	credential.Visit(func(field []byte) { fields = append(fields, field) })
	return json.Marshal(opsredact.Redact(value, false, fields...))
}

type Requester func(*http.Request) (*http.Response, error)

type Connector interface {
	Tools() []opscatalog.Tool
	Call(ctx context.Context, cred *OpsCredential, tool string, args json.RawMessage, callID string) (json.RawMessage, error)
	Reconcile(ctx context.Context, cred *OpsCredential, tool string, callID string) (Outcome, error)
	HashFields(tool string, preview json.RawMessage) []byte
}

type Outcome struct {
	Status string
	Result json.RawMessage
}

type UpstreamError struct {
	Status     int
	VendorCode string
	Reason     string
}

func (e *UpstreamError) Error() string {
	return "ops upstream status " + strconv.Itoa(e.Status)
}

var (
	errBadReply    = errors.New("invalid ops upstream response")
	ErrInput       = errors.New("mcp_input_invalid")
	ErrUnknownTool = errors.New("mcp_tool_unknown")
)

const responseLimit = 1 << 20

type transport struct {
	do    Requester
	entry opscatalog.Entry
}

func (tr transport) Tools() []opscatalog.Tool { return tr.entry.Tools }

func (transport) Reconcile(context.Context, *OpsCredential, string, string) (Outcome, error) {
	return Outcome{Status: "unknown"}, nil
}

func (transport) HashFields(_ string, preview json.RawMessage) []byte { return preview }

func (tr transport) request(req *http.Request, credential *OpsCredential) (int, []byte, error) {
	if req.URL.Scheme != "https" || req.URL.User != nil || !tr.entry.AllowsHost(req.URL.Hostname()) {
		return 0, nil, ErrInput
	}
	resp, err := tr.do(req)
	if err != nil {
		// A transport error can contain a full address or the original request.
		if uerr, ok := err.(*url.Error); ok {
			return 0, nil, errors.Unwrap(uerr)
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if err != nil {
		return 0, nil, err
	}
	defer clear(body)
	if len(body) > responseLimit {
		return 0, nil, errBadReply
	}
	if len(bytes.TrimSpace(body)) == 0 || resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, []byte("{}"), nil
	}
	clean, err := redactJSON(body, credential)
	if err != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		return resp.StatusCode, []byte("{}"), nil
	}
	return resp.StatusCode, clean, err
}

func decodeArgs(raw json.RawMessage, dest any) error {
	if len(raw) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return ErrInput
	}
	return nil
}

func moneyMinor(value json.Number, scale int64, currency string) *wire.Money {
	number, ok := new(big.Rat).SetString(string(value))
	if !ok || currency == "" {
		return nil
	}
	number.Mul(number, new(big.Rat).SetInt64(scale*100))
	whole, remainder := new(big.Int), new(big.Int)
	whole.QuoRem(number.Num(), number.Denom(), remainder)
	if remainder.Abs(remainder).Lsh(remainder, 1).Cmp(number.Denom()) >= 0 {
		whole.Add(whole, big.NewInt(int64(number.Sign())))
	}
	if !whole.IsInt64() {
		return nil
	}
	return &wire.Money{AmountMinor: whole.Int64(), Currency: currency}
}

func nextPage(cursor string) (int, error) {
	if cursor == "" {
		return 1, nil
	}
	page, err := strconv.Atoi(cursor)
	if err != nil || page <= 0 || page > 10000 {
		return 0, ErrInput
	}
	return page, nil
}

func tokenRequest(ctx context.Context, method, endpoint string, body []byte, config *opscatalog.TokenHeader, cred *OpsCredential) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, ErrInput
	}
	req.Header.Set(config.Name, config.Prefix+string(cred.Bytes("token")))
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

type cloudArgs struct {
	QuoteID       string   `json:"quoteId"`
	ServerID      string   `json:"serverId"`
	Region        string   `json:"region"`
	Zone          string   `json:"zone"`
	InstanceID    string   `json:"instanceId"`
	InstanceType  string   `json:"instanceType"`
	Image         string   `json:"image"`
	DiskGiB       int      `json:"diskGiB"`
	BandwidthMbps int      `json:"bandwidthMbps"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	Cursor        string   `json:"cursor"`
	Domain        string   `json:"domain"`
	UserData      string   `json:"userData"`
	SSHCIDRs      []string `json:"sshCidrs"`
	DeleteDisks   *bool    `json:"deleteDisks"`
}

type cloudQuote struct {
	wire.OpsPreview
	HashFields   []any           `json:"hashFields"`
	Spec         *cloudQuoteSpec `json:"spec,omitempty"`
	DeleteGroups []string        `json:"deleteGroups,omitempty"`
}

type cloudQuoteSpec struct {
	Image string `json:"image"`
	Zone  string `json:"zone"`
}

type cloudCreated struct {
	InstanceID string `json:"instanceId"`
	Region     string `json:"region"`
}

type reconcileKey struct{}

type ReconcileTarget struct {
	Region       string   `json:"region"`
	InstanceID   string   `json:"instanceId"`
	DeleteGroups []string `json:"deleteGroups,omitempty"`
	ReleaseEIPID string   `json:"releaseEipId,omitempty"`
	NeedsEIP     bool     `json:"needsEip,omitempty"`
}

func WithReconcileTarget(ctx context.Context, target ReconcileTarget) context.Context {
	return context.WithValue(ctx, reconcileKey{}, target)
}

func reconcileTarget(ctx context.Context) ReconcileTarget {
	target, _ := ctx.Value(reconcileKey{}).(ReconcileTarget)
	return target
}

func cloudPreview(label, en string, spec cloudArgs, unit, bandwidth, estimate *wire.Money, stable ...any) (json.RawMessage, error) {
	if unit == nil {
		return nil, errBadReply
	}
	description := strings.Trim(spec.Name+" · "+spec.InstanceType+" · "+spec.Region, " ·")
	preview := cloudQuote{
		OpsPreview: wire.OpsPreview{Summary: wire.LocalText{ZH: label, EN: en},
			Lines: []wire.LocalText{{ZH: description, EN: description}},
			Quote: &wire.OpsQuote{Unit: *unit, Per: "hour", Bandwidth: bandwidth, MonthlyEstimate: estimate}},
		HashFields: stable,
		Spec:       &cloudQuoteSpec{Image: spec.Image, Zone: spec.Zone},
	}
	return json.Marshal(preview)
}

func topBillItems(items []wire.OpsBillItem) []wire.OpsBillItem {
	slices.SortStableFunc(items, func(x, y wire.OpsBillItem) int {
		return cmp.Compare(y.Amount.AmountMinor, x.Amount.AmountMinor)
	})
	return items[:min(len(items), 20)]
}

func cloudPreviewHash(_ string, raw json.RawMessage) []byte {
	var envelope struct {
		Fields json.RawMessage `json:"hashFields"`
	}
	_ = json.Unmarshal(raw, &envelope)
	return envelope.Fields
}

func hmac256(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(message))
	return mac.Sum(nil)
}

func validRegion(region string) bool {
	if region == "" || len(region) > 35 {
		return false
	}
	return !strings.ContainsFunc(region, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-')
	})
}

func billForecast(current *wire.Money, now time.Time) *wire.Money {
	if current == nil {
		return nil
	}
	days := time.Date(now.Year(), now.Month()+1, 0, 0, 0, 0, 0, now.Location()).Day()
	return &wire.Money{Currency: current.Currency, AmountMinor: current.AmountMinor * int64(days) / int64(now.Day())}
}

// opsPublicAddresses accepts only fields labeled as public addresses by the provider.
func opsPublicAddresses(public []string, elastic string) []string {
	var addresses []string
	for _, value := range append(slices.Clone(public), elastic) {
		ip, err := netip.ParseAddr(value)
		ip = ip.Unmap()
		if err != nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
			continue
		}
		if address := ip.String(); !slices.Contains(addresses, address) {
			addresses = append(addresses, address)
		}
	}
	return addresses
}
