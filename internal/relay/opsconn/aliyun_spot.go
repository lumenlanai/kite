package opsconn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

type aliArgs struct {
	cloudArgs
	ext.OpsServerOptions
	EIPID       string   `json:"eipId"`
	ReleaseEIP  *bool    `json:"releaseEip"`
	RealIPCIDRs []string `json:"realIpCidrs"`
	// status 是开机预览时读到的实例状态，只进预览哈希，不接受调用方传入。
	status    string
	diskLevel string // 开机预览读到的 ESSD 性能等级
}

const aliWebsite = "cloudflare-https"

var ErrAliyunPreviewStale = errors.New("ops_preview_stale")

type aliQuoteKey struct{}

func WithAliyunQuote(ctx context.Context, quote *ext.OpsServerQuote) context.Context {
	if quote == nil {
		return ctx
	}
	return context.WithValue(ctx, aliQuoteKey{}, quote)
}

func aliyunQuoteFrom(ctx context.Context) *ext.OpsServerQuote {
	quote, _ := ctx.Value(aliQuoteKey{}).(*ext.OpsServerQuote)
	return quote
}

type aliEffectKey struct{}

func WithAliyunEffect(ctx context.Context, fields json.RawMessage) context.Context {
	if len(fields) == 0 {
		return ctx
	}
	return context.WithValue(ctx, aliEffectKey{}, fields)
}

func checkAliyunEffect(ctx context.Context, fields []any) error {
	expected, _ := ctx.Value(aliEffectKey{}).(json.RawMessage)
	if len(expected) == 0 {
		return nil
	}
	actual, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if !bytes.Equal(expected, actual) {
		return ErrAliyunPreviewStale
	}
	return nil
}

func (in aliArgs) enhanced() bool {
	return in.Spot != nil || in.SystemDiskCategory != "" || in.PublicIP != "" ||
		in.Ingress == aliWebsite || len(in.Tags) > 0 || in.MetadataTokens != "" ||
		in.BandwidthMbps != 0 && in.BandwidthMbps != 5
}

func (in aliArgs) spec() ext.OpsServerSpec {
	return ext.OpsServerSpec{
		OpsServerOptions: in.OpsServerOptions,
		Region:           in.Region, Zone: in.Zone, Image: in.Image, InstanceType: in.InstanceType,
		Name: in.Name, DiskGiB: in.DiskGiB, BandwidthMbps: in.BandwidthMbps, SSHCIDRs: in.SSHCIDRs,
	}
}

func (in aliArgs) validate() error {
	if in.Ingress != "" && in.Ingress != "ssh-relay" && in.Ingress != aliWebsite ||
		in.PublicIP != "" && !slices.Contains([]string{"none", "ephemeral", "eip"}, in.PublicIP) ||
		in.MetadataTokens != "" && in.MetadataTokens != "required" ||
		in.BandwidthMbps < 0 || in.BandwidthMbps > 100 || len(in.Tags) > 5 {
		return ErrInput
	}
	for key, value := range in.Tags {
		lower := strings.ToLower(key)
		if key == "" || len(key) > 128 || len(value) > 128 || strings.HasPrefix(lower, "kite-") ||
			strings.HasPrefix(lower, "aliyun") || strings.HasPrefix(lower, "acs:") {
			return ErrInput
		}
	}
	if in.Spot != nil {
		spot := in.Spot
		if !slices.Contains([]string{"SpotAsPriceGo", "SpotWithPriceLimit"}, spot.Strategy) ||
			spot.DurationHours == nil || !slices.Contains([]int{0, 1}, *spot.DurationHours) ||
			!slices.Contains([]string{"Stop", "Terminate"}, spot.Interruption) {
			return ErrInput
		}
		if spot.Strategy == "SpotWithPriceLimit" {
			limit := positivePrice(spot.PriceLimit)
			if limit == nil || limit.Sign() == 0 || !new(big.Rat).Mul(limit, big.NewRat(1000, 1)).IsInt() {
				return ErrInput
			}
		} else if spot.PriceLimit != "" {
			return ErrInput
		}
	}
	return nil
}

func (a aliyun) cloudflareRanges(ctx context.Context) (*ext.OpsCloudflareRanges, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.cloudflare.com/client/v4/ips", nil)
	if err != nil {
		return nil, err
	}
	// This endpoint is anonymous and must never receive the Alibaba Cloud credential.
	if !a.entry.AllowsHost(req.URL.Hostname()) {
		return nil, ErrInput
	}
	resp, err := a.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &UpstreamError{Status: resp.StatusCode}
	}
	var envelope struct {
		Success bool
		Result  struct {
			IPv4 []string `json:"ipv4_cidrs"`
			ETag string   `json:"etag"`
		}
	}
	if json.NewDecoder(io.LimitReader(resp.Body, responseLimit)).Decode(&envelope) != nil || !envelope.Success {
		return nil, errBadReply
	}
	cidrs, err := aliCIDRs(envelope.Result.IPv4, true)
	if err != nil || len(cidrs) == 0 {
		return nil, errBadReply
	}
	raw, _ := json.Marshal(cidrs)
	digest := sha256.Sum256(raw)
	etag := envelope.Result.ETag
	if etag == "" {
		etag = resp.Header.Get("ETag")
	}
	return &ext.OpsCloudflareRanges{IPv4: cidrs, ETag: etag, SHA256: hex.EncodeToString(digest[:])}, nil
}

func (a aliyun) chooseSpotZone(ctx context.Context, cred *OpsCredential, spec ext.OpsServerSpec) (string, *float64, error) {
	candidates := map[string]bool{}
	if spec.Zone == "" {
		var stock struct {
			AvailableZones struct {
				AvailableZone []struct {
					ZoneID, StatusCategory string
					AvailableResources     struct {
						AvailableResource []struct {
							SupportedResources struct {
								SupportedResource []struct{ Value, StatusCategory string }
							}
						}
					}
				}
			}
		}
		params := url.Values{
			"DestinationResource": {"InstanceType"}, "InstanceType": {spec.InstanceType},
			"InstanceChargeType": {"PostPaid"}, "IoOptimized": {"optimized"}, "SpotStrategy": {spec.Spot.Strategy},
			"SpotDuration": {strconv.Itoa(*spec.Spot.DurationHours)},
		}
		if err := a.rpc(ctx, cred, "ecs", spec.Region, "DescribeAvailableResource", params, &stock); err != nil {
			return "", nil, err
		}
		for _, zone := range stock.AvailableZones.AvailableZone {
			if zone.StatusCategory != "WithStock" || !validRegion(zone.ZoneID) {
				continue
			}
			for _, resource := range zone.AvailableResources.AvailableResource {
				for _, item := range resource.SupportedResources.SupportedResource {
					if item.Value == spec.InstanceType && item.StatusCategory == "WithStock" {
						candidates[zone.ZoneID] = true
					}
				}
			}
		}
		if len(candidates) == 0 {
			return "", nil, &UpstreamError{Status: http.StatusConflict, VendorCode: "server_sold_out"}
		}
	} else {
		candidates[spec.Zone] = true
	}
	var advice struct {
		AvailableSpotZones struct {
			AvailableSpotZone []struct {
				ZoneID                 string
				AvailableSpotResources struct {
					AvailableSpotResource []struct {
						InstanceType     string
						InterruptionRate *float64
					}
				}
			}
		}
	}
	params := url.Values{"InstanceTypes.1": {spec.InstanceType}}
	if spec.Zone != "" {
		params.Set("ZoneId", spec.Zone)
	}
	if err := a.rpc(ctx, cred, "ecs", spec.Region, "DescribeSpotAdvice", params, &advice); err != nil {
		return "", nil, err
	}
	best := ""
	var rate *float64
	for _, zone := range advice.AvailableSpotZones.AvailableSpotZone {
		if !candidates[zone.ZoneID] {
			continue
		}
		for _, item := range zone.AvailableSpotResources.AvailableSpotResource {
			current := item.InterruptionRate
			if item.InstanceType == spec.InstanceType && current != nil && *current >= 0 && *current <= 100 &&
				(rate == nil || *current < *rate || *current == *rate && zone.ZoneID < best) {
				best, rate = zone.ZoneID, current
			}
		}
	}
	if rate == nil {
		return "", nil, errBadReply
	}
	return best, rate, nil
}

type aliECSPrice struct {
	TradePrice  json.Number
	Currency    string
	DetailInfos struct {
		DetailInfo []struct {
			Resource   string
			TradePrice json.RawMessage
		}
	}
	marketImage json.RawMessage
}

// aliAmount 取询价里的金额原文：没给记空串；不是数字的原样带回，positivePrice 认不出。
func aliAmount(raw json.RawMessage) json.Number {
	if string(raw) == "null" {
		return ""
	}
	return json.Number(strings.Trim(string(raw), `"`))
}

func aliNoCharge(raw json.RawMessage) bool {
	amount := aliAmount(raw)
	price := positivePrice(amount)
	return amount == "" || price != nil && price.Sign() == 0
}

func (a aliyun) ecsPrice(ctx context.Context, cred *OpsCredential, spec ext.OpsServerSpec, spot bool) (aliECSPrice, error) {
	params := url.Values{"InstanceType": {spec.InstanceType}, "ImageId": {spec.Image}, "ZoneId": {spec.Zone},
		"PriceUnit": {"Hour"}, "Amount": {"1"}, "InternetChargeType": {"PayByTraffic"},
		"InternetMaxBandwidthOut": {strconv.Itoa(aliECSBandwidth(spec))}, "SystemDisk.Size": {strconv.Itoa(spec.DiskGiB)}}
	if spec.SystemDiskCategory != "" {
		params.Set("SystemDisk.Category", spec.SystemDiskCategory)
	}
	if spec.SystemDiskPerformanceLevel != "" {
		params.Set("SystemDisk.PerformanceLevel", spec.SystemDiskPerformanceLevel)
	}
	if spot {
		setAliSpot(params, spec.Spot, false)
	}
	var quote struct {
		PriceInfo struct {
			Price        aliECSPrice
			RelatedPrice struct {
				MarketplaceImagePrice struct{ TradePrice json.RawMessage }
			}
		}
	}
	err := a.rpc(ctx, cred, "ecs", spec.Region, "DescribePrice", params, &quote)
	price := quote.PriceInfo.Price
	price.marketImage = quote.PriceInfo.RelatedPrice.MarketplaceImagePrice.TradePrice
	return price, err
}

func setAliSpot(params url.Values, spot *ext.OpsSpotOptions, create bool) {
	if spot == nil {
		return
	}
	params.Set("SpotStrategy", spot.Strategy)
	params.Set("SpotDuration", strconv.Itoa(*spot.DurationHours))
	if spot.PriceLimit != "" {
		params.Set("SpotPriceLimit", string(spot.PriceLimit))
	}
	if create {
		params.Set("SpotInterruptionBehavior", spot.Interruption)
	}
}

func aliECSBandwidth(spec ext.OpsServerSpec) int {
	if spec.PublicIP == "none" || spec.PublicIP == "eip" {
		return 0
	}
	return spec.BandwidthMbps
}

func aliTags(params url.Values, tags map[string]string, start int) {
	for i, key := range slices.Sorted(maps.Keys(tags)) {
		prefix := "Tag." + strconv.Itoa(start+i) + "."
		params.Set(prefix+"Key", key)
		params.Set(prefix+"Value", tags[key])
	}
}

func positivePrice(value json.Number) *big.Rat {
	price, ok := new(big.Rat).SetString(string(value))
	if !ok || price.Sign() < 0 {
		return nil
	}
	return price
}

func aliPriceCeiling(compute *big.Rat) json.Number {
	scaled := new(big.Rat).Mul(compute, big.NewRat(1200, 1))
	whole, remainder := new(big.Int), new(big.Int)
	whole.QuoRem(scaled.Num(), scaled.Denom(), remainder)
	if remainder.Sign() > 0 {
		whole.Add(whole, big.NewInt(1))
	}
	return json.Number(new(big.Rat).SetFrac(whole, big.NewInt(1000)).FloatString(3))
}

func (a aliyun) detailedPrices(ctx context.Context, cred *OpsCredential, spec ext.OpsServerSpec, rate *float64) (ext.OpsServerPrices, json.Number, error) {
	prices := ext.OpsServerPrices{InterruptionRate: rate}
	actual, err := a.ecsPrice(ctx, cred, spec, spec.Spot != nil)
	if err != nil {
		return prices, "", err
	}
	prices.Currency, prices.OnDemandPerHour = actual.Currency, actual.TradePrice
	extraCharge := !aliNoCharge(actual.marketImage)
	for _, detail := range actual.DetailInfos.DetailInfo {
		switch detail.Resource {
		case "instanceType":
			prices.ComputePerHour = aliAmount(detail.TradePrice)
		case "systemDisk":
			prices.DiskPerHour = aliAmount(detail.TradePrice)
		case "bandwidth":
			// 询价固定按流量，固定带宽的机器开机预览时已拒绝：这一项是流量单价，不是开机后每小时新增的费用。
		default:
			extraCharge = extraCharge || !aliNoCharge(detail.TradePrice)
		}
	}
	// 开机卡的新增运行费只取实例规格价；镜像等另收费时会少报，不出卡。只有开机带实例编号。
	if spec.InstanceID != "" && extraCharge {
		return prices, "", &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
	}
	if prices.Currency == "" || positivePrice(actual.TradePrice) == nil ||
		positivePrice(prices.DiskPerHour) == nil || positivePrice(prices.ComputePerHour) == nil {
		return prices, "", errBadReply
	}
	if spec.Spot != nil {
		regular, err := a.ecsPrice(ctx, cred, spec, false)
		if err != nil {
			return prices, "", err
		}
		if regular.Currency != actual.Currency || positivePrice(regular.TradePrice) == nil {
			return prices, "", errBadReply
		}
		prices.OnDemandPerHour = regular.TradePrice
	}
	if spec.PublicIP == "eip" {
		if err := a.eipPrices(ctx, cred, spec, &prices); err != nil {
			return prices, "", err
		}
	}
	return prices, actual.TradePrice, nil
}

func opsLocalized(key string, params agenttext.P) wire.LocalText {
	return wire.LocalText{ZH: agenttext.T(agenttext.ZH, key, params), EN: agenttext.T(agenttext.EN, key, params)}
}

func aliQuoteLines(quote ext.OpsServerQuote, start bool) []wire.LocalText {
	p := quote.Prices
	lines := make([]wire.LocalText, 0, 12)
	add := func(key string, amount json.Number) {
		if n := positivePrice(amount); n != nil {
			lines = append(lines, opsLocalized(key, agenttext.P{"price": p.Currency + " " + n.FloatString(4)}))
		}
	}
	compute, disk := "ops.price.compute", "ops.price.disk"
	if start {
		compute, disk = "ops.price.start_compute", "ops.price.running_disk"
	}
	add(compute, p.ComputePerHour)
	add(disk, p.DiskPerHour)
	add("ops.price.eip_bound", p.EIPBoundPerHour)
	add("ops.price.eip_idle", p.EIPIdlePerHour)
	add("ops.price.traffic", p.EIPTrafficPerGB)
	add("ops.price.on_demand", p.OnDemandPerHour)
	if p.EIPIdlePerHour != "" {
		lines = append(lines, opsLocalized("ops.price.eip_stopped", nil))
	}
	if quote.Spec.Spot != nil {
		add("ops.price.spot_ceiling", quote.PriceCeiling)
		notice := "ops.price.spot_stop"
		if quote.Spec.Spot.Interruption == "Terminate" {
			notice = "ops.price.spot_terminate"
		}
		lines = append(lines, opsLocalized(notice, nil))
		if p.InterruptionRate != nil {
			lines = append(lines, opsLocalized("ops.price.spot_rate", agenttext.P{"rate": fmt.Sprintf("%.2f%%", *p.InterruptionRate)}))
		}
	}
	if quote.Spec.Ingress == aliWebsite && !start {
		lines = append(lines, opsLocalized("ops.price.rebuild", nil))
	}
	return lines
}

func (a aliyun) enhancedQuote(ctx context.Context, cred *OpsCredential, in aliArgs, start bool) (json.RawMessage, error) {
	frozen := aliyunQuoteFrom(ctx)
	spec := in.spec()
	if frozen != nil && !start {
		spec = frozen.Spec
	}
	// 只有开机带实例编号和系统盘性能等级；新建请求的参数与报价里不出现它。
	if start {
		spec.InstanceID, spec.SystemDiskPerformanceLevel = in.InstanceID, in.diskLevel
	}
	if spec.InstanceType == "" || spec.DiskGiB <= 0 || !validRegion(spec.Region) {
		return nil, ErrInput
	}
	if !start {
		if spec.BandwidthMbps == 0 {
			spec.BandwidthMbps = 5
		}
		if spec.SystemDiskCategory == "" {
			spec.SystemDiskCategory = "cloud_efficiency"
		}
		if spec.PublicIP == "" {
			spec.PublicIP = "ephemeral"
		}
		if spec.Ingress == aliWebsite && spec.MetadataTokens == "" {
			spec.MetadataTokens = "required"
		}
	}
	if spec.Image == "" {
		var images struct {
			Images struct{ Image []struct{ ImageId string } }
		}
		if err := a.rpc(ctx, cred, "ecs", spec.Region, "DescribeImages", url.Values{
			"ImageFamily": {"acs:ubuntu_24_04_x64"}, "ImageOwnerAlias": {"system"}, "PageSize": {"10"},
		}, &images); err != nil {
			return nil, err
		}
		if len(images.Images.Image) == 0 {
			return nil, &UpstreamError{Status: http.StatusConflict, VendorCode: "server_sold_out"}
		}
		spec.Image = images.Images.Image[0].ImageId
	}
	var rate *float64
	if spec.Spot != nil {
		var err error
		spec.Zone, rate, err = a.chooseSpotZone(ctx, cred, spec)
		if err != nil {
			return nil, err
		}
	} else if spec.Zone == "" {
		var available struct {
			AvailableZones struct{ AvailableZone []struct{ ZoneId string } }
		}
		if err := a.rpc(ctx, cred, "ecs", spec.Region, "DescribeAvailableResource", url.Values{
			"DestinationResource": {"InstanceType"}, "InstanceType": {spec.InstanceType}, "InstanceChargeType": {"PostPaid"}, "IoOptimized": {"optimized"},
		}, &available); err != nil {
			return nil, err
		}
		if len(available.AvailableZones.AvailableZone) == 0 {
			return nil, &UpstreamError{Status: http.StatusConflict, VendorCode: "server_sold_out"}
		}
		spec.Zone = available.AvailableZones.AvailableZone[0].ZoneId
	}
	if spec.Ingress == aliWebsite {
		live, err := a.cloudflareRanges(ctx)
		if err != nil {
			return nil, err
		}
		if spec.Cloudflare != nil {
			if spec.Cloudflare.SHA256 != live.SHA256 {
				return nil, ErrAliyunPreviewStale
			}
		} else {
			spec.Cloudflare = live
		}
	}
	prices, total, err := a.detailedPrices(ctx, cred, spec, rate)
	if err != nil {
		return nil, err
	}
	quote := ext.OpsServerQuote{Spec: spec, Prices: prices}
	if spec.Spot != nil {
		quote.PriceCeiling = aliPriceCeiling(positivePrice(prices.ComputePerHour))
	}
	if frozen != nil {
		quote.PriceCeiling = frozen.PriceCeiling
		if !aliQuoteStillValid(*frozen, quote) {
			return nil, ErrAliyunPreviewStale
		}
	}
	label := "ops.preview.create_server"
	if start {
		label = "ops.preview.start_server"
	}
	estimate := moneyMinor(total, 730, prices.Currency)
	if start {
		total = prices.ComputePerHour
		estimate = nil
	}
	unit := moneyMinor(total, 1, prices.Currency)
	if unit == nil {
		return nil, errBadReply
	}
	lines, hashFields := aliQuoteLines(quote, start), []any{spec, quote.PriceCeiling}
	if start {
		// 开机卡第一行写清是哪台机器；实例状态变了，旧卡按过期处理。
		target := strings.Trim(spec.Name+" · "+spec.InstanceID+" · "+spec.Region, " ·")
		lines = append([]wire.LocalText{{ZH: target, EN: target}}, lines...)
		hashFields = append(hashFields, in.status)
	}
	view := struct {
		wire.OpsPreview
		HashFields  []any              `json:"hashFields"`
		Spec        ext.OpsServerSpec  `json:"spec"`
		ServerQuote ext.OpsServerQuote `json:"serverQuote"`
	}{
		OpsPreview: wire.OpsPreview{
			Summary: wire.LocalText{ZH: agenttext.T(agenttext.ZH, label, nil), EN: agenttext.T(agenttext.EN, label, nil)},
			Lines:   lines,
			Quote:   &wire.OpsQuote{Unit: *unit, Per: "hour", MonthlyEstimate: estimate},
		},
		HashFields: hashFields, Spec: spec, ServerQuote: quote,
	}
	return json.Marshal(view)
}

func aliQuoteStillValid(frozen, current ext.OpsServerQuote) bool {
	before, _ := json.Marshal(frozen.Spec)
	after, _ := json.Marshal(current.Spec)
	if string(before) != string(after) {
		return false
	}
	f, c := frozen.Prices, current.Prices
	if f.Currency != c.Currency || !sameAliPrice(f.DiskPerHour, c.DiskPerHour) ||
		!sameAliPrice(f.EIPBoundPerHour, c.EIPBoundPerHour) || !sameAliPrice(f.EIPIdlePerHour, c.EIPIdlePerHour) ||
		!sameAliPrice(f.EIPTrafficPerGB, c.EIPTrafficPerGB) {
		return false
	}
	if frozen.Spec.Spot == nil {
		return sameAliPrice(f.ComputePerHour, c.ComputePerHour)
	}
	limit := positivePrice(frozen.PriceCeiling)
	return limit != nil && positivePrice(c.ComputePerHour).Cmp(limit) <= 0
}

func sameAliPrice(a, b json.Number) bool {
	if a == "" || b == "" {
		return a == b
	}
	x, y := positivePrice(a), positivePrice(b)
	return x != nil && y != nil && x.Cmp(y) == 0
}

func (a aliyun) eipPrices(ctx context.Context, cred *OpsCredential, spec ext.OpsServerSpec, prices *ext.OpsServerPrices) error {
	modules := []struct {
		code, binding string
		result        *json.Number
	}{
		{"InternetChargeType", "", &prices.EIPTrafficPerGB},
		{"InstanceRent", "BINDED", &prices.EIPBoundPerHour},
		{"InstanceRent", "UNBIND", &prices.EIPIdlePerHour},
	}
	for _, module := range modules {
		region := spec.Region
		if region == "us-west-1" {
			region = "us-west-ot7-a01"
		}
		config, priceType := "Region:"+region+",ISP:BGP,netmode:public,InternetChargeType:1", "Usage"
		if module.binding != "" {
			config, priceType = "Region:"+region+",ISP:BGP,BindedECS:"+module.binding+",InstanceRent:1", "Hour"
		}
		var bill struct {
			Data struct {
				Currency      string
				ModuleDetails struct {
					ModuleDetail []struct {
						ModuleCode        string
						CostAfterDiscount json.Number
					}
				}
			}
		}
		params := url.Values{"ProductCode": {"eip"}, "SubscriptionType": {"PayAsYouGo"},
			"Region": {spec.Region}, "ModuleList.1.ModuleCode": {module.code}, "ModuleList.1.Config": {config}, "ModuleList.1.PriceType": {priceType}}
		if err := a.rpc(ctx, cred, "bss", "", "GetPayAsYouGoPrice", params, &bill); err != nil {
			return err
		}
		if bill.Data.Currency != "" && bill.Data.Currency != prices.Currency {
			return errBadReply
		}
		for _, row := range bill.Data.ModuleDetails.ModuleDetail {
			if row.ModuleCode == module.code {
				*module.result = row.CostAfterDiscount
			}
		}
		if positivePrice(*module.result) == nil {
			return errBadReply
		}
	}
	return nil
}
