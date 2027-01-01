package opsconn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type aliEIP struct {
	AllocationId, IpAddress, InstanceId, InstanceType, Status, Bandwidth string
	InternetChargeType, ChargeType, ISP                                  string
}

func (a aliyun) eips(ctx context.Context, cred *OpsCredential, region string, params url.Values) ([]aliEIP, error) {
	var out struct {
		TotalCount   int
		EipAddresses struct{ EipAddress []aliEIP }
	}
	if err := a.rpc(ctx, cred, "vpc", region, "DescribeEipAddresses", params, &out); err != nil {
		return nil, err
	}
	if out.TotalCount > len(out.EipAddresses.EipAddress) {
		return nil, errBadReply
	}
	return out.EipAddresses.EipAddress, nil
}

func (a aliyun) eip(ctx context.Context, cred *OpsCredential, region, id string) (aliEIP, error) {
	rows, err := a.eips(ctx, cred, region, url.Values{"AllocationId": {id}})
	if err != nil {
		return aliEIP{}, err
	}
	if len(rows) != 1 || rows[0].AllocationId != id {
		return aliEIP{}, ErrInstanceMissing
	}
	return rows[0], nil
}

func aliWait(ctx context.Context, probe func(context.Context) (bool, error)) error {
	policy := schedule.RetryPolicy{Budget: 60 * time.Second, InitialInterval: time.Second}
	return schedule.Retry(ctx, "ops.aliyun.transition", policy, func(attempt context.Context) (bool, error) {
		done, err := probe(attempt)
		if done || err != nil {
			return false, err
		}
		return true, context.DeadlineExceeded
	})
}

func (a aliyun) allocateEIP(ctx context.Context, cred *OpsCredential, spec ext.OpsServerSpec, callID string) (aliEIP, error) {
	found, err := a.eips(ctx, cred, spec.Region, url.Values{"Tag.1.Key": {"kite-call"}, "Tag.1.Value": {callID}})
	if err != nil {
		return aliEIP{}, err
	}
	if len(found) > 1 {
		return aliEIP{}, errBadReply
	}
	if len(found) == 1 {
		return found[0], nil
	}
	params := url.Values{"ChargeType": {"PostPaid"}, "InternetChargeType": {"PayByTraffic"}, "ISP": {"BGP"},
		"Bandwidth": {strconv.Itoa(spec.BandwidthMbps)}, "ClientToken": {callID}, "Tag.1.Key": {"kite-call"}, "Tag.1.Value": {callID}}
	aliTags(params, spec.Tags, 2)
	var allocated aliEIP
	if err := a.rpc(ctx, cred, "vpc", spec.Region, "AllocateEipAddress", params, &allocated); err != nil {
		return aliEIP{}, err
	}
	if allocated.AllocationId == "" {
		return aliEIP{}, errBadReply
	}
	return allocated, nil
}

func (a aliyun) waitEIP(ctx context.Context, cred *OpsCredential, region, id, instance, status string) (aliEIP, error) {
	var result aliEIP
	err := aliWait(ctx, func(attempt context.Context) (bool, error) {
		row, err := a.eip(attempt, cred, region, id)
		if errors.Is(err, ErrInstanceMissing) {
			return false, nil
		}
		result = row
		return row.InstanceId == instance && row.Status == status && row.IpAddress != "", err
	})
	return result, err
}

func (a aliyun) bindEIP(ctx context.Context, cred *OpsCredential, region, id, instance, callID string) (aliEIP, error) {
	params := url.Values{"AllocationId": {id}, "InstanceId": {instance}, "InstanceType": {"EcsInstance"}, "ClientToken": {callID}}
	if err := a.rpc(ctx, cred, "vpc", region, "AssociateEipAddress", params, nil); err != nil {
		return aliEIP{}, err
	}
	return a.waitEIP(ctx, cred, region, id, instance, "InUse")
}

func (a aliyun) detachEIP(ctx context.Context, cred *OpsCredential, region, id, instance, callID string) error {
	params := url.Values{"AllocationId": {id}, "InstanceId": {instance}, "InstanceType": {"EcsInstance"}, "ClientToken": {callID}}
	if err := a.rpc(ctx, cred, "vpc", region, "UnassociateEipAddress", params, nil); err != nil {
		return err
	}
	_, err := a.waitEIP(ctx, cred, region, id, "", "Available")
	return err
}

func (a aliyun) associateEIP(ctx context.Context, cred *OpsCredential, in aliArgs, tool, callID string) (json.RawMessage, error) {
	if in.EIPID == "" || in.InstanceID == "" || callID == "" {
		return nil, ErrInput
	}
	eip, err := a.eip(ctx, cred, in.Region, in.EIPID)
	if err != nil {
		return nil, err
	}
	target, err := a.instance(ctx, cred, in.cloudArgs)
	if err != nil {
		return nil, err
	}
	if eip.InstanceId != "" && eip.InstanceType != "EcsInstance" || target.Status != "Running" ||
		len(target.PublicIpAddress.IpAddress) != 0 || eip.Status != "Available" && eip.Status != "InUse" {
		return nil, ErrInput
	}
	var replaced aliEIP
	if id := target.EipAddress.AllocationId; id != "" && id != in.EIPID {
		replaced, err = a.eip(ctx, cred, in.Region, id)
		if err != nil {
			return nil, err
		}
		if replaced.InstanceId != in.InstanceID || replaced.InstanceType != "EcsInstance" || replaced.Status != "InUse" {
			return nil, ErrAliyunPreviewStale
		}
	}
	fields := []any{eip.AllocationId, eip.IpAddress, eip.InstanceId, target.InstanceID, replaced.AllocationId, replaced.IpAddress}
	if tool == "preview_associate_eip" {
		lines := []wire.LocalText{{ZH: eip.IpAddress + " → " + target.InstanceName, EN: eip.IpAddress + " → " + target.InstanceName}}
		if replaced.AllocationId != "" {
			lines = append(lines, opsLocalized("ops.eip.replaced", agenttext.P{"ip": replaced.IpAddress}))
		}
		return json.Marshal(cloudQuote{OpsPreview: wire.OpsPreview{Summary: opsLocalized("ops.eip.attach", nil), Lines: lines},
			HashFields: fields})
	}
	if err := checkAliyunEffect(ctx, fields); err != nil {
		return nil, err
	}
	if eip.InstanceId == in.InstanceID {
		return json.Marshal(eipReceipt(eip))
	}
	if replaced.AllocationId != "" {
		if err := a.detachEIP(ctx, cred, in.Region, replaced.AllocationId, in.InstanceID, callID+"-old"); err != nil {
			return nil, err
		}
	}
	if eip.InstanceId != "" {
		if err := a.detachEIP(ctx, cred, in.Region, in.EIPID, eip.InstanceId, callID); err != nil {
			return nil, err
		}
	}
	bound, err := a.bindEIP(ctx, cred, in.Region, in.EIPID, in.InstanceID, callID)
	if err != nil {
		return nil, err
	}
	if bound.IpAddress != eip.IpAddress {
		return nil, errBadReply
	}
	return json.Marshal(eipReceipt(bound))
}

func eipReceipt(eip aliEIP) map[string]string {
	return map[string]string{"eipId": eip.AllocationId, "publicIpAddress": eip.IpAddress, "instanceId": eip.InstanceId}
}

func (a aliyun) releaseEIP(ctx context.Context, cred *OpsCredential, region, id, instance, callID string) error {
	row, err := a.eip(ctx, cred, region, id)
	if errors.Is(err, ErrInstanceMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.InstanceId != "" {
		if row.InstanceId != instance || row.InstanceType != "EcsInstance" {
			return ErrAliyunPreviewStale
		}
		if err := a.detachEIP(ctx, cred, region, id, instance, callID); err != nil {
			return err
		}
	} else if row.Status != "Available" {
		return ErrAliyunPreviewStale
	}
	return a.rpc(ctx, cred, "vpc", region, "ReleaseEipAddress", url.Values{"AllocationId": {id}, "ClientToken": {callID}}, nil)
}

func (a aliyun) previewStart(ctx context.Context, cred *OpsCredential, in aliArgs) (json.RawMessage, error) {
	instance, err := a.instance(ctx, cred, in.cloudArgs)
	if err != nil {
		return nil, err
	}
	in.InstanceType, in.Image, in.Name, in.Zone = instance.InstanceType, instance.ImageID, instance.InstanceName, instance.ZoneID
	// 卡上写的和确认后下发的用同一份实例编号，取云厂商返回的这一台。
	in.InstanceID, in.status = instance.InstanceID, instance.Status
	if instance.SpotStrategy == "" || instance.InstanceChargeType != "PostPaid" || instance.InternetMaxBandwidthOut == nil {
		return nil, &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
	}
	in.BandwidthMbps = *instance.InternetMaxBandwidthOut
	// 公网带宽只按流量询价；按固定带宽计费的机器会被少报，不出卡。
	if in.BandwidthMbps > 0 && instance.InternetChargeType != "PayByTraffic" {
		return nil, &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
	}
	if instance.SpotStrategy != "NoSpot" {
		in.Spot = &ext.OpsSpotOptions{Strategy: instance.SpotStrategy, DurationHours: instance.SpotDuration,
			Interruption: instance.SpotInterruptionBehavior}
		if instance.SpotStrategy == "SpotWithPriceLimit" {
			in.Spot.PriceLimit = instance.SpotPriceLimit
		}
		if in.validate() != nil {
			return nil, &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
		}
	}
	disks, err := a.disks(ctx, cred, in.cloudArgs)
	if err != nil {
		return nil, err
	}
	for _, disk := range disks {
		// Until all disk attributes can be priced, do not underquote extra disks.
		if disk.Type != "system" || disk.Category == "" || disk.Size <= 0 || disk.DiskChargeType != "PostPaid" || in.DiskGiB != 0 {
			return nil, &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
		}
		in.DiskGiB, in.SystemDiskCategory = disk.Size, disk.Category
		// ESSD 云盘的单价随性能等级走，读不到就不猜默认档。其它类别返回的等级不算数。
		if disk.Category == "cloud_essd" {
			if disk.PerformanceLevel == "" {
				return nil, &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
			}
			in.diskLevel = disk.PerformanceLevel
		}
	}
	if in.DiskGiB == 0 {
		return nil, &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
	}
	in.PublicIP = "ephemeral"
	if in.BandwidthMbps == 0 {
		in.PublicIP = "none"
	}
	addresses, err := a.eips(ctx, cred, in.Region, url.Values{"AssociatedInstanceId": {in.InstanceID}, "AssociatedInstanceType": {"EcsInstance"}})
	if err != nil {
		return nil, err
	}
	if len(addresses) > 1 || len(addresses) == 0 && instance.EipAddress.AllocationId != "" {
		return nil, &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
	}
	if len(addresses) == 1 {
		row := addresses[0]
		bandwidth, err := strconv.Atoi(row.Bandwidth)
		if err != nil || bandwidth <= 0 || row.AllocationId == "" || row.InstanceId != in.InstanceID ||
			row.ISP != "BGP" || row.InternetChargeType != "PayByTraffic" || row.ChargeType != "PostPaid" {
			return nil, &UpstreamError{Status: http.StatusBadGateway, VendorCode: "server_billing_unknown"}
		}
		in.PublicIP, in.BandwidthMbps, in.EIPID = "eip", bandwidth, row.AllocationId
	}
	return a.enhancedQuote(ctx, cred, in, true)
}
