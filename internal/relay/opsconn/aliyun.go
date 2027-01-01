package opsconn

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

type aliyun struct{ transport }

type aliInstance struct {
	InstanceID, InstanceName, InstanceType, ImageID, RegionID, ZoneID, Status string
	InstanceChargeType, InternetChargeType                                    string
	SpotStrategy, SpotInterruptionBehavior                                    string
	SpotPriceLimit                                                            json.Number
	SpotDuration, InternetMaxBandwidthOut                                     *int
	DeletionProtection                                                        bool
	SecurityGroupIds                                                          struct{ SecurityGroupId []string }
	PublicIpAddress                                                           struct{ IpAddress []string }
	EipAddress                                                                struct{ AllocationId, IpAddress string }
	Tags                                                                      struct {
		Tag []struct{ TagKey, TagValue string }
	}
}

type aliInstances struct {
	TotalCount int
	Instances  struct{ Instance []aliInstance }
}

func (a aliyun) Call(ctx context.Context, cred *OpsCredential, tool string, args json.RawMessage, callID string) (json.RawMessage, error) {
	var in aliArgs
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	if in.Region == "" && (tool == "preview_start_server" || tool == "start_server" || tool == "check_ingress_profile" || tool == "preview_sync_ingress_profile" || tool == "sync_ingress_profile" || tool == "associate_eip" || tool == "preview_associate_eip") {
		if err := a.resolveStartRegion(ctx, cred, &in.cloudArgs); err != nil {
			return nil, err
		}
	}
	if in.Region == "" {
		in.Region = "cn-hangzhou"
	}
	if !validRegion(in.Region) {
		return nil, ErrInput
	}
	if err := in.validate(); err != nil {
		return nil, err
	}
	params := url.Values{"RegionId": {in.Region}}
	switch tool {
	case "get_account", "get_billing":
		return a.billing(ctx, cred, tool == "get_billing")
	case "list_resources":
		return a.resources(ctx, cred, in.cloudArgs)
	case "list_network":
		return a.networkList(ctx, cred, in.Region)
	case "quote_server":
		if in.enhanced() || aliyunQuoteFrom(ctx) != nil {
			return a.enhancedQuote(ctx, cred, in, false)
		}
		return a.quote(ctx, cred, in.cloudArgs, false)
	case "preview_start_server":
		return a.previewStart(ctx, cred, in)
	case "check_ingress_profile", "preview_sync_ingress_profile", "sync_ingress_profile":
		return a.ingressProfile(ctx, cred, in, tool)
	case "preview_associate_eip", "associate_eip":
		return a.associateEIP(ctx, cred, in, tool, callID)
	case "ensure_network":
		network, err := a.ensureNetwork(ctx, cred, in.cloudArgs, callID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(network)
	case "create_server":
		return a.create(ctx, cred, in, callID)
	case "stop_server", "start_server":
		if in.InstanceID == "" {
			return nil, ErrInput
		}
		params.Set("InstanceId", in.InstanceID)
		action := "StopInstance"
		if tool == "start_server" {
			action = "StartInstance"
		}
		result, err := a.rpcRaw(ctx, cred, "ecs", in.Region, action, params)
		if err != nil || tool != "start_server" || aliyunQuoteFrom(ctx) == nil {
			return result, err
		}
		return appendAliReceipt(result, "prices", aliyunQuoteFrom(ctx).Prices)
	case "preview_release_server":
		return a.releasePreview(ctx, cred, in)
	case "release_server":
		if in.InstanceID == "" || callID == "" {
			return nil, ErrInput
		}
		instance, err := a.instance(ctx, cred, in.cloudArgs)
		if err != nil {
			return nil, err
		}
		if instance.DeletionProtection || strings.EqualFold(instance.InstanceChargeType, "PrePaid") {
			return nil, &UpstreamError{Status: http.StatusConflict, VendorCode: "server_release_blocked"}
		}
		disks, err := a.disks(ctx, cred, in.cloudArgs)
		if err != nil {
			return nil, err
		}
		if in.DeleteDisks != nil {
			for _, disk := range disks {
				if disk.Type == "system" && disk.DeleteWithInstance != *in.DeleteDisks {
					if err := a.rpc(ctx, cred, "ecs", in.Region, "ModifyDiskAttribute", url.Values{
						"DiskId": {disk.DiskId}, "DeleteWithInstance": {strconv.FormatBool(*in.DeleteDisks)},
					}, nil); err != nil {
						return nil, err
					}
				}
			}
		}
		if in.ReleaseEIP != nil && *in.ReleaseEIP {
			expected := reconcileTarget(ctx).ReleaseEIPID
			if expected != instance.EipAddress.AllocationId {
				return nil, ErrAliyunPreviewStale
			}
			if expected != "" {
				if err := a.releaseEIP(ctx, cred, in.Region, expected, in.InstanceID, callID); err != nil {
					return nil, err
				}
			}
		}
		params.Set("InstanceId.1", in.InstanceID)
		params.Set("Force", "true")
		params.Set("ForceStop", "false")
		params.Set("ClientToken", callID)
		return a.rpcRaw(ctx, cred, "ecs", in.Region, "DeleteInstances", params)
	case "list_dns_records":
		if in.Domain == "" {
			return nil, ErrInput
		}
		page, err := nextPage(in.Cursor)
		if err != nil {
			return nil, err
		}
		return a.rpcRaw(ctx, cred, "alidns", "", "DescribeDomainRecords", url.Values{
			"DomainName": {in.Domain}, "PageSize": {"50"}, "PageNumber": {strconv.Itoa(page)},
		})
	default:
		return nil, ErrUnknownTool
	}
}

func (a aliyun) HashFields(tool string, raw json.RawMessage) []byte {
	return cloudPreviewHash(tool, raw)
}

func (a aliyun) Reconcile(ctx context.Context, cred *OpsCredential, tool, callID string) (Outcome, error) {
	target := reconcileTarget(ctx)
	if tool != "create_server" && target.InstanceID != "" && validRegion(target.Region) {
		instance, err := a.instance(ctx, cred, cloudArgs{Region: target.Region, InstanceID: target.InstanceID})
		if tool == "release_server" && errors.Is(err, ErrInstanceMissing) {
			if err := a.cleanupReleasedGroups(ctx, cred, target); err != nil {
				return Outcome{Status: "unknown"}, err
			}
			return Outcome{Status: "succeeded"}, nil
		}
		if err == nil && (tool == "start_server" && instance.Status == "Running" || tool == "stop_server" && instance.Status == "Stopped") {
			return Outcome{Status: "succeeded"}, nil
		}
		return Outcome{Status: "unknown"}, err
	}
	regions := a.entry.Regions
	if validRegion(target.Region) {
		regions = []string{target.Region}
	}
	for _, region := range regions {
		if tool == "ensure_network" {
			network, err := a.networkByCall(ctx, cred, region, callID)
			if err != nil {
				return Outcome{Status: "unknown"}, err
			}
			if network.SecurityGroupID != "" && network.SubnetID != "" {
				result, _ := json.Marshal(network)
				return Outcome{Status: "succeeded", Result: result}, nil
			}
			continue
		}
		if tool != "create_server" {
			break
		}
		var found aliInstances
		if err := a.rpc(ctx, cred, "ecs", region, "DescribeInstances", url.Values{
			"Tag.1.Key": {"kite-call"}, "Tag.1.Value": {callID}, "PageSize": {"10"},
		}, &found); err != nil {
			return Outcome{Status: "unknown"}, err
		}
		if len(found.Instances.Instance) == 1 {
			id := found.Instances.Instance[0].InstanceID
			if target.NeedsEIP {
				spec := aliyunQuoteFrom(ctx)
				if spec == nil || found.Instances.Instance[0].Status != "Running" {
					return Outcome{Status: "unknown"}, nil
				}
				address, err := a.allocateEIP(ctx, cred, spec.Spec, callID)
				if err != nil {
					return Outcome{Status: "unknown"}, err
				}
				if address.InstanceId == "" && address.Status == "Available" {
					address, err = a.bindEIP(ctx, cred, region, address.AllocationId, id, callID)
					if err != nil {
						return Outcome{Status: "unknown"}, err
					}
				}
				if address.InstanceId != id || address.Status != "InUse" || address.IpAddress == "" {
					return Outcome{Status: "unknown"}, nil
				}
				receipt := eipReceipt(address)
				receipt["region"] = region
				result, _ := json.Marshal(receipt)
				return Outcome{Status: "succeeded", Result: result}, nil
			}

			result, _ := json.Marshal(cloudCreated{InstanceID: id, Region: region})
			return Outcome{Status: "succeeded", Result: result}, nil
		}
	}
	return Outcome{Status: "unknown"}, nil
}

func (a aliyun) rpc(ctx context.Context, cred *OpsCredential, product, region, action string, parameters url.Values, dest any) error {
	raw, err := a.rpcRaw(ctx, cred, product, region, action, parameters)
	if err != nil {
		return err
	}
	if dest != nil && json.Unmarshal(raw, dest) != nil {
		return errBadReply
	}
	return nil
}

func (a aliyun) rpcRaw(ctx context.Context, cred *OpsCredential, product, region, action string, parameters url.Values) (json.RawMessage, error) {
	var host, version string
	switch product {
	case "ecs":
		host, version = "ecs."+region+".aliyuncs.com", "2014-05-26"
	case "vpc":
		host, version = "vpc."+region+".aliyuncs.com", "2016-04-28"
	case "bss":
		host, version = "business.aliyuncs.com", "2017-12-14"
	case "alidns":
		host, version = "alidns.aliyuncs.com", "2015-01-09"
	default:
		return nil, ErrUnknownTool
	}
	// cn-hangzhou 使用官方公网接入点，同地域默认域名可能解析到非公网地址。
	if region == "cn-hangzhou" {
		switch product {
		case "ecs":
			host = "ecs-cn-hangzhou.aliyuncs.com"
		case "vpc":
			host = "vpc.aliyuncs.com"
		}
	}
	if parameters == nil {
		parameters = make(url.Values)
	}
	if region != "" {
		parameters.Set("RegionId", region)
	}
	parameters.Set("Action", action)
	parameters.Set("Version", version)
	parameters.Set("Format", "JSON")
	parameters.Set("AccessKeyId", string(cred.Bytes("access_key_id")))
	parameters.Set("SignatureMethod", "HMAC-SHA1")
	parameters.Set("SignatureVersion", "1.0")
	parameters.Set("SignatureNonce", uuid.NewString())
	parameters.Set("Timestamp", time.Now().UTC().Format("2006-01-02T15:04:05Z"))
	parameters.Set("Signature", signRPC(parameters, cred.Bytes("access_key_secret")))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+"/", strings.NewReader(parameters.Encode()))
	if err != nil {
		return nil, ErrInput
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, raw, err := a.request(req, cred)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Code, Message string
		Success       *bool
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return nil, errBadReply
	}
	if status < 200 || status >= 300 || envelope.Success != nil && !*envelope.Success {
		return nil, &UpstreamError{Status: status, VendorCode: envelope.Code, Reason: envelope.Message}
	}
	return raw, nil
}

func signRPC(parameters url.Values, secret []byte) string {
	encode := func(s string) string { return strings.ReplaceAll(s, "+", "%20") }
	canonical := encode(parameters.Encode())
	key := append(append([]byte(nil), secret...), '&')
	defer clear(key)
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write([]byte("POST&%2F&" + encode(url.QueryEscape(canonical))))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (a aliyun) billing(ctx context.Context, cred *OpsCredential, includeBills bool) (json.RawMessage, error) {
	var balance struct {
		Data struct {
			AvailableAmount json.Number
			Currency        string
		}
	}
	if err := a.rpc(ctx, cred, "bss", "", "QueryAccountBalance", nil, &balance); err != nil {
		return nil, err
	}
	if !includeBills {
		return json.Marshal(map[string]string{"account": "Alibaba Cloud", "currency": balance.Data.Currency})
	}
	now := time.Now().UTC()
	view := wire.OpsBilling{Status: "ok", Balance: moneyMinor(balance.Data.AvailableAmount, 1, balance.Data.Currency), FetchedAt: now.Format(time.RFC3339)}
	for _, month := range []struct {
		date time.Time
		out  **wire.Money
	}{
		{now, &view.MonthToDate}, {time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, time.UTC), &view.LastMonth},
	} {
		var bill struct {
			Data struct {
				PretaxAmount json.Number
				Currency     string
				Items        struct {
					Item []struct {
						ProductName  string
						PretaxAmount json.Number
					}
				}
			}
		}
		if err := a.rpc(ctx, cred, "bss", "", "QueryBillOverview", url.Values{"BillingCycle": {month.date.Format("2006-01")}}, &bill); err != nil {
			return nil, err
		}
		currency := bill.Data.Currency
		if currency == "" {
			currency = balance.Data.Currency
		}
		*month.out = moneyMinor(bill.Data.PretaxAmount, 1, currency)
		if month.out == &view.MonthToDate {
			for _, line := range bill.Data.Items.Item {
				if amount := moneyMinor(line.PretaxAmount, 1, currency); amount != nil {
					view.Items = append(view.Items, wire.OpsBillItem{Label: line.ProductName, Amount: *amount})
				}
			}
			view.Items = topBillItems(view.Items)
		}
	}
	view.Forecast = billForecast(view.MonthToDate, now)
	return json.Marshal(view)
}

func (a aliyun) quote(ctx context.Context, cred *OpsCredential, in cloudArgs, start bool) (json.RawMessage, error) {
	if in.InstanceType == "" {
		return nil, ErrInput
	}
	if in.BandwidthMbps == 0 {
		in.BandwidthMbps = 5
	}
	if in.Image == "" {
		var response struct {
			Images struct{ Image []struct{ ImageId string } }
		}
		if err := a.rpc(ctx, cred, "ecs", in.Region, "DescribeImages", url.Values{
			"ImageFamily": {"acs:ubuntu_24_04_x64"}, "ImageOwnerAlias": {"system"}, "PageSize": {"10"},
		}, &response); err != nil {
			return nil, err
		}
		if len(response.Images.Image) == 0 {
			return nil, &UpstreamError{Status: http.StatusConflict, VendorCode: "server_sold_out"}
		}
		in.Image = response.Images.Image[0].ImageId
	}
	if !start && in.Zone == "" {
		var response struct {
			AvailableZones struct{ AvailableZone []struct{ ZoneId string } }
		}
		if err := a.rpc(ctx, cred, "ecs", in.Region, "DescribeAvailableResource", url.Values{
			"DestinationResource": {"InstanceType"}, "InstanceType": {in.InstanceType}, "InstanceChargeType": {"PostPaid"}, "IoOptimized": {"optimized"},
		}, &response); err != nil {
			return nil, err
		}
		if len(response.AvailableZones.AvailableZone) == 0 {
			return nil, &UpstreamError{Status: http.StatusConflict, VendorCode: "server_sold_out"}
		}
		in.Zone = response.AvailableZones.AvailableZone[0].ZoneId
	}
	params := url.Values{"InstanceType": {in.InstanceType}, "PriceUnit": {"Hour"}, "Amount": {"1"},
		"ImageId": {in.Image}, "InternetChargeType": {"PayByTraffic"}, "InternetMaxBandwidthOut": {strconv.Itoa(in.BandwidthMbps)}}
	if in.DiskGiB > 0 {
		params.Set("SystemDisk.Size", strconv.Itoa(in.DiskGiB))
	}
	if in.Zone != "" {
		params.Set("ZoneId", in.Zone)
	}
	var quote struct {
		PriceInfo struct {
			Price struct {
				TradePrice json.Number
				Currency   string
			}
		}
	}
	if err := a.rpc(ctx, cred, "ecs", in.Region, "DescribePrice", params, &quote); err != nil {
		return nil, err
	}
	price := quote.PriceInfo.Price
	unit, estimate := moneyMinor(price.TradePrice, 1, price.Currency), moneyMinor(price.TradePrice, 730, price.Currency)
	if start {
		return cloudPreview(agenttext.T(agenttext.ZH, "ops.preview.start_server", nil), agenttext.T(agenttext.EN, "ops.preview.start_server", nil), in, unit, nil, estimate, in.InstanceID, in.InstanceType, price.TradePrice, price.Currency)
	}
	return cloudPreview(agenttext.T(agenttext.ZH, "ops.preview.create_server", nil), agenttext.T(agenttext.EN, "ops.preview.create_server", nil), in, unit, nil, estimate, in.InstanceType, in.Region, in.Image, in.DiskGiB,
		in.BandwidthMbps, price.TradePrice, price.Currency)
}

var ErrInstanceMissing = errors.New("server instance not found")

func (a aliyun) instance(ctx context.Context, cred *OpsCredential, in cloudArgs) (aliInstance, error) {
	if in.InstanceID == "" {
		return aliInstance{}, ErrInput
	}
	var response aliInstances
	ids, _ := json.Marshal([]string{in.InstanceID})
	if err := a.rpc(ctx, cred, "ecs", in.Region, "DescribeInstances", url.Values{"InstanceIds": {string(ids)}}, &response); err != nil {
		return aliInstance{}, err
	}
	if len(response.Instances.Instance) == 0 {
		return aliInstance{}, ErrInstanceMissing
	}
	return response.Instances.Instance[0], nil
}

func (a aliyun) resources(ctx context.Context, cred *OpsCredential, input cloudArgs) (json.RawMessage, error) {
	page, err := nextPage(input.Cursor)
	if err != nil {
		return nil, err
	}
	view := wire.OpsResources{Status: "ok", Rows: []wire.OpsResource{}, FetchedAt: time.Now().UTC().Format(time.RFC3339)}
	params := url.Values{"PageNumber": {strconv.Itoa(page)}, "PageSize": {"50"}}
	if input.Kind == "" || input.Kind == "server" {
		var response aliInstances
		if err := a.rpc(ctx, cred, "ecs", input.Region, "DescribeInstances", params, &response); err != nil {
			return nil, err
		}
		view.Total = response.TotalCount
		for _, instance := range response.Instances.Instance {
			managed := slices.ContainsFunc(instance.Tags.Tag, func(tag struct{ TagKey, TagValue string }) bool {
				return tag.TagKey == "kite-call" && tag.TagValue != ""
			})
			view.Rows = append(view.Rows, wire.OpsResource{ID: instance.InstanceID, Kind: "server", Name: instance.InstanceName,
				Region: input.Region, State: strings.ToLower(instance.Status), Detail: instance.InstanceType, KiteManaged: managed,
				PublicAddresses: opsPublicAddresses(instance.PublicIpAddress.IpAddress, instance.EipAddress.IpAddress),
				Actions:         []string{"start", "stop", "release"}})
		}
	} else {
		var action, collection, item, idField, name, product string
		switch input.Kind {
		case "disk":
			action, collection, item, idField, name, product = "DescribeDisks", "Disks", "Disk", "DiskId", "DiskName", "ecs"
		case "snapshot":
			action, collection, item, idField, name, product = "DescribeSnapshots", "Snapshots", "Snapshot", "SnapshotId", "SnapshotName", "ecs"
		case "ip":
			action, collection, item, idField, name, product = "DescribeEipAddresses", "EipAddresses", "EipAddress", "AllocationId", "IpAddress", "vpc"
		case "security_group":
			action, collection, item, idField, name, product = "DescribeSecurityGroups", "SecurityGroups", "SecurityGroup", "SecurityGroupId", "SecurityGroupName", "ecs"
		case "vpc":
			action, collection, item, idField, name, product = "DescribeVpcs", "Vpcs", "Vpc", "VpcId", "VpcName", "vpc"
		default:
			return nil, ErrInput
		}
		var response map[string]json.RawMessage
		if err := a.rpc(ctx, cred, product, input.Region, action, params, &response); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(response["TotalCount"], &view.Total)
		var arrays map[string][]map[string]json.RawMessage
		_ = json.Unmarshal(response[collection], &arrays)
		for _, row := range arrays[item] {
			read := func(key string) string { var v string; _ = json.Unmarshal(row[key], &v); return v }
			view.Rows = append(view.Rows, wire.OpsResource{ID: read(idField), Kind: input.Kind, Name: read(name), State: read("Status"),
				Region: input.Region, Actions: []string{}})
		}
	}
	if page*50 < view.Total {
		view.Next = strconv.Itoa(page + 1)
	}
	return json.Marshal(view)
}

type aliDisk struct {
	DiskId, DiskName, Type, Category, DiskChargeType string
	PerformanceLevel                                 string
	Size                                             int
	DeleteWithInstance, DeleteAutoSnapshot           bool
}

func (a aliyun) disks(ctx context.Context, cred *OpsCredential, in cloudArgs) ([]aliDisk, error) {
	var response struct{ Disks struct{ Disk []aliDisk } }
	err := a.rpc(ctx, cred, "ecs", in.Region, "DescribeDisks", url.Values{"InstanceId": {in.InstanceID}, "PageSize": {"100"}}, &response)
	return response.Disks.Disk, err
}

func (a aliyun) releasePreview(ctx context.Context, cred *OpsCredential, in aliArgs) (json.RawMessage, error) {
	instance, err := a.instance(ctx, cred, in.cloudArgs)
	if err != nil {
		return nil, err
	}
	disks, err := a.disks(ctx, cred, in.cloudArgs)
	if err != nil {
		return nil, err
	}
	view := struct {
		cloudQuote
		ReleaseEIPID string `json:"releaseEipId,omitempty"`
	}{cloudQuote: cloudQuote{OpsPreview: wire.OpsPreview{Summary: wire.LocalText{ZH: agenttext.T(agenttext.ZH, "ops.preview.release_server", nil), EN: agenttext.T(agenttext.EN, "ops.preview.release_server", nil)}, Lines: []wire.LocalText{}}}}
	view.Deletes = append(view.Deletes, wire.OpsPreviewItem{Kind: "server", Name: instance.InstanceName})
	deletes := []string{instance.InstanceID}
	var billed, free []string
	for _, disk := range disks {
		item := wire.OpsPreviewItem{Kind: "disk", Name: disk.DiskName}
		if item.Name == "" {
			item.Name = disk.DiskId
		}
		remove := disk.DeleteWithInstance
		if disk.Type == "system" && in.DeleteDisks != nil {
			remove = *in.DeleteDisks
		}
		if remove {
			deletes, view.Deletes = append(deletes, disk.DiskId), append(view.Deletes, item)
		} else {
			billed, view.KeepsBilled = append(billed, disk.DiskId), append(view.KeepsBilled, item)
		}
		var snapshots struct {
			Snapshots struct {
				Snapshot []struct{ SnapshotId, SnapshotName, SnapshotType string }
			}
		}
		if err := a.rpc(ctx, cred, "ecs", in.Region, "DescribeSnapshots", url.Values{"DiskId": {disk.DiskId}, "PageSize": {"100"}}, &snapshots); err != nil {
			return nil, err
		}
		for _, snapshot := range snapshots.Snapshots.Snapshot {
			item := wire.OpsPreviewItem{Kind: "snapshot", Name: snapshot.SnapshotName}
			if remove && disk.DeleteAutoSnapshot && strings.EqualFold(snapshot.SnapshotType, "auto") {
				deletes, view.Deletes = append(deletes, snapshot.SnapshotId), append(view.Deletes, item)
			} else {
				billed, view.KeepsBilled = append(billed, snapshot.SnapshotId), append(view.KeepsBilled, item)
			}
		}
	}
	for _, ip := range instance.PublicIpAddress.IpAddress {
		deletes = append(deletes, ip)
		view.Deletes = append(view.Deletes, wire.OpsPreviewItem{Kind: "ip", Name: ip})
	}
	if instance.EipAddress.AllocationId != "" {
		item := wire.OpsPreviewItem{Kind: "ip", Name: instance.EipAddress.IpAddress}
		if in.ReleaseEIP != nil && *in.ReleaseEIP {
			view.ReleaseEIPID = instance.EipAddress.AllocationId
			deletes, view.Deletes = append(deletes, view.ReleaseEIPID), append(view.Deletes, item)
		} else {
			billed, view.KeepsBilled = append(billed, instance.EipAddress.AllocationId), append(view.KeepsBilled, item)
			view.Lines = append(view.Lines, opsLocalized("ops.release.eip_kept", nil))
		}
	}
	for _, id := range instance.SecurityGroupIds.SecurityGroupId {
		group, exclusive, err := a.releaseGroup(ctx, cred, in.Region, id, instance.InstanceID)
		if err != nil {
			return nil, err
		}
		name := group.SecurityGroupName
		if name == "" {
			name = id
		}
		item := wire.OpsPreviewItem{Kind: "security_group", Name: name}
		if exclusive {
			deletes, view.Deletes = append(deletes, id), append(view.Deletes, item)
			view.DeleteGroups = append(view.DeleteGroups, id)
		} else {
			free, view.KeepsFree = append(free, id), append(view.KeepsFree, item)
		}
	}
	slices.Sort(deletes)
	slices.Sort(billed)
	slices.Sort(free)
	view.HashFields = []any{deletes, billed, free, in.DeleteDisks}
	if in.ReleaseEIP != nil {
		view.HashFields = append(view.HashFields, in.ReleaseEIP)
	}
	return json.Marshal(view)
}

type cloudNetwork struct {
	VpcID, SubnetID, SecurityGroupID, Zone  string
	CreatedVpc, CreatedSubnet, CreatedGroup bool
}

func (a aliyun) networkList(ctx context.Context, cred *OpsCredential, region string) (json.RawMessage, error) {
	result := make(map[string]json.RawMessage)
	for _, request := range []struct{ kind, product, action string }{
		{"vpcs", "vpc", "DescribeVpcs"}, {"subnets", "vpc", "DescribeVSwitches"}, {"securityGroups", "ecs", "DescribeSecurityGroups"},
	} {
		value, err := a.rpcRaw(ctx, cred, request.product, region, request.action, url.Values{"PageSize": {"50"}})
		if err != nil {
			return nil, err
		}
		result[request.kind] = value
	}
	return json.Marshal(result)
}

func (a aliyun) networkByCall(ctx context.Context, cred *OpsCredential, region, callID string) (cloudNetwork, error) {
	var groups struct {
		SecurityGroups struct {
			SecurityGroup []struct{ SecurityGroupId, VpcId string }
		}
	}
	if err := a.rpc(ctx, cred, "ecs", region, "DescribeSecurityGroups", url.Values{"Tag.1.Key": {"kite-call"}, "Tag.1.Value": {callID}}, &groups); err != nil {
		return cloudNetwork{}, err
	}
	if len(groups.SecurityGroups.SecurityGroup) != 1 {
		return cloudNetwork{}, nil
	}
	group := groups.SecurityGroups.SecurityGroup[0]
	var switches struct {
		VSwitches struct {
			VSwitch []struct{ VSwitchId, ZoneId string }
		}
	}
	err := a.rpc(ctx, cred, "vpc", region, "DescribeVSwitches", url.Values{"VpcId": {group.VpcId}, "IsDefault": {"true"}}, &switches)
	if err != nil || len(switches.VSwitches.VSwitch) == 0 {
		return cloudNetwork{}, err
	}
	subnet := switches.VSwitches.VSwitch[0]
	return cloudNetwork{VpcID: group.VpcId, SecurityGroupID: group.SecurityGroupId, SubnetID: subnet.VSwitchId, Zone: subnet.ZoneId}, nil
}

func (a aliyun) ensureNetwork(ctx context.Context, cred *OpsCredential, in cloudArgs, callID string) (network cloudNetwork, failure error) {
	if callID == "" || len(in.SSHCIDRs) == 0 {
		return network, ErrInput
	}
	for _, cidr := range in.SSHCIDRs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil || prefix.Bits() == 0 {
			return network, ErrInput
		}
	}
	defer func() {
		if failure != nil {
			a.cleanupNetwork(ctx, cred, in.Region, network)
		}
	}()
	var switches struct {
		VSwitches struct {
			VSwitch []struct{ VSwitchId, VpcId, ZoneId string }
		}
	}
	params := url.Values{"IsDefault": {"true"}, "PageSize": {"50"}}
	if in.Zone != "" {
		params.Set("ZoneId", in.Zone)
	}
	if err := a.rpc(ctx, cred, "vpc", in.Region, "DescribeVSwitches", params, &switches); err != nil {
		return network, err
	}
	if len(switches.VSwitches.VSwitch) > 0 {
		subnet := switches.VSwitches.VSwitch[0]
		network.SubnetID, network.VpcID, network.Zone = subnet.VSwitchId, subnet.VpcId, subnet.ZoneId
	} else {
		if in.Zone == "" {
			return network, ErrInput
		}
		var vpc struct{ VpcId string }
		if err := a.rpc(ctx, cred, "vpc", in.Region, "CreateVpc", url.Values{"VpcName": {"kite-servers"}, "CidrBlock": {"192.168.0.0/16"}, "ClientToken": {callID}, "Tag.1.Key": {"kite-managed"}, "Tag.1.Value": {"1"}, "Tag.2.Key": {"kite-call"}, "Tag.2.Value": {callID}}, &vpc); err != nil {
			return network, err
		}
		network.VpcID, network.CreatedVpc = vpc.VpcId, true
		var subnet struct{ VSwitchId string }
		if err := a.rpc(ctx, cred, "vpc", in.Region, "CreateVSwitch", url.Values{"VpcId": {network.VpcID}, "ZoneId": {in.Zone}, "CidrBlock": {"192.168.0.0/24"}, "VSwitchName": {"kite-servers"}, "ClientToken": {callID}, "Tag.1.Key": {"kite-managed"}, "Tag.1.Value": {"1"}, "Tag.2.Key": {"kite-call"}, "Tag.2.Value": {callID}}, &subnet); err != nil {
			return network, err
		}
		network.SubnetID, network.Zone, network.CreatedSubnet = subnet.VSwitchId, in.Zone, true
	}
	reused, err := a.reusableGroup(ctx, cred, in.Region, network.VpcID, in.SSHCIDRs)
	if err != nil {
		return network, err
	}
	if reused != "" {
		network.SecurityGroupID = reused
		return network, nil
	}
	var group struct{ SecurityGroupId string }
	if err := a.rpc(ctx, cred, "ecs", in.Region, "CreateSecurityGroup", url.Values{"VpcId": {network.VpcID}, "SecurityGroupName": {"kite-servers"}, "ClientToken": {callID}, "Tag.1.Key": {"kite-managed"}, "Tag.1.Value": {"1"}, "Tag.2.Key": {"kite-call"}, "Tag.2.Value": {callID}}, &group); err != nil {
		return network, err
	}
	network.SecurityGroupID, network.CreatedGroup = group.SecurityGroupId, true
	permissions := url.Values{"SecurityGroupId": {group.SecurityGroupId}}
	for i, cidr := range in.SSHCIDRs {
		key := "Permissions." + strconv.Itoa(i+1) + "."
		permissions.Set(key+"IpProtocol", "tcp")
		permissions.Set(key+"PortRange", "22/22")
		permissions.Set(key+"SourceCidrIp", cidr)
	}
	return network, a.rpc(ctx, cred, "ecs", in.Region, "AuthorizeSecurityGroup", permissions, nil)
}

func (a aliyun) cleanupNetwork(ctx context.Context, cred *OpsCredential, region string, network cloudNetwork) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if network.CreatedGroup {
		_ = a.rpc(ctx, cred, "ecs", region, "DeleteSecurityGroup", url.Values{"SecurityGroupId": {network.SecurityGroupID}}, nil)
	}
	if network.CreatedSubnet {
		_ = a.rpc(ctx, cred, "vpc", region, "DeleteVSwitch", url.Values{"VSwitchId": {network.SubnetID}}, nil)
	}
	if network.CreatedVpc {
		_ = a.rpc(ctx, cred, "vpc", region, "DeleteVpc", url.Values{"VpcId": {network.VpcID}}, nil)
	}
}

func (a aliyun) create(ctx context.Context, cred *OpsCredential, in aliArgs, callID string) (json.RawMessage, error) {
	quote := aliyunQuoteFrom(ctx)
	if in.enhanced() && quote == nil {
		return nil, ErrAliyunPreviewStale
	}
	spec := in.spec()
	if quote != nil {
		spec = quote.Spec
	}
	if spec.InstanceType == "" || spec.Image == "" || spec.DiskGiB <= 0 {
		return nil, ErrInput
	}
	var network cloudNetwork
	var err error
	if spec.Ingress == aliWebsite {
		network, err = a.ensureWebsiteNetwork(ctx, cred, spec, callID)
	} else {
		in.cloudArgs.Zone, in.cloudArgs.Region = spec.Zone, spec.Region
		network, err = a.ensureNetwork(ctx, cred, in.cloudArgs, callID)
	}
	if err != nil {
		return nil, err
	}
	var response struct {
		InstanceIdSets struct{ InstanceIdSet []string }
	}
	params := url.Values{
		"InstanceType": {spec.InstanceType}, "ImageId": {spec.Image}, "InstanceName": {spec.Name}, "ZoneId": {network.Zone},
		"SystemDisk.Size": {strconv.Itoa(spec.DiskGiB)}, "InstanceChargeType": {"PostPaid"}, "Amount": {"1"}, "MinAmount": {"1"},
		"InternetChargeType": {"PayByTraffic"}, "InternetMaxBandwidthOut": {"5"}, "VSwitchId": {network.SubnetID}, "SecurityGroupId": {network.SecurityGroupID},
		"ClientToken": {callID}, "Tag.1.Key": {"kite-call"}, "Tag.1.Value": {callID}, "UserData": {base64.StdEncoding.EncodeToString([]byte(in.UserData))},
	}
	if quote != nil {
		params.Set("InternetMaxBandwidthOut", strconv.Itoa(aliECSBandwidth(spec)))
		setAliSpot(params, spec.Spot, true)
		if spec.SystemDiskCategory != "" {
			params.Set("SystemDisk.Category", spec.SystemDiskCategory)
		}
		if spec.MetadataTokens != "" {
			params.Set("HttpTokens", spec.MetadataTokens)
		}
		aliTags(params, spec.Tags, 2)
		dryRun := make(url.Values, len(params)+1)
		for key, values := range params {
			dryRun[key] = values
		}
		dryRun.Set("DryRun", "true")
		dryRun.Set("ClientToken", callID+"-dry")
		if err := a.rpc(ctx, cred, "ecs", spec.Region, "RunInstances", dryRun, nil); err != nil {
			var upstream *UpstreamError
			if !errors.As(err, &upstream) || upstream.VendorCode != "DryRunOperation" {
				a.cleanupNetwork(ctx, cred, spec.Region, network)
				return nil, err
			}
		}
	}
	err = a.rpc(ctx, cred, "ecs", spec.Region, "RunInstances", params, &response)
	if err != nil {
		var rejected *UpstreamError
		if errors.As(err, &rejected) && rejected.Status < 500 {
			a.cleanupNetwork(ctx, cred, spec.Region, network)
		}
		return nil, err
	}
	if len(response.InstanceIdSets.InstanceIdSet) != 1 {
		return nil, errBadReply
	}
	id := response.InstanceIdSets.InstanceIdSet[0]
	if quote == nil {
		return json.Marshal(cloudCreated{InstanceID: id, Region: spec.Region})
	}
	result := map[string]any{"instanceId": id, "region": spec.Region, "prices": quote.Prices}
	if spec.PublicIP == "eip" {
		address, err := a.allocateEIP(ctx, cred, spec, callID)
		if err != nil {
			return nil, aliPartialCreate(err)
		}
		if err := aliWait(ctx, func(attempt context.Context) (bool, error) {
			instance, err := a.instance(attempt, cred, cloudArgs{Region: spec.Region, InstanceID: id})
			if errors.Is(err, ErrInstanceMissing) {
				return false, nil
			}
			return instance.Status == "Running", err
		}); err != nil {
			return nil, aliPartialCreate(err)
		}
		if address.InstanceId != id || address.Status != "InUse" {
			if address.InstanceId != "" {
				return nil, aliPartialCreate(ErrAliyunPreviewStale)
			}
			address, err = a.bindEIP(ctx, cred, spec.Region, address.AllocationId, id, callID)
			if err != nil {
				return nil, aliPartialCreate(err)
			}
		}
		result["eipId"], result["publicIpAddress"] = address.AllocationId, address.IpAddress
	}
	return json.Marshal(result)
}

func aliPartialCreate(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &UpstreamError{Status: http.StatusBadGateway}
}

func appendAliReceipt(raw json.RawMessage, field string, value any) (json.RawMessage, error) {
	var receipt map[string]json.RawMessage
	if json.Unmarshal(raw, &receipt) != nil || receipt == nil {
		return nil, errBadReply
	}
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	receipt[field] = body
	return json.Marshal(receipt)
}
