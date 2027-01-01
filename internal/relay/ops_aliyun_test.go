package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

func TestAliyunCreateUsesApprovedQuote(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "aliyun-quote-fixture"}}
	app, router, _ := setupMCP(t, vault)
	web := relaytestHTTP(router, "alice")
	price := "0.021258"
	var acquired, attached, released, bound, detached, failAllocation, missingBilling bool
	var runCount, dryCount, groupReads int
	var run url.Values
	releaseActions := []string{}
	actionHosts := map[string]string{}
	app.mcp.upstream.outbound.client.Transport = opsAliyunRegionCheck(t, func(req *http.Request) (*http.Response, error) {
		response := func(body string) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if req.URL.Hostname() == "api.cloudflare.com" {
			if req.Method != "GET" || req.URL.Path != "/client/v4/ips" || req.Header.Get("Authorization") != "" {
				return nil, fmt.Errorf("unexpected Cloudflare network source request")
			}
			return response(`{"success":true,"result":{"ipv4_cidrs":["173.245.48.0/20"],"ipv6_cidrs":["2400:cb00::/32"],"etag":"fixture"}}`)
		}
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		args := req.PostForm
		actionHosts[args.Get("Action")] = req.URL.Hostname()
		if args.Get("RegionId") == "cn-hangzhou" {
			switch args.Get("Action") {
			case "DescribeVSwitches":
				if args.Get("IsDefault") != "true" || args.Get("ZoneId") != "cn-hangzhou-h" {
					return nil, fmt.Errorf("generic profile no longer looks up the default subnet")
				}
				return response(`{"VSwitches":{"VSwitch":[{"VSwitchId":"vsw-legacy","VpcId":"vpc-legacy","ZoneId":"cn-hangzhou-h"}]}}`)
			case "DescribeSecurityGroups":
				return response(`{"SecurityGroups":{"SecurityGroup":[{"SecurityGroupId":"sg-legacy","SecurityGroupName":"kite-servers","Tags":{"Tag":[{"TagKey":"kite-managed","TagValue":"1"},{"TagKey":"kite-call","TagValue":"oc_fixture"}]}}]}}`)
			case "DescribeSecurityGroupAttribute":
				return response(`{"InnerAccessPolicy":"Accept","Permissions":{"Permission":[{"Direction":"ingress","IpProtocol":"TCP","PortRange":"22/22","Policy":"Accept","SourceCidrIp":"203.0.113.10/32"}]}}`)
			}
		}
		switch args.Get("Action") {
		case "QueryAccountBalance":
			return response(`{"Success":true,"Data":{"AvailableAmount":"200.00","Currency":"CNY"}}`)
		case "DescribeAvailableResource":
			if args.Get("SpotStrategy") != "SpotAsPriceGo" || args.Get("SpotDuration") != "0" {
				return nil, fmt.Errorf("spot inventory request lost strategy or duration")
			}
			return response(`{"AvailableZones":{"AvailableZone":[
				{"ZoneId":"us-west-1a","StatusCategory":"WithoutStock"},
				{"ZoneId":"us-west-1b","StatusCategory":"WithStock","AvailableResources":{"AvailableResource":[{"Type":"InstanceType","SupportedResources":{"SupportedResource":[{"Value":"ecs.e-c1m2.large","StatusCategory":"WithStock"}]}}]}}
			]}}`)
		case "DescribeSpotAdvice":
			return response(`{"AvailableSpotZones":{"AvailableSpotZone":[
				{"ZoneId":"us-west-1a","AvailableSpotResources":{"AvailableSpotResource":[{"InstanceType":"ecs.e-c1m2.large","InterruptionRate":0.1}]}},
				{"ZoneId":"us-west-1b","AvailableSpotResources":{"AvailableSpotResource":[{"InstanceType":"ecs.e-c1m2.large","InterruptionRate":2.06}]}}
			]}}`)
		case "DescribePrice":
			compute := price
			if args.Get("SpotStrategy") == "" {
				compute = "0.2362"
			}
			return response(fmt.Sprintf(`{"PriceInfo":{"Price":{"TradePrice":0.05278,"Currency":"CNY","DetailInfos":{"DetailInfo":[{"Resource":"instanceType","TradePrice":%s},{"Resource":"systemDisk","TradePrice":0.02916}]}}}}`, compute))
		case "GetPayAsYouGoPrice":
			module, cost := args.Get("ModuleList.1.ModuleCode"), "0.5"
			if module == "InstanceRent" {
				cost = "0.03"
				if strings.Contains(args.Get("ModuleList.1.Config"), "BindedECS:BINDED") {
					cost = "0"
				}
			}
			return response(fmt.Sprintf(`{"Data":{"Currency":"CNY","ModuleDetails":{"ModuleDetail":[{"ModuleCode":%q,"UnitPrice":0,"CostAfterDiscount":%s}]}},"Code":"Success","Success":true}`, module, cost))
		case "DescribeVpcs":
			return response(`{"TotalCount":0,"Vpcs":{"Vpc":[]}}`)
		case "CreateVpc":
			if args.Get("Tag.2.Value") != "cloudflare-https" || args.Get("Tag.3.Key") != "kite-call" {
				return nil, fmt.Errorf("VPC missing ownership or call tags")
			}
			return response(`{"VpcId":"vpc-website"}`)
		case "DescribeVSwitches":
			return response(`{"TotalCount":0,"VSwitches":{"VSwitch":[]}}`)
		case "CreateVSwitch":
			if args.Get("VpcId") != "vpc-website" || args.Get("ZoneId") != "us-west-1b" || args.Get("Tag.3.Key") != "kite-call" {
				return nil, fmt.Errorf("unexpected website subnet")
			}
			return response(`{"VSwitchId":"vsw-website"}`)
		case "DescribeSecurityGroups":
			return response(`{"SecurityGroups":{"SecurityGroup":[]}}`)
		case "CreateSecurityGroup":
			if args.Get("VpcId") != "vpc-website" || args.Get("SecurityGroupName") != "kite-servers-cf-https" || args.Get("Tag.3.Key") != "kite-call" {
				return nil, fmt.Errorf("unexpected website security group")
			}
			return response(`{"SecurityGroupId":"sg-website"}`)
		case "ModifySecurityGroupPolicy":
			if args.Get("InnerAccessPolicy") != "Drop" {
				return nil, fmt.Errorf("no internal isolation")
			}
			return response(`{"RequestId":"fixture"}`)
		case "AuthorizeSecurityGroup":
			if args.Get("Permissions.1.PortRange") != "443/443" || args.Get("Permissions.1.SourceCidrIp") != "173.245.48.0/20" {
				return nil, fmt.Errorf("unexpected website ingress")
			}
			return response(`{"RequestId":"fixture"}`)
		case "DescribeSecurityGroupAttribute":
			groupReads++
			return response(`{"InnerAccessPolicy":"Drop","Permissions":{"Permission":[{"Direction":"ingress","IpProtocol":"TCP","PortRange":"443/443","Policy":"Accept","SourceCidrIp":"173.245.48.0/20"}]}}`)
		case "RunInstances":
			if args.Get("DryRun") == "true" {
				dryCount++
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"Code":"DryRunOperation","Message":"Request validation has been passed with DryRun flag set."}`))}, nil
			}
			runCount++
			run = args
			return response(`{"InstanceIdSets":{"InstanceIdSet":["i-fixture"]}}`)
		case "DescribeInstances":
			if missingBilling {
				return response(`{"TotalCount":1,"Instances":{"Instance":[{"InstanceId":"i-fixture","InstanceType":"ecs.e-c1m2.large","ImageId":"ubuntu-fixture","ZoneId":"us-west-1b","InstanceChargeType":"PostPaid","SpotStrategy":"SpotAsPriceGo","InternetMaxBandwidthOut":0,"SpotDuration":0}]}}`)
			}
			if released {
				return response(`{"TotalCount":0,"Instances":{"Instance":[]}}`)
			}
			eip := "{}"
			if bound {
				eip = `{"AllocationId":"eip-fixture","IpAddress":"203.0.113.5"}`
			}
			return response(fmt.Sprintf(`{"TotalCount":1,"Instances":{"Instance":[{"InstanceId":"i-fixture","InstanceName":"fixture","Status":"Running","InstanceType":"ecs.e-c1m2.large","ImageId":"ubuntu-fixture","ZoneId":"us-west-1b","InstanceChargeType":"PostPaid","SpotStrategy":"SpotAsPriceGo","SpotDuration":0,"SpotInterruptionBehavior":"Stop","InternetMaxBandwidthOut":0,"EipAddress":%s,"SecurityGroupIds":{"SecurityGroupId":["sg-website"]}}]}}`, eip))
		case "DescribeEipAddresses":
			if !acquired {
				return response(`{"TotalCount":0,"EipAddresses":{"EipAddress":[]}}`)
			}
			instance, status := "", "Available"
			if bound {
				instance, status = "i-fixture", "InUse"
			}
			return response(fmt.Sprintf(`{"TotalCount":1,"EipAddresses":{"EipAddress":[{"AllocationId":"eip-fixture","IpAddress":"203.0.113.5","Status":%q,"InstanceId":%q,"InstanceType":"EcsInstance","Bandwidth":"20","ISP":"BGP","InternetChargeType":"PayByTraffic","ChargeType":"PostPaid"}]}}`, status, instance))
		case "AllocateEipAddress":
			if failAllocation {
				return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(`{"Code":"InternalError"}`))}, nil
			}
			acquired = args.Get("Bandwidth") == "20" && args.Get("InternetChargeType") == "PayByTraffic" &&
				args.Get("ISP") == "BGP" && args.Get("Tag.1.Value") == run.Get("ClientToken")
			if !acquired {
				return nil, fmt.Errorf("EIP allocation does not match approved spec")
			}
			return response(`{"AllocationId":"eip-fixture","EipAddress":"203.0.113.5"}`)
		case "AssociateEipAddress":
			attached = args.Get("AllocationId") == "eip-fixture" && args.Get("InstanceId") == "i-fixture"
			bound = attached
			return response(`{"RequestId":"fixture"}`)
		case "DescribeDisks":
			return response(`{"Disks":{"Disk":[{"DiskId":"d-fixture","DiskName":"system","Type":"system","Size":40,"Category":"cloud_essd_entry","DiskChargeType":"PostPaid","DeleteWithInstance":true}]}}`)
		case "DescribeSnapshots":
			return response(`{"Snapshots":{"Snapshot":[]}}`)
		case "UnassociateEipAddress":
			detached, bound = true, false
			releaseActions = append(releaseActions, "unbind")
			return response(`{"RequestId":"fixture"}`)
		case "ReleaseEipAddress":
			if !detached {
				return nil, fmt.Errorf("EIP released while bound")
			}
			acquired = false
			releaseActions = append(releaseActions, "release IP")
			return response(`{"RequestId":"fixture"}`)
		case "StartInstance", "StopInstance":
			return response(`{"RequestId":"fixture"}`)
		case "DeleteInstances":
			released = true
			releaseActions = append(releaseActions, "release ECS")
			return response(`{"RequestId":"fixture"}`)
		}
		return nil, fmt.Errorf("unexpected Alibaba Cloud action %q", args.Get("Action"))
	})

	added := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{CatalogID: "aliyun", Scope: "user",
		Fields: map[string]string{"access_key_id": "fixture-id", "access_key_secret": "fake"}, IdempotencyKey: "aliyun-quote"})
	var service struct{ ServiceID string }
	if added.Code != http.StatusOK || json.Unmarshal(added.Body.Bytes(), &service) != nil || service.ServiceID == "" {
		t.Fatalf("add Alibaba Cloud fixture: %d %s", added.Code, added.Body)
	}
	tool := func(name, key, arguments string) (int, string, wire.OpsCallView) {
		t.Helper()
		response := web.Request(http.MethodPost, "/v1/ops/calls", gin.H{
			"serviceId": service.ServiceID, "tool": name, "idempotencyKey": key, "arguments": json.RawMessage(arguments),
		})
		var result struct{ Call wire.OpsCallView }
		_ = json.Unmarshal(response.Body.Bytes(), &result)
		return response.Code, response.Body.String(), result.Call
	}
	confirm := func(call wire.OpsCallView) string {
		t.Helper()
		if call.Preview == nil || call.CallID == "" {
			t.Fatal("missing approval")
		}
		return web.Request(http.MethodPost, "/v1/ops/calls/"+call.CallID+"/confirm",
			gin.H{"previewHash": call.Preview.PreviewHash}).Body.String()
	}
	const args = `{"region":"us-west-1","instanceType":"ecs.e-c1m2.large","image":"ubuntu-fixture","diskGiB":40,"bandwidthMbps":20,"spot":{"strategy":"SpotAsPriceGo","durationHours":0,"interruption":"Stop"},"systemDiskCategory":"cloud_essd_entry","publicIp":"eip","ingress":"cloudflare-https","metadataTokens":"required","tags":{"lumenlan":"core-env"}}`
	_, bad, _ := tool("quote_server", "", strings.Replace(args, "lumenlan", "kite-call", 1))
	mcpCheck.Contains(t, bad, "mcp_input_invalid")
	_, opened, stale := tool("create_server", "stale", args)
	if stale.Preview == nil {
		t.Fatalf("price preview: %s", opened)
	}
	mcpCheck.Contains(t, opened, "0.0213")
	price = "0.032"
	mcpCheck.Contains(t, confirm(stale), "ops_preview_stale")
	mcpCheck.Equal(t, 0, runCount)

	price = "0.021258"
	_, _, approval := tool("create_server", "within-band", args)
	changed, err := app.sealMCP("ops-call-args|"+approval.CallID, `{"region":"cn-hangzhou","instanceType":"changed","bandwidthMbps":1}`)
	mcpCheck.NoError(t, err)
	_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET args_ct=? WHERE id=?", changed, approval.CallID)
	mcpCheck.NoError(t, err)
	price = "0.024"
	mcpCheck.Contains(t, confirm(approval), `"status":"succeeded"`)
	mcpCheck.Equal(t, 1, groupReads)
	mcpCheck.Equal(t, 1, dryCount)
	mcpCheck.Equal(t, 1, runCount)
	mcpCheck.True(t, acquired && attached)
	mcpCheck.Equal(t, approval.CallID, run.Get("ClientToken"))
	want := map[string]string{"RegionId": "us-west-1", "ZoneId": "us-west-1b", "InstanceType": "ecs.e-c1m2.large", "SpotStrategy": "SpotAsPriceGo",
		"SpotDuration": "0", "SpotInterruptionBehavior": "Stop", "SystemDisk.Category": "cloud_essd_entry", "InternetMaxBandwidthOut": "0",
		"HttpTokens": "required", "VSwitchId": "vsw-website", "SecurityGroupId": "sg-website", "Tag.2.Key": "lumenlan", "Tag.2.Value": "core-env"}
	for field, value := range want {
		mcpCheck.Equal(t, value, run.Get(field), field)
	}
	record, err := app.opsCalls().get(t.Context(), approval.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, string(record.Result), `"computePerHour":0.024`)
	mcpCheck.Contains(t, string(record.Result), `"eipId":"eip-fixture"`)
	_, start, _ := tool("preview_start_server", "", `{"region":"us-west-1","instanceId":"i-fixture"}`)
	mcpCheck.Contains(t, start, "0.0240")
	missingBilling = true
	_, unpriced, _ := tool("preview_start_server", "", `{"region":"us-west-1","instanceId":"i-fixture"}`)
	mcpCheck.Contains(t, unpriced, "server_billing_unknown")
	missingBilling = false

	_, _, release := tool("release_server", "release", `{"region":"us-west-1","instanceId":"i-fixture","deleteDisks":true,"releaseEip":true}`)
	mcpCheck.Contains(t, confirm(release), `"status":"succeeded"`)
	mcpCheck.Equal(t, []string{"unbind", "release IP", "release ECS"}, releaseActions)
	// The real reconciliation entry must refuse to treat an ECS without its quoted EIP as settled.
	_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET status='unknown',finished_at_ms=? WHERE id=?", time.Now().UnixMilli(), approval.CallID)
	mcpCheck.NoError(t, err)
	released, failAllocation = false, true
	app.reconcileOpsCalls(t.Context(), time.Now())
	record, err = app.opsCalls().get(t.Context(), approval.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "unknown", record.Status)

	_, _, generic := tool("create_server", "generic", `{"region":"cn-hangzhou","zone":"cn-hangzhou-h","instanceType":"ecs.e-c1m1.large","image":"ubuntu-fixture","name":"generic","diskGiB":40,"bandwidthMbps":5,"ingress":"ssh-relay","sshCidrs":["203.0.113.10/32"]}`)
	mcpCheck.Contains(t, confirm(generic), `"status":"succeeded"`)
	mcpCheck.Equal(t, 2, runCount)
	mcpCheck.Equal(t, 1, dryCount)
	wantLegacy := url.Values{
		"Action": {"RunInstances"}, "Version": {"2014-05-26"}, "RegionId": {"cn-hangzhou"}, "Format": {"JSON"},
		"InstanceType": {"ecs.e-c1m1.large"}, "ImageId": {"ubuntu-fixture"}, "InstanceName": {"generic"}, "ZoneId": {"cn-hangzhou-h"},
		"SystemDisk.Size": {"40"}, "InstanceChargeType": {"PostPaid"}, "Amount": {"1"}, "MinAmount": {"1"},
		"InternetChargeType": {"PayByTraffic"}, "InternetMaxBandwidthOut": {"5"}, "VSwitchId": {"vsw-legacy"}, "SecurityGroupId": {"sg-legacy"},
		"ClientToken": {generic.CallID}, "Tag.1.Key": {"kite-call"}, "Tag.1.Value": {generic.CallID}, "UserData": {""},
	}
	for _, auth := range []string{"AccessKeyId", "Signature", "SignatureNonce", "SignatureMethod", "SignatureVersion", "Timestamp"} {
		run.Del(auth)
	}
	mcpCheck.Equal(t, wantLegacy, run)

	// 杭州实例的开机预览、停机、释放；请求里的地域由传输层逐个核对。
	for _, step := range []struct{ tool, action string }{
		{"preview_start_server", "DescribeInstances"}, {"stop_server", "StopInstance"}, {"release_server", "DeleteInstances"},
	} {
		clear(actionHosts)
		_, body, call := tool(step.tool, "hangzhou-"+step.tool, `{"region":"cn-hangzhou","instanceId":"i-fixture"}`)
		if call.Preview != nil && !strings.Contains(body, `"status":"succeeded"`) {
			body = confirm(call)
		}
		mcpCheck.Contains(t, body, `"status":"succeeded"`)
		mcpCheck.Equal(t, "ecs-cn-hangzhou.aliyuncs.com", actionHosts[step.action], step.tool)
	}
}
