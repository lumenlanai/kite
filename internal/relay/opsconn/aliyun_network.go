package opsconn

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

type aliSecurityGroup struct {
	SecurityGroupId   string
	SecurityGroupName string
	ServiceManaged    bool
	Tags              struct {
		Tag []struct{ TagKey, TagValue string }
	}
}

func (group aliSecurityGroup) createdByKite() bool {
	if group.ServiceManaged || group.SecurityGroupId == "" {
		return false
	}
	managed, tagged := false, false
	for _, tag := range group.Tags.Tag {
		managed = managed || tag.TagKey == "kite-managed" && tag.TagValue == "1"
		tagged = tagged || tag.TagKey == "kite-call" && strings.HasPrefix(tag.TagValue, "oc_")
	}
	return managed && tagged
}

func (group aliSecurityGroup) profile() string {
	for _, tag := range group.Tags.Tag {
		if tag.TagKey == "kite-profile" {
			return tag.TagValue
		}
	}
	return ""
}

func (a aliyun) describeSecurityGroups(ctx context.Context, cred *OpsCredential, region string, query url.Values) ([]aliSecurityGroup, error) {
	var result struct {
		SecurityGroups struct{ SecurityGroup []aliSecurityGroup }
	}
	if err := a.rpc(ctx, cred, "ecs", region, "DescribeSecurityGroups", query, &result); err != nil {
		return nil, err
	}
	return result.SecurityGroups.SecurityGroup, nil
}

func (a aliyun) groupExclusive(ctx context.Context, cred *OpsCredential, region, groupID, releasingInstance string) (bool, error) {
	var primary aliInstances
	if err := a.rpc(ctx, cred, "ecs", region, "DescribeInstances", url.Values{"SecurityGroupId": {groupID}, "PageSize": {"10"}}, &primary); err != nil {
		return false, err
	}
	if primary.TotalCount > len(primary.Instances.Instance) {
		return false, nil
	}
	for _, instance := range primary.Instances.Instance {
		if instance.InstanceID == "" || instance.InstanceID != releasingInstance {
			return false, nil
		}
	}
	var secondary struct {
		NextToken            string
		NetworkInterfaceSets struct {
			NetworkInterfaceSet []struct {
				InstanceId      string
				DeleteOnRelease bool
			}
		}
	}
	if err := a.rpc(ctx, cred, "ecs", region, "DescribeNetworkInterfaces",
		url.Values{"SecurityGroupId": {groupID}, "Type": {"Secondary"}, "MaxResults": {"10"}}, &secondary); err != nil {
		return false, err
	}
	if secondary.NextToken != "" {
		return false, nil
	}
	for _, eni := range secondary.NetworkInterfaceSets.NetworkInterfaceSet {
		if eni.InstanceId == "" || eni.InstanceId != releasingInstance || !eni.DeleteOnRelease {
			return false, nil
		}
	}
	return true, nil
}

func (a aliyun) releaseGroup(ctx context.Context, cred *OpsCredential, region, id, instance string) (aliSecurityGroup, bool, error) {
	groups, err := a.describeSecurityGroups(ctx, cred, region, url.Values{"SecurityGroupId": {id}, "MaxResults": {"10"}})
	if err != nil {
		return aliSecurityGroup{}, false, err
	}
	for _, group := range groups {
		if group.SecurityGroupId == id {
			if !group.createdByKite() {
				return group, false, nil
			}
			exclusive, err := a.groupExclusive(ctx, cred, region, id, instance)
			return group, exclusive, err
		}
	}
	return aliSecurityGroup{}, false, nil
}

func (a aliyun) cleanupReleasedGroups(ctx context.Context, cred *OpsCredential, target ReconcileTarget) error {
	for _, id := range target.DeleteGroups {
		_, exclusive, err := a.releaseGroup(ctx, cred, target.Region, id, "")
		if err != nil {
			return err
		}
		if !exclusive {
			continue
		}
		err = a.rpc(ctx, cred, "ecs", target.Region, "DeleteSecurityGroup", url.Values{"SecurityGroupId": {id}}, nil)
		var vendor *UpstreamError
		if err != nil && !(errors.As(err, &vendor) && vendor.VendorCode == "InvalidSecurityGroupId.NotFound") {
			return err
		}
	}
	return nil
}

func (a aliyun) reusableGroup(ctx context.Context, cred *OpsCredential, region, vpc string, cidrs []string) (string, error) {
	groups, err := a.describeSecurityGroups(ctx, cred, region, url.Values{
		"VpcId": {vpc}, "Tag.1.Key": {"kite-managed"}, "Tag.1.Value": {"1"}, "MaxResults": {"10"},
	})
	if err != nil {
		return "", err
	}
	want := append([]string(nil), cidrs...)
	for i, cidr := range want {
		want[i] = netip.MustParsePrefix(cidr).Masked().String()
	}
	slices.Sort(want)
	for _, group := range groups {
		if !group.createdByKite() || group.profile() != "" && group.profile() != "ssh-relay" {
			continue
		}
		var result struct {
			NextToken   string
			Permissions struct {
				Permission []struct {
					Direction, IpProtocol, PortRange, Policy, SourceCidrIp, Ipv6SourceCidrIp, DestCidrIp,
					Ipv6DestCidrIp, SourceGroupId, DestGroupId, SourcePrefixListId, DestPrefixListId string
				}
			}
		}
		query := url.Values{"SecurityGroupId": {group.SecurityGroupId}, "Direction": {"all"}, "MaxResults": {"100"}}
		if err := a.rpc(ctx, cred, "ecs", region, "DescribeSecurityGroupAttribute", query, &result); err != nil {
			return "", err
		}
		var actual []string
		for _, rule := range result.Permissions.Permission {
			if !strings.EqualFold(rule.Direction, "ingress") || !strings.EqualFold(rule.IpProtocol, "tcp") ||
				rule.PortRange != "22/22" || !strings.EqualFold(rule.Policy, "accept") || rule.SourceGroupId != "" ||
				rule.DestGroupId != "" || rule.SourcePrefixListId != "" || rule.DestPrefixListId != "" ||
				rule.DestCidrIp != "" || rule.Ipv6DestCidrIp != "" {
				break
			}
			cidr := rule.SourceCidrIp
			if cidr == "" {
				cidr = rule.Ipv6SourceCidrIp
			}
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil {
				break
			}
			actual = append(actual, prefix.Masked().String())
		}
		slices.Sort(actual)
		if result.NextToken == "" && len(actual) == len(result.Permissions.Permission) && slices.Equal(actual, want) {
			return group.SecurityGroupId, nil
		}
	}
	return "", nil
}

func (a aliyun) resolveStartRegion(ctx context.Context, cred *OpsCredential, in *cloudArgs) error {
	for _, region := range a.entry.Regions {
		in.Region = region
		_, err := a.instance(ctx, cred, *in)
		if !errors.Is(err, ErrInstanceMissing) {
			return err
		}
	}
	return ErrInstanceMissing
}
