package opsconn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

type volcengine struct{ transport }

type volcInstance struct {
	InstanceId, InstanceName, InstanceTypeId, ImageId, ZoneId, Status string
	VpcId                                                             string
	NetworkInterfaces                                                 []struct{ SecurityGroupIds []string }
	EipAddress                                                        struct{ AllocationId, IpAddress string }
	Tags                                                              []struct{ Key, Value string }
}

type volcInstances struct {
	TotalCount int
	NextToken  string
	Instances  []volcInstance
}

func (v volcengine) Call(ctx context.Context, cred *OpsCredential, tool string, args json.RawMessage, callID string) (json.RawMessage, error) {
	var input cloudArgs
	if err := decodeArgs(args, &input); err != nil {
		return nil, err
	}
	if input.Region == "" && tool != "list_resources" {
		input.Region = "cn-beijing"
	}
	if input.Region != "" && !validRegion(input.Region) || input.DeleteDisks != nil {
		return nil, ErrInput
	}
	switch tool {
	case "get_account", "get_billing":
		return v.billing(ctx, cred, tool == "get_billing")
	case "list_resources":
		return v.resources(ctx, cred, input)
	case "list_network":
		return v.networkList(ctx, cred, input.Region)
	case "preview_start_server":
		instance, err := v.instance(ctx, cred, input)
		if err != nil {
			return nil, err
		}
		input.InstanceType, input.Image, input.Name = instance.InstanceTypeId, instance.ImageId, instance.InstanceName
		config := strings.Trim(input.Name+" · "+input.InstanceType+" · "+input.Region, " ·")
		return json.Marshal(wire.OpsPreview{
			Summary: wire.LocalText{ZH: agenttext.T(agenttext.ZH, "ops.preview.price_on_volcengine", nil), EN: agenttext.T(agenttext.EN, "ops.preview.price_on_volcengine", nil)},
			Lines:   []wire.LocalText{{ZH: config, EN: config}},
		})
	case "ensure_network":
		network, err := v.ensureNetwork(ctx, cred, input, callID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(network)
	case "preview_release_server":
		return v.releasePreview(ctx, cred, input)
	case "start_server", "stop_server", "release_server":
		if input.InstanceID == "" {
			return nil, ErrInput
		}
		action, params := "StartInstance", url.Values{"InstanceId": {input.InstanceID}}
		if tool == "stop_server" {
			action = "StopInstance"
		}
		if tool == "release_server" {
			action = "DeleteInstance"
			params.Set("ClientToken", callID)
		}
		return v.rpcRaw(ctx, cred, "ecs", input.Region, action, params, nil)
	default:
		return nil, ErrUnknownTool
	}
}

func (v volcengine) HashFields(tool string, raw json.RawMessage) []byte {
	return cloudPreviewHash(tool, raw)
}

func (v volcengine) Reconcile(ctx context.Context, cred *OpsCredential, tool, callID string) (Outcome, error) {
	target := reconcileTarget(ctx)
	if tool != "create_server" && target.InstanceID != "" && validRegion(target.Region) {
		instance, err := v.instance(ctx, cred, cloudArgs{Region: target.Region, InstanceID: target.InstanceID})
		if tool == "release_server" && errors.Is(err, ErrInstanceMissing) ||
			err == nil && (tool == "start_server" && strings.EqualFold(instance.Status, "running") || tool == "stop_server" && strings.EqualFold(instance.Status, "stopped")) {
			return Outcome{Status: "succeeded"}, nil
		}
		return Outcome{Status: "unknown"}, err
	}
	regions := v.entry.Regions
	if validRegion(target.Region) {
		regions = []string{target.Region}
	}
	for _, region := range regions {
		if tool == "ensure_network" {
			var groups struct {
				SecurityGroups []struct{ SecurityGroupId, VpcId string }
			}
			if err := v.rpc(ctx, cred, "vpc", region, "DescribeSecurityGroups", url.Values{"TagFilters.1.Key": {"kite-call"}, "TagFilters.1.Values.1": {callID}}, &groups); err != nil {
				return Outcome{Status: "unknown"}, err
			}
			if len(groups.SecurityGroups) == 1 {
				result, _ := json.Marshal(cloudNetwork{VpcID: groups.SecurityGroups[0].VpcId, SecurityGroupID: groups.SecurityGroups[0].SecurityGroupId})
				return Outcome{Status: "succeeded", Result: result}, nil
			}
			continue
		}
		if tool != "create_server" {
			break
		}
		var response volcInstances
		if err := v.rpc(ctx, cred, "ecs", region, "DescribeInstances", url.Values{"TagFilters.1.Key": {"kite-call"}, "TagFilters.1.Values.1": {callID}, "MaxResults": {"10"}}, &response); err != nil {
			return Outcome{Status: "unknown"}, err
		}
		if len(response.Instances) == 1 {
			result, _ := json.Marshal(cloudCreated{InstanceID: response.Instances[0].InstanceId, Region: region})
			return Outcome{Status: "succeeded", Result: result}, nil
		}
	}
	return Outcome{Status: "unknown"}, nil
}

func (v volcengine) rpc(ctx context.Context, cred *OpsCredential, product, region, action string, params url.Values, dest any) error {
	return v.rpcDecode(ctx, cred, product, region, action, params, nil, dest)
}

func (v volcengine) rpcDecode(ctx context.Context, cred *OpsCredential, product, region, action string, params url.Values, body, dest any) error {
	raw, err := v.rpcRaw(ctx, cred, product, region, action, params, body)
	if err != nil {
		return err
	}
	if dest != nil && json.Unmarshal(raw, dest) != nil {
		return errBadReply
	}
	return nil
}

func (v volcengine) rpcRaw(ctx context.Context, cred *OpsCredential, product, region, action string, params url.Values, body any) (json.RawMessage, error) {
	host, version := "open.volcengineapi.com", "2020-04-01"
	method := http.MethodPost
	switch product {
	case "billing":
		host, version = "billing.volcengineapi.com", "2022-01-01"
	case "iam":
		host, version, method = "iam.volcengineapi.com", "2021-08-01", http.MethodGet
	case "storage_ebs":
		method = http.MethodGet
	case "ecs":
		if region == "ap-southeast-3" && action == "DescribeInstances" {
			host, method = "ecs.ap-southeast-3.volcengineapi.com", http.MethodGet
		}
	case "vpc":
	default:
		return nil, ErrUnknownTool
	}
	query := url.Values{"Action": {action}, "Version": {version}}
	data, contentType := "", ""
	switch {
	case body != nil:
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, ErrInput
		}
		method, data, contentType = http.MethodPost, string(encoded), "application/json"
	case method == http.MethodGet:
		for key, values := range params {
			query[key] = values
		}
	default:
		data, contentType = params.Encode(), "application/x-www-form-urlencoded"
	}
	encodedQuery := strings.ReplaceAll(query.Encode(), "+", "%20")
	req, err := http.NewRequestWithContext(ctx, method, "https://"+host+"/?"+encodedQuery, strings.NewReader(data))
	if err != nil {
		return nil, ErrInput
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	signV4(req, cred, product, region, data, time.Now().UTC())
	status, raw, err := v.request(req, cred)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		ResponseMetadata struct {
			Error *struct{ Code, Message string }
		}
		Result json.RawMessage
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return nil, errBadReply
	}
	if failure := envelope.ResponseMetadata.Error; failure != nil {
		return nil, &UpstreamError{Status: status, VendorCode: failure.Code, Reason: failure.Message}
	}
	if status < 200 || status >= 300 {
		return nil, &UpstreamError{Status: status}
	}
	if len(envelope.Result) == 0 {
		return json.RawMessage("{}"), nil
	}
	return envelope.Result, nil
}

func signV4(req *http.Request, cred *OpsCredential, product, region, body string, now time.Time) {
	hash := func(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
	stamp, date := now.Format("20060102T150405Z"), now.Format("20060102")
	digest := hash(body)
	const signed = "host;x-content-sha256;x-date"
	canonical := strings.Join([]string{req.Method, "/", req.URL.RawQuery, "host:" + req.URL.Host + "\nx-content-sha256:" + digest + "\nx-date:" + stamp + "\n", signed, digest}, "\n")
	scope := date + "/" + region + "/" + product + "/request"
	toSign := "HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hash(canonical)
	dateKey := hmac256(cred.Bytes("access_key_secret"), date)
	defer clear(dateKey)
	regionKey := hmac256(dateKey, region)
	defer clear(regionKey)
	productKey := hmac256(regionKey, product)
	defer clear(productKey)
	signingKey := hmac256(productKey, "request")
	defer clear(signingKey)
	signature := hmac256(signingKey, toSign)
	defer clear(signature)
	req.Header.Set("X-Date", stamp)
	req.Header.Set("X-Content-Sha256", digest)
	req.Header.Set("Authorization", "HMAC-SHA256 Credential="+string(cred.Bytes("access_key_id"))+"/"+scope+", SignedHeaders="+signed+", Signature="+hex.EncodeToString(signature))
}

func (v volcengine) billing(ctx context.Context, cred *OpsCredential, includeBills bool) (json.RawMessage, error) {
	var balance struct {
		AvailableBalance json.Number
		Currency         string
	}
	if err := v.rpcDecode(ctx, cred, "billing", "cn-north-1", "QueryBalanceAcct", nil, struct{}{}, &balance); err != nil {
		return nil, err
	}
	amount := moneyMinor(balance.AvailableBalance, 1, balance.Currency)
	if balance.Currency != "CNY" || amount == nil {
		return nil, errBadReply
	}
	if !includeBills {
		return json.Marshal(map[string]string{"account": "Volcano Engine", "currency": balance.Currency})
	}
	now := time.Now().UTC()
	view := wire.OpsBilling{Status: "ok", Balance: amount, FetchedAt: now.Format(time.RFC3339)}
	for _, month := range []struct {
		date   time.Time
		output **wire.Money
	}{
		{now, &view.MonthToDate}, {time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, time.UTC), &view.LastMonth},
	} {
		value, items, err := v.billMonth(ctx, cred, month.date.Format("2006-01"), balance.Currency)
		if err != nil {
			return nil, err
		}
		*month.output = value
		if month.output == &view.MonthToDate {
			view.Items = topBillItems(items)
		}
	}
	view.Forecast = billForecast(view.MonthToDate, now)
	return json.Marshal(view)
}

func (v volcengine) billMonth(ctx context.Context, cred *OpsCredential, period, currency string) (*wire.Money, []wire.OpsBillItem, error) {
	total := &wire.Money{Currency: currency}
	var items []wire.OpsBillItem
	for offset := 0; offset < 10000; {
		var response struct {
			Total *int
			List  []struct {
				ProductZh, Currency string
				PayableAmount       json.Number
			}
		}
		body := struct {
			BillPeriod    string
			Offset, Limit int
		}{period, offset, 100}
		if err := v.rpcDecode(ctx, cred, "billing", "cn-north-1", "ListBillOverviewByProd", nil, body, &response); err != nil {
			return nil, nil, err
		}
		if response.Total == nil || *response.Total < offset+len(response.List) {
			return nil, nil, errBadReply
		}
		for _, row := range response.List {
			if row.Currency != currency {
				return nil, nil, errBadReply
			}
			amount := moneyMinor(row.PayableAmount, 1, currency)
			if amount == nil {
				return nil, nil, errBadReply
			}
			total.AmountMinor += amount.AmountMinor
			items = append(items, wire.OpsBillItem{Label: row.ProductZh, Amount: *amount})
		}
		offset += len(response.List)
		if offset == *response.Total {
			return total, items, nil
		}
		if len(response.List) == 0 {
			return nil, nil, errBadReply
		}
	}
	return nil, nil, errBadReply
}

func (v volcengine) instance(ctx context.Context, cred *OpsCredential, in cloudArgs) (volcInstance, error) {
	if in.InstanceID == "" {
		return volcInstance{}, ErrInput
	}
	var response volcInstances
	if err := v.rpc(ctx, cred, "ecs", in.Region, "DescribeInstances", url.Values{"InstanceIds.1": {in.InstanceID}}, &response); err != nil {
		return volcInstance{}, err
	}
	if len(response.Instances) == 0 {
		return volcInstance{}, ErrInstanceMissing
	}
	return response.Instances[0], nil
}

func (v volcengine) legacyNetworkResources(ctx context.Context, cred *OpsCredential, in cloudArgs) (json.RawMessage, error) {
	view := wire.OpsResources{Status: "ok", Rows: []wire.OpsResource{}, FetchedAt: time.Now().UTC().Format(time.RFC3339)}
	if in.Region == "" {
		in.Region = "cn-beijing"
	}
	var product, action, list, id, name string
	switch in.Kind {
	case "ip":
		product, action, list, id, name = "vpc", "DescribeEipAddresses", "EipAddresses", "AllocationId", "IpAddress"
	case "security_group":
		product, action, list, id, name = "vpc", "DescribeSecurityGroups", "SecurityGroups", "SecurityGroupId", "SecurityGroupName"
	case "vpc":
		product, action, list, id, name = "vpc", "DescribeVpcs", "Vpcs", "VpcId", "VpcName"
	default:
		return nil, ErrInput
	}
	page, err := nextPage(in.Cursor)
	if err != nil {
		return nil, err
	}
	var response map[string]json.RawMessage
	if err := v.rpc(ctx, cred, product, in.Region, action, url.Values{"PageNumber": {strconv.Itoa(page)}, "PageSize": {"50"}}, &response); err != nil {
		return nil, err
	}
	var rows []map[string]json.RawMessage
	_ = json.Unmarshal(response[list], &rows)
	_ = json.Unmarshal(response["TotalCount"], &view.Total)
	for _, row := range rows {
		read := func(key string) string { var x string; _ = json.Unmarshal(row[key], &x); return x }
		view.Rows = append(view.Rows, wire.OpsResource{ID: read(id), Name: read(name), Kind: in.Kind, State: read("Status"), Region: in.Region, Actions: []string{}})
	}
	if page*50 < view.Total {
		view.Next = strconv.Itoa(page + 1)
	}
	return json.Marshal(view)
}

func (v volcengine) releasePreview(ctx context.Context, cred *OpsCredential, in cloudArgs) (json.RawMessage, error) {
	instance, err := v.instance(ctx, cred, in)
	if err != nil {
		return nil, err
	}
	var response struct {
		Volumes []struct {
			VolumeId, VolumeName, Kind string
			DeleteWithInstance         bool
		}
	}
	if err := v.rpc(ctx, cred, "storage_ebs", in.Region, "DescribeVolumes", url.Values{"InstanceId": {in.InstanceID}, "PageSize": {"100"}}, &response); err != nil {
		return nil, err
	}
	view := cloudQuote{OpsPreview: wire.OpsPreview{Summary: wire.LocalText{ZH: agenttext.T(agenttext.ZH, "ops.preview.release_server", nil), EN: agenttext.T(agenttext.EN, "ops.preview.release_server", nil)},
		Lines:   []wire.LocalText{{ZH: agenttext.T(agenttext.ZH, "ops.preview.system_disk_with_server", nil), EN: agenttext.T(agenttext.EN, "ops.preview.system_disk_with_server", nil)}},
		Deletes: []wire.OpsPreviewItem{{Kind: "server", Name: instance.InstanceName}}}}
	deletes := []string{instance.InstanceId}
	var billed, free []string
	for _, volume := range response.Volumes {
		item := wire.OpsPreviewItem{Kind: "disk", Name: volume.VolumeName}
		if item.Name == "" {
			item.Name = volume.VolumeId
		}
		if strings.EqualFold(volume.Kind, "system") || volume.DeleteWithInstance {
			deletes = append(deletes, volume.VolumeId)
			view.Deletes = append(view.Deletes, item)
		} else {
			billed = append(billed, volume.VolumeId)
			view.KeepsBilled = append(view.KeepsBilled, item)
		}
		var snapshots struct {
			Snapshots []struct{ SnapshotId, SnapshotName string }
		}
		if err := v.rpc(ctx, cred, "storage_ebs", in.Region, "DescribeSnapshots", url.Values{"VolumeId": {volume.VolumeId}, "PageSize": {"100"}}, &snapshots); err != nil {
			return nil, err
		}
		for _, snapshot := range snapshots.Snapshots {
			billed = append(billed, snapshot.SnapshotId)
			view.KeepsBilled = append(view.KeepsBilled, wire.OpsPreviewItem{Kind: "snapshot", Name: snapshot.SnapshotName})
		}
	}
	if instance.EipAddress.AllocationId != "" {
		var addresses struct {
			EipAddresses []struct {
				AllocationId        string
				ReleaseWithInstance bool
			}
		}
		if err := v.rpc(ctx, cred, "vpc", in.Region, "DescribeEipAddresses", url.Values{"AllocationIds.1": {instance.EipAddress.AllocationId}}, &addresses); err != nil {
			return nil, err
		}
		item := wire.OpsPreviewItem{Kind: "ip", Name: instance.EipAddress.IpAddress}
		if len(addresses.EipAddresses) > 0 && addresses.EipAddresses[0].ReleaseWithInstance {
			deletes = append(deletes, instance.EipAddress.AllocationId)
			view.Deletes = append(view.Deletes, item)
		} else {
			billed = append(billed, instance.EipAddress.AllocationId)
			view.KeepsBilled = append(view.KeepsBilled, item)
		}
	}
	for _, nic := range instance.NetworkInterfaces {
		for _, group := range nic.SecurityGroupIds {
			free = append(free, group)
			view.KeepsFree = append(view.KeepsFree, wire.OpsPreviewItem{Kind: "security_group", Name: group})
		}
	}
	slices.Sort(deletes)
	slices.Sort(billed)
	slices.Sort(free)
	view.HashFields = []any{deletes, billed, free, true}
	return json.Marshal(view)
}

func (v volcengine) networkList(ctx context.Context, cred *OpsCredential, region string) (json.RawMessage, error) {
	result := make(map[string]json.RawMessage)
	for _, request := range []struct{ key, action string }{{"vpcs", "DescribeVpcs"}, {"subnets", "DescribeSubnets"}, {"securityGroups", "DescribeSecurityGroups"}} {
		value, err := v.rpcRaw(ctx, cred, "vpc", region, request.action, url.Values{"PageSize": {"50"}}, nil)
		if err != nil {
			return nil, err
		}
		result[request.key] = value
	}
	return json.Marshal(result)
}

func (v volcengine) ensureNetwork(ctx context.Context, cred *OpsCredential, in cloudArgs, callID string) (network cloudNetwork, failure error) {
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
			v.cleanupNetwork(ctx, cred, in.Region, network)
		}
	}()
	var subnets struct {
		Subnets []struct {
			SubnetId, VpcId, ZoneId string
			IsDefault               bool
		}
	}
	params := url.Values{"PageSize": {"50"}}
	if in.Zone != "" {
		params.Set("ZoneId", in.Zone)
	}
	if err := v.rpc(ctx, cred, "vpc", in.Region, "DescribeSubnets", params, &subnets); err != nil {
		return network, err
	}
	for _, subnet := range subnets.Subnets {
		if subnet.IsDefault {
			network.SubnetID, network.VpcID, network.Zone = subnet.SubnetId, subnet.VpcId, subnet.ZoneId
			break
		}
	}
	if network.SubnetID == "" {
		if in.Zone == "" {
			return network, ErrInput
		}
		var vpc struct{ VpcId string }
		if err := v.rpc(ctx, cred, "vpc", in.Region, "CreateVpc", url.Values{"VpcName": {"kite-servers"}, "CidrBlock": {"192.168.0.0/16"}, "ClientToken": {callID}, "Tags.1.Key": {"kite-managed"}, "Tags.1.Value": {"1"}, "Tags.2.Key": {"kite-call"}, "Tags.2.Value": {callID}}, &vpc); err != nil {
			return network, err
		}
		network.VpcID, network.CreatedVpc = vpc.VpcId, true
		var subnet struct{ SubnetId string }
		if err := v.rpc(ctx, cred, "vpc", in.Region, "CreateSubnet", url.Values{"VpcId": {network.VpcID}, "ZoneId": {in.Zone}, "SubnetName": {"kite-servers"}, "CidrBlock": {"192.168.0.0/24"}, "ClientToken": {callID}, "Tags.1.Key": {"kite-managed"}, "Tags.1.Value": {"1"}, "Tags.2.Key": {"kite-call"}, "Tags.2.Value": {callID}}, &subnet); err != nil {
			return network, err
		}
		network.SubnetID, network.Zone, network.CreatedSubnet = subnet.SubnetId, in.Zone, true
	}
	var group struct{ SecurityGroupId string }
	if err := v.rpc(ctx, cred, "vpc", in.Region, "CreateSecurityGroup", url.Values{"VpcId": {network.VpcID}, "SecurityGroupName": {"kite-servers"}, "ClientToken": {callID}, "Tags.1.Key": {"kite-managed"}, "Tags.1.Value": {"1"}, "Tags.2.Key": {"kite-call"}, "Tags.2.Value": {callID}}, &group); err != nil {
		return network, err
	}
	network.SecurityGroupID, network.CreatedGroup = group.SecurityGroupId, true
	for _, cidr := range in.SSHCIDRs {
		if err := v.rpc(ctx, cred, "vpc", in.Region, "AuthorizeSecurityGroupIngress", url.Values{
			"SecurityGroupId": {group.SecurityGroupId}, "Protocol": {"tcp"}, "PortStart": {"22"}, "PortEnd": {"22"}, "CidrIp": {cidr}, "Policy": {"accept"},
		}, nil); err != nil {
			return network, err
		}
	}
	return network, nil
}

func (v volcengine) cleanupNetwork(ctx context.Context, cred *OpsCredential, region string, network cloudNetwork) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if network.CreatedGroup {
		_ = v.rpc(ctx, cred, "vpc", region, "DeleteSecurityGroup", url.Values{"SecurityGroupId": {network.SecurityGroupID}}, nil)
	}
	if network.CreatedSubnet {
		_ = v.rpc(ctx, cred, "vpc", region, "DeleteSubnet", url.Values{"SubnetId": {network.SubnetID}}, nil)
	}
	if network.CreatedVpc {
		_ = v.rpc(ctx, cred, "vpc", region, "DeleteVpc", url.Values{"VpcId": {network.VpcID}}, nil)
	}
}
