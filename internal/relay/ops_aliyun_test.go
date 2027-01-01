package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func TestAliyunCreateUsesApprovedQuote(t *testing.T) {
	vault := &mcpTestCredentialVault{RelayPlugin: frameTestPlugin{name: "aliyun-quote-fixture"}}
	app, router, daemon := setupMCP(t, vault)
	web := relaytestHTTP(router, "alice")
	price := "0.021258"
	instanceStatus := "Running"
	instanceBandwidth, instanceNetCharge := 0, ""
	var startCount, stopCount atomic.Int32
	var started url.Values
	var describedIDs atomic.Value
	var acquired, attached, released, bound, detached, failAllocation, missingBilling bool
	var runCount, dryCount, groupReads int
	var run url.Values
	runAnswer := ""
	diskAttrs, priceExtra, priceRelated := `"Category":"cloud_essd_entry"`, "", ""
	var askedLevel atomic.Value
	var leveled, unleveled atomic.Int32
	releaseActions := []string{}
	var actionHosts sync.Map // 并发确认时传输层会同时写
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
		actionHosts.Store(args.Get("Action"), req.URL.Hostname())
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
		if args.Get("Action") == "StartInstance" {
			startCount.Add(1)
			started = args
			return response(`{"RequestId":"fixture"}`)
		}
		if args.Get("Action") == "StopInstance" {
			stopCount.Add(1)
			return response(`{"RequestId":"fixture"}`)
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
			if level := args.Get("SystemDisk.PerformanceLevel"); level != "" {
				askedLevel.Store(level)
				leveled.Add(1)
			} else {
				unleveled.Add(1)
			}
			return response(fmt.Sprintf(`{"PriceInfo":{"Price":{"TradePrice":0.05278,"Currency":"CNY","DetailInfos":{"DetailInfo":[{"Resource":"instanceType","TradePrice":%s},{"Resource":"systemDisk","TradePrice":0.02916}%s]}}%s}}`, compute, priceExtra, priceRelated))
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
			switch runAnswer {
			case "refused":
				return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"Code":"InsufficientBalance"}`))}, nil
			case "no-id":
				return response(`{"InstanceIdSets":{"InstanceIdSet":[]}}`)
			}
			runCount++
			run = args
			return response(`{"InstanceIdSets":{"InstanceIdSet":["i-fixture"]}}`)
		case "DescribeInstances":
			describedIDs.Store(args.Get("InstanceIds"))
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
			return response(fmt.Sprintf(`{"TotalCount":1,"Instances":{"Instance":[{"InstanceId":"i-fixture","InstanceName":"fixture","Status":%q,"InstanceType":"ecs.e-c1m2.large","ImageId":"ubuntu-fixture","ZoneId":"us-west-1b","InstanceChargeType":"PostPaid","SpotStrategy":"SpotAsPriceGo","SpotDuration":0,"SpotInterruptionBehavior":"Stop","InternetMaxBandwidthOut":%d,"InternetChargeType":%q,"EipAddress":%s,"SecurityGroupIds":{"SecurityGroupId":["sg-website"]}}]}}`, instanceStatus, instanceBandwidth, instanceNetCharge, eip))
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
			return response(`{"Disks":{"Disk":[{"DiskId":"d-fixture","DiskName":"system","Type":"system","Size":40,` + diskAttrs + `,"DiskChargeType":"PostPaid","DeleteWithInstance":true}]}}`)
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

	// 预览失败被拒后云厂商恢复正常：同参数立即再发起能出新卡。
	retryArgs := strings.Replace(args, "core-env", "retry-env", 1)
	price = "-1"
	_, failed, refusedCreate := tool("create_server", "price-down", retryArgs)
	mcpCheck.True(t, refusedCreate.Preview == nil, failed)
	price = "0.021258"
	_, recovered, fresh := tool("create_server", "price-back", retryArgs)
	if fresh.Preview == nil || fresh.Status != "awaiting_confirmation" {
		t.Fatalf("preview after a refused request: %s", recovered)
	}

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
	// 新建服务器重复做会多建一台：成功后同参数再发起仍认回原来那条。
	_, _, again := tool("create_server", "within-band-again", args)
	mcpCheck.Equal(t, approval.CallID, again.CallID)
	mcpCheck.Equal(t, 1, runCount)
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

	// 开机：确认后下发到卡上那台，只发一次；价格、实例状态、旧版预览对不上时按过期处理。
	const startArgs = `{"region":"us-west-1","instanceId":"i-fixture"}`
	openStart := func(key string) wire.OpsCallView {
		t.Helper()
		instanceStatus = "Stopped"
		_, body, call := tool("start_server", key, startArgs)
		if call.Preview == nil || call.Status != "awaiting_confirmation" {
			t.Fatalf("start preview %s: %s", key, body)
		}
		return call
	}
	storedStart := func(call wire.OpsCallView) opsStoredPreview {
		t.Helper()
		row, err := app.opsCalls().get(t.Context(), call.CallID)
		mcpCheck.NoError(t, err)
		var preview opsStoredPreview
		mcpCheck.NoError(t, json.Unmarshal(row.Preview, &preview))
		return preview
	}
	first := openStart("start")
	card := storedStart(first)
	answers := make([]string, 2)
	var wait sync.WaitGroup
	for i := range answers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			answers[i] = web.Request(http.MethodPost, "/v1/ops/calls/"+first.CallID+"/confirm",
				gin.H{"previewHash": first.Preview.PreviewHash}).Body.String()
		}()
	}
	wait.Wait()
	// 落败那次的回包里可能也带着已经成功的调用，按错误码分两边。
	if strings.Contains(answers[0], "ops_call_settled") {
		answers[0], answers[1] = answers[1], answers[0]
	}
	mcpCheck.Contains(t, answers[0], `"status":"succeeded"`)
	mcpCheck.NotContains(t, answers[0], "ops_call_settled")
	mcpCheck.Contains(t, answers[1], "ops_call_settled")
	mcpCheck.Contains(t, confirm(first), "ops_call_settled")
	mcpCheck.Equal(t, int32(1), startCount.Load())
	mcpCheck.Equal(t, "i-fixture", card.ServerQuote.Spec.InstanceID)
	mcpCheck.Equal(t, card.ServerQuote.Spec.InstanceID, started.Get("InstanceId"))
	mcpCheck.Equal(t, card.ServerQuote.Spec.Region, started.Get("RegionId"))
	mcpCheck.Equal(t, "us-west-1", started.Get("RegionId"))
	target := "fixture · " + started.Get("InstanceId") + " · " + started.Get("RegionId")
	mcpCheck.Equal(t, wire.LocalText{ZH: target, EN: target}, first.Preview.Lines[0])

	// 开机结果没收到时，核对按同一台实例查到已开机，不再下发。
	_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET status='unknown',finished_at_ms=? WHERE id=?", time.Now().UnixMilli(), first.CallID)
	mcpCheck.NoError(t, err)
	instanceStatus = "Running"
	describedIDs.Store("")
	app.reconcileOpsCalls(t.Context(), time.Now())
	settled, err := app.opsCalls().get(t.Context(), first.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "succeeded", settled.Status)
	mcpCheck.Equal(t, `["i-fixture"]`, describedIDs.Load())
	mcpCheck.Equal(t, int32(1), startCount.Load())

	// 开机、停机做完还会再做：上一次成功后出新卡并真的下发；还在等确认时重复发起是同一张卡。
	asked := web.Request(http.MethodPatch, "/v1/ops/connections/"+service.ServiceID+"/policy",
		gin.H{"policy": gin.H{"read": "direct", "write": "ask", "cost": "ask", "delete": "ask", "unrated": "ask"}, "idempotencyKey": "ask-writes"})
	mcpCheck.Equal(t, http.StatusOK, asked.Code, asked.Body.String())
	pendingStop := func() opsCall {
		t.Helper()
		for range 2 {
			got := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
				wire.MCPServicesCall{Name: "aliyun__stop_server", Arguments: json.RawMessage(startArgs)})
			mcpCheck.Equal(t, "", got.ErrorCode, got.Message)
		}
		var id string
		var count int
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(t.Context(),
			"SELECT COUNT(*), COALESCE(MAX(id),'') FROM ops_calls WHERE tool='stop_server' AND status='awaiting_confirmation'").Scan(&count, &id))
		mcpCheck.Equal(t, 1, count)
		row, err := app.opsCalls().get(t.Context(), id)
		mcpCheck.NoError(t, err)
		return row
	}
	stop := func() {
		t.Helper()
		row := pendingStop()
		body := web.Request(http.MethodPost, "/v1/ops/calls/"+row.ID+"/confirm", gin.H{"previewHash": row.PreviewHash}).Body.String()
		mcpCheck.Contains(t, body, `"status":"succeeded"`)
	}
	stop()
	second := openStart("start-again")
	mcpCheck.Contains(t, confirm(second), `"status":"succeeded"`)
	mcpCheck.Equal(t, int32(2), startCount.Load())
	stop()
	mcpCheck.Equal(t, int32(2), stopCount.Load())

	repriced := openStart("start-repriced")
	mcpCheck.Equal(t, repriced.CallID, openStart("start-repriced-again").CallID)
	price = "0.032"
	mcpCheck.Contains(t, confirm(repriced), "ops_preview_stale")
	price = "0.024"
	moved := openStart("start-moved")
	instanceStatus = "Running"
	mcpCheck.Contains(t, confirm(moved), "ops_preview_stale")
	legacy := openStart("start-legacy")
	old := storedStart(legacy)
	old.ServerQuote.Spec.InstanceID, old.Reconcile.InstanceID = "", ""
	raw, err := json.Marshal(old)
	mcpCheck.NoError(t, err)
	_, err = app.opsCalls().db.ExecContext(t.Context(), "UPDATE ops_calls SET preview_json=? WHERE id=?", raw, legacy.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, confirm(legacy), "ops_preview_stale")
	mcpCheck.Equal(t, int32(2), startCount.Load())

	// 普通公网带宽只按流量报价：固定带宽计费不出卡，出卡后改成固定带宽也不下发。
	bound, acquired = false, false
	instanceStatus, instanceBandwidth, instanceNetCharge = "Stopped", 5, "PayByBandwidth"
	_, fixed, refused := tool("start_server", "start-fixed-bandwidth", startArgs)
	mcpCheck.Contains(t, fixed, "server_billing_unknown")
	mcpCheck.True(t, refused.Preview == nil)
	said := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall,
		wire.MCPServicesCall{Name: "aliyun__start_server", Arguments: json.RawMessage(startArgs)})
	mcpCheck.Equal(t, "算不准这台服务器开机后的费用，所以没有发起开机。常见原因是按固定带宽计费，或镜像等需要另外付费。请到云厂商控制台启动它，费用以控制台显示为准。", said.Message)
	instanceNetCharge = "PayByTraffic"
	metered := openStart("start-metered")
	instanceNetCharge = "PayByBandwidth"
	mcpCheck.Contains(t, confirm(metered), "server_billing_unknown")
	mcpCheck.Equal(t, int32(2), startCount.Load())
	instanceBandwidth, instanceNetCharge = 0, ""

	// ESSD 系统盘按实际性能等级询价，两次询价都带；新建和其它类别不带；等级变了旧卡过期。
	mcpCheck.Equal(t, int32(0), leveled.Load())
	diskAttrs = `"Category":"cloud_essd","PerformanceLevel":"PL2"`
	unleveled.Store(0)
	graded := openStart("start-pl2")
	mcpCheck.Equal(t, "PL2", askedLevel.Load())
	mcpCheck.Equal(t, int32(0), unleveled.Load())
	diskAttrs = `"Category":"cloud_essd","PerformanceLevel":"PL3"`
	mcpCheck.Contains(t, confirm(graded), "ops_preview_stale")
	diskAttrs = `"Category":"cloud_essd"`
	_, ungraded, _ := tool("start_server", "start-ungraded", startArgs)
	mcpCheck.Contains(t, ungraded, "server_billing_unknown")
	diskAttrs = `"Category":"cloud_essd_entry","PerformanceLevel":"PL0"`
	leveled.Store(0)
	// 镜像另收费或金额认不出时不出卡；金额为 0、带宽项照常出卡，新增运行费只算实例规格价。
	for i, extra := range []struct{ detail, related, want string }{
		{`,{"Resource":"image","TradePrice":0.5}`, "", "server_billing_unknown"},
		{`,{"Resource":"image","TradePrice":"n/a"}`, "", "server_billing_unknown"},
		{"", `,"RelatedPrice":{"MarketplaceImagePrice":{"TradePrice":100}}`, "server_billing_unknown"},
		{`,{"Resource":"image","TradePrice":0},{"Resource":"bandwidth","TradePrice":0.8}`, "", "awaiting_confirmation"},
	} {
		priceExtra, priceRelated = extra.detail, extra.related
		_, body, call := tool("start_server", fmt.Sprint("start-image-", i), startArgs)
		mcpCheck.Contains(t, body, extra.want)
		if call.Preview != nil {
			mcpCheck.Equal(t, wire.Money{AmountMinor: 2, Currency: "CNY"}, call.Preview.Quote.Unit)
		}
	}
	mcpCheck.Equal(t, int32(0), leveled.Load())
	priceExtra = ""
	bound, acquired = true, true
	instanceStatus = "Running"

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

	// 云厂商明确拒绝新建后，同参数立即再发起能出新卡。
	const refusedArgs = `{"region":"cn-hangzhou","zone":"cn-hangzhou-h","instanceType":"ecs.e-c1m1.large","image":"ubuntu-fixture","name":"refused","diskGiB":40,"bandwidthMbps":5,"ingress":"ssh-relay","sshCidrs":["203.0.113.10/32"]}`
	runAnswer = "refused"
	_, _, short := tool("create_server", "short-of-balance", refusedArgs)
	mcpCheck.Contains(t, confirm(short), "server_insufficient_balance")
	_, reopened, topped := tool("create_server", "topped-up", refusedArgs)
	if topped.CallID == short.CallID || topped.Status != "awaiting_confirmation" {
		t.Fatalf("preview after a refused create: %s", reopened)
	}
	// 受理了却没带回实例编号：机器可能已经建出来，记结果未知，不记失败。
	runAnswer = "no-id"
	confirm(topped)
	record, err = app.opsCalls().get(t.Context(), topped.CallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "unknown", record.Status)

	// 云版挂钩：云厂商已经建出机器、收尾登记失败记结果未知；下发前的准备失败仍记失败。
	runAnswer = ""
	hooks := &opsHooksFixture{RelayPlugin: frameTestPlugin{name: "ops-hooks-fixture"}}
	app.plugins = append(app.plugins, hooks)
	app.mcp.catalog, err = app.mcp.catalog.Overlay(opsInternalCatalog{})
	mcpCheck.NoError(t, err)
	internal := hostMCP{app}.Ops()
	createWithHooks := func(name string) opsCall {
		t.Helper()
		opened, err := internal.Open(t.Context(), ext.OpsInternalCall{Owner: "user-alice", Member: "user-alice", Via: "web",
			ServiceID: service.ServiceID, Tool: "create_server", IdempotencyKey: name,
			Args: json.RawMessage(strings.Replace(refusedArgs, "refused", name, 1))})
		mcpCheck.NoError(t, err)
		pending, err := app.opsCalls().get(t.Context(), opened.CallID)
		mcpCheck.NoError(t, err)
		_, err = internal.Confirm(t.Context(), "user-alice", pending.ID, "user-alice", pending.PreviewHash)
		mcpCheck.NoError(t, err)
		done, err := app.opsCalls().get(t.Context(), pending.ID)
		mcpCheck.NoError(t, err)
		return done
	}
	before := runCount
	hooks.settleErr = errors.New("register failed")
	unsettled := createWithHooks("unsettled")
	mcpCheck.Equal(t, "unknown", unsettled.Status)
	mcpCheck.Equal(t, "ops_outcome_unknown", unsettled.Code)
	mcpCheck.Contains(t, string(unsettled.Result), "i-fixture")
	mcpCheck.Equal(t, before+1, runCount)
	hooks.prepareErr = errors.New("prepare failed")
	unprepared := createWithHooks("unprepared")
	mcpCheck.Equal(t, "failed", unprepared.Status)
	mcpCheck.Equal(t, before+1, runCount)

	// 杭州实例的开机预览、停机、释放；请求里的地域由传输层逐个核对。
	for _, step := range []struct{ tool, action string }{
		{"preview_start_server", "DescribeInstances"}, {"stop_server", "StopInstance"}, {"release_server", "DeleteInstances"},
	} {
		actionHosts.Clear()
		_, body, call := tool(step.tool, "hangzhou-"+step.tool, `{"region":"cn-hangzhou","instanceId":"i-fixture"}`)
		if call.Preview != nil && !strings.Contains(body, `"status":"succeeded"`) {
			body = confirm(call)
		}
		mcpCheck.Contains(t, body, `"status":"succeeded"`)
		host, _ := actionHosts.Load(step.action)
		mcpCheck.Equal(t, "ecs-cn-hangzhou.aliyuncs.com", host, step.tool)
	}
}

// opsInternalCatalog 像云版那样把新建服务器标成只走内部入口。
type opsInternalCatalog struct{ ext.OpsEdition }

func (opsInternalCatalog) CatalogOverlay(base []ext.OpsCatalogEntry) []ext.OpsCatalogEntry {
	for _, entry := range base {
		for i := range entry.Tools {
			if entry.ID == "aliyun" && entry.Tools[i].Name == "create_server" {
				entry.Tools[i].Internal = true
			}
		}
	}
	return base
}

type opsHooksFixture struct {
	ext.RelayPlugin
	prepareErr, settleErr error
}

func (h *opsHooksFixture) PrepareOpsInternal(_ context.Context, _ string, call ext.OpsInternalCall) (json.RawMessage, error) {
	// 核心下发后会清空这份参数，不能直接交回 call.Args。
	return slices.Clone(call.Args), h.prepareErr
}

func (h *opsHooksFixture) SettleOpsInternal(_ context.Context, _ string, _ ext.OpsInternalCall, upstream json.RawMessage) (json.RawMessage, error) {
	return upstream, h.settleErr
}
