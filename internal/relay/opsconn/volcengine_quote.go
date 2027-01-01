package opsconn

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 开机报价只取火山引擎自己返回的单价：按量实例走费用中心询价，抢占式实例取当前市场价。
// 认不准计费项或计价单位时拒绝报价，开机随之拒绝。
const volcMaxPricePages = 10

func volcPriceUnknown() error {
	return &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
}

func (v volcengine) startPreview(ctx context.Context, cred *OpsCredential, in cloudArgs) (json.RawMessage, error) {
	instance, err := v.instance(ctx, cred, in)
	if err != nil {
		return nil, err
	}
	if instance.InstanceId != in.InstanceID {
		return nil, ErrInstanceMissing
	}
	if instance.InstanceChargeType != "PostPaid" || instance.InstanceTypeId == "" || instance.ZoneId == "" {
		return nil, volcPriceUnknown()
	}
	var price json.Number
	switch instance.SpotStrategy {
	case "NoSpot":
		price, err = v.payAsYouGoPrice(ctx, cred, in.Region, instance)
	case "SpotAsPriceGo", "SpotWithPriceLimit":
		price, err = v.spotPrice(ctx, cred, in.Region, instance)
	default:
		err = volcPriceUnknown()
	}
	if err != nil {
		return nil, err
	}
	amount := positivePrice(price)
	if amount == nil || amount.Sign() == 0 {
		return nil, volcPriceUnknown()
	}
	unit := moneyMinor(price, 1, "CNY")
	if unit == nil {
		return nil, errBadReply
	}
	target := strings.Trim(instance.InstanceName+" · "+in.InstanceID+" · "+in.Region, " ·")
	return json.Marshal(struct {
		wire.OpsPreview
		HashFields []any           `json:"hashFields"`
		Reconcile  ReconcileTarget `json:"reconcile"`
	}{
		OpsPreview: wire.OpsPreview{
			Summary: opsLocalized("ops.preview.start_server", nil),
			Lines: []wire.LocalText{
				{ZH: target, EN: target},
				opsLocalized("ops.price.start_compute", agenttext.P{"price": "CNY " + amount.FloatString(4)}),
			},
			Quote: &wire.OpsQuote{Unit: *unit, Per: "hour"},
		},
		HashFields: []any{in.Region, in.InstanceID, instance.InstanceTypeId, instance.ZoneId,
			instance.InstanceChargeType, instance.SpotStrategy, instance.Status, amount.RatString()},
		Reconcile: ReconcileTarget{Region: in.Region, InstanceID: in.InstanceID},
	})
}

type volcChargeItem struct {
	ConfigurationCode, ChargeItemCode, PaymentMethod, ElementCode, RegionCode, BillingGranularity string

	AvailableZoneList []struct{ AvailableZoneCode string }
	FactorList        []struct{ FactorCode, FactorValueCode string }
}

// matches 只认这台实例规格、地域、可用区的后付费计费项，且按小时计价。
func (item volcChargeItem) matches(family, size, region, zone string) bool {
	if item.PaymentMethod != "Post" || item.BillingGranularity != "小时" || item.ElementCode != family || item.RegionCode != region {
		return false
	}
	sized := slices.ContainsFunc(item.FactorList, func(f struct{ FactorCode, FactorValueCode string }) bool {
		return f.FactorCode == "type" && f.FactorValueCode == size
	})
	zoned := len(item.AvailableZoneList) == 0 || slices.ContainsFunc(item.AvailableZoneList, func(z struct{ AvailableZoneCode string }) bool {
		return z.AvailableZoneCode == zone
	})
	return sized && zoned
}

func (v volcengine) payAsYouGoPrice(ctx context.Context, cred *OpsCredential, region string, instance volcInstance) (json.Number, error) {
	dot := strings.LastIndexByte(instance.InstanceTypeId, '.')
	if dot < 0 {
		return "", volcPriceUnknown()
	}
	family, size := instance.InstanceTypeId[:dot], instance.InstanceTypeId[dot+1:]
	var found [][2]string
	body := map[string]any{"Product": "ECS", "ElementCode": family, "RegionCode": region, "MaxResults": 300}
	for page := 0; ; page++ {
		if page == volcMaxPricePages {
			return "", volcPriceUnknown()
		}
		var structure struct {
			ChargeItemList []volcChargeItem
			NextToken      string
		}
		if err := v.rpcDecode(ctx, cred, "billing", "cn-north-1", "ListProductStructure", nil, body, &structure); err != nil {
			return "", err
		}
		for _, item := range structure.ChargeItemList {
			code := [2]string{item.ConfigurationCode, item.ChargeItemCode}
			if item.matches(family, size, region, instance.ZoneId) && !slices.Contains(found, code) {
				found = append(found, code)
			}
		}
		if structure.NextToken == "" {
			break
		}
		body["NextToken"] = structure.NextToken
	}
	if len(found) != 1 {
		return "", volcPriceUnknown()
	}
	code := found[0]
	var quote struct {
		Currency   string
		ConfigList []struct {
			ConfigurationCode, ChargeItemCode string
			Price                             json.Number
		}
	}
	if err := v.rpcDecode(ctx, cred, "billing", "cn-north-1", "QueryPriceForPayAsYouGo", nil, map[string]any{
		"Product": "ECS",
		"ConfigList": []map[string]any{{
			"ConfigurationCode": code[0], "ChargeItemCode": code[1], "Quantity": 1, "Count": "1", "UseDuration": 1,
		}},
	}, &quote); err != nil {
		return "", err
	}
	if quote.Currency != "CNY" || len(quote.ConfigList) != 1 ||
		quote.ConfigList[0].ConfigurationCode != code[0] || quote.ConfigList[0].ChargeItemCode != code[1] {
		return "", volcPriceUnknown()
	}
	return quote.ConfigList[0].Price, nil
}

// spotPrice 取本可用区该规格最近一条市场价，单位是元/小时。
func (v volcengine) spotPrice(ctx context.Context, cred *OpsCredential, region string, instance volcInstance) (json.Number, error) {
	var price json.Number
	var latest time.Time
	params := url.Values{"InstanceTypeId": {instance.InstanceTypeId}, "ZoneId": {instance.ZoneId}, "MaxResults": {"1000"}}
	for page := 0; ; page++ {
		if page == volcMaxPricePages {
			return "", volcPriceUnknown()
		}
		var history struct {
			SpotPrices []struct {
				InstanceTypeId, ZoneId, Timestamp string
				SpotPrice                         json.Number
			}
			NextToken string
		}
		if err := v.rpc(ctx, cred, "ecs", region, "DescribeSpotPriceHistory", params, &history); err != nil {
			return "", err
		}
		for _, row := range history.SpotPrices {
			at, err := time.Parse(time.RFC3339, row.Timestamp)
			if err == nil && row.InstanceTypeId == instance.InstanceTypeId && row.ZoneId == instance.ZoneId && at.After(latest) {
				latest, price = at, row.SpotPrice
			}
		}
		if history.NextToken == "" {
			break
		}
		params.Set("NextToken", history.NextToken)
	}
	if latest.IsZero() {
		return "", volcPriceUnknown()
	}
	return price, nil
}
