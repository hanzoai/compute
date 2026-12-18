// Copyright 2023 Hanzo Industries Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2Types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/hanzoai/compute/logs"
)

type MachineAwsClient struct {
	Client          *ec2.Client
	region          string
	accessKeyID     string
	accessKeySecret string
	httpClient      *http.Client
	endpointURL     string
}

func newMachineAwsClient(accessKeyId string, accessKeySecret string, region string, hc *http.Client) (MachineAwsClient, error) {
	if region == "" {
		region = "us-east-1"
	}
	if hc == nil {
		hc = directHTTP()
	}
	client, err := buildEC2Client(accessKeyId, accessKeySecret, region, hc, "")
	if err != nil {
		return MachineAwsClient{}, err
	}
	return MachineAwsClient{
		Client:          client,
		region:          region,
		accessKeyID:     accessKeyId,
		accessKeySecret: accessKeySecret,
		httpClient:      hc,
	}, nil
}

func buildEC2Client(accessKeyId, accessKeySecret, region string, hc *http.Client, endpointURL string) (*ec2.Client, error) {
	if region == "" {
		region = "us-east-1"
	}
	if hc == nil {
		hc = directHTTP()
	}
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region),
		config.WithHTTPClient(hc),
	}
	if accessKeyId != "" || accessKeySecret != "" {
		opts = append(opts, config.WithCredentialsProvider(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			return aws.Credentials{
				AccessKeyID:     accessKeyId,
				SecretAccessKey: accessKeySecret,
			}, nil
		})))
	}
	cfg, err := config.LoadDefaultConfig(context.TODO(), opts...)
	if err != nil {
		return nil, err
	}
	var ec2Opts []func(*ec2.Options)
	if endpointURL != "" {
		ec2Opts = append(ec2Opts, func(o *ec2.Options) {
			o.BaseEndpoint = aws.String(endpointURL)
		})
	}
	return ec2.NewFromConfig(cfg, ec2Opts...), nil
}

func getMachineFromAwsInstance(instance ec2Types.Instance) *Machine {
	machine := &Machine{
		Name:        *instance.InstanceId,
		Id:          *instance.InstanceId,
		Region:      *instance.Placement.AvailabilityZone,
		DisplayName: *instance.InstanceId,
	}

	if instance.InstanceType != "" {
		machine.Size = string(instance.InstanceType)
	}

	if len(instance.Tags) > 0 {
		for _, tag := range instance.Tags {
			machine.Tag += fmt.Sprintf("%s=%s,", *tag.Key, *tag.Value)
		}
	}

	machine.State = string(instance.State.Name)

	return machine
}

func (client MachineAwsClient) GetMachines() ([]*Machine, error) {
	input := &ec2.DescribeInstancesInput{}
	output, err := client.Client.DescribeInstances(context.TODO(), input)
	if err != nil {
		return nil, err
	}

	machines := []*Machine{}
	for _, reservation := range output.Reservations {
		for _, instance := range reservation.Instances {
			machine := getMachineFromAwsInstance(instance)
			machines = append(machines, machine)
		}
	}

	return machines, nil
}

func (client MachineAwsClient) GetMachine(name string) (*Machine, error) {
	input := &ec2.DescribeInstancesInput{
		InstanceIds: []string{name},
	}

	output, err := client.Client.DescribeInstances(context.TODO(), input)
	if err != nil {
		return nil, err
	}

	if len(output.Reservations) == 0 || len(output.Reservations[0].Instances) == 0 {
		return nil, fmt.Errorf("Instance not found: %s", name)
	}

	instance := output.Reservations[0].Instances[0]
	return getMachineFromAwsInstance(instance), nil
}

func (client MachineAwsClient) UpdateMachineState(name string, state string) (bool, string, error) {
	switch state {
	case "Running":
		input := &ec2.StartInstancesInput{
			InstanceIds: []string{name},
		}
		_, err := client.Client.StartInstances(context.TODO(), input)
		if err != nil {
			return false, "", err
		}
	case "Stopped":
		input := &ec2.StopInstancesInput{
			InstanceIds: []string{name},
		}
		_, err := client.Client.StopInstances(context.TODO(), input)
		if err != nil {
			return false, "", err
		}
	default:
		return false, fmt.Sprintf("Unsupported state: %s", state), nil
	}

	return true, fmt.Sprintf("Instance: [%s]'s state has been successfully updated to: [%s]", name, state), nil
}

func (client MachineAwsClient) CreateMachine(spec *CreateMachineSpec) (*Machine, error) {
	if spec.ImageID == "" {
		return nil, fmt.Errorf("imageId is required for AWS instance creation")
	}

	instanceType := ec2Types.InstanceType(spec.InstanceType)
	if spec.InstanceType == "" {
		instanceType = ec2Types.InstanceTypeT3Medium
	}

	// Build tags
	var tags []ec2Types.Tag
	tags = append(tags, ec2Types.Tag{
		Key:   aws.String("Name"),
		Value: aws.String(spec.DisplayName),
	})
	if spec.OS != "" {
		tags = append(tags, ec2Types.Tag{
			Key:   aws.String("OS"),
			Value: aws.String(spec.OS),
		})
	}
	tags = append(tags, ec2Types.Tag{
		Key:   aws.String("ManagedBy"),
		Value: aws.String("hanzo-visor"),
	})
	for k, v := range spec.Tags {
		tags = append(tags, ec2Types.Tag{
			Key:   aws.String(k),
			Value: aws.String(v),
		})
	}

	input := &ec2.RunInstancesInput{
		ImageId:      aws.String(spec.ImageID),
		InstanceType: instanceType,
		MinCount:     aws.Int32(1),
		MaxCount:     aws.Int32(1),
		TagSpecifications: []ec2Types.TagSpecification{
			{
				ResourceType: ec2Types.ResourceTypeInstance,
				Tags:         tags,
			},
		},
	}

	output, err := client.Client.RunInstances(context.TODO(), input)
	if err != nil {
		return nil, fmt.Errorf("failed to launch EC2 instance: %w", err)
	}

	if len(output.Instances) == 0 {
		return nil, fmt.Errorf("RunInstances returned no instances")
	}

	return getMachineFromAwsInstance(output.Instances[0]), nil
}

// Resell exposes AWS EC2's cloud compute backend over the same credentials and
// bounded transport MachineAwsClient already holds.
func (c MachineAwsClient) Cloud() Cloud {
	return &awsCloud{client: c}
}

const awsRegionCacheTTL = 10 * time.Minute
const awsMaxRegionConcurrency = 6

type awsCloud struct {
	client MachineAwsClient

	regionsMu    sync.RWMutex
	regionsCache []string
	regionsAt    time.Time
}

func (b *awsCloud) Provider() string { return providerAWS }

func (b *awsCloud) ec2ForRegion(region string) (*ec2.Client, error) {
	if region == "" || region == b.client.region {
		return b.client.Client, nil
	}
	return buildEC2Client(b.client.accessKeyID, b.client.accessKeySecret, region, b.client.httpClient, b.client.endpointURL)
}

// scanRegions returns every enabled region for this AWS account (with the
// client's default region listed first) so multi-region instances are always
// visible to list, lookup, metering, and termination. Falls back to the default
// region when DescribeRegions is unavailable.
func (b *awsCloud) scanRegions(ctx context.Context) []string {
	b.regionsMu.RLock()
	if len(b.regionsCache) > 0 && time.Since(b.regionsAt) < awsRegionCacheTTL {
		out := append([]string(nil), b.regionsCache...)
		b.regionsMu.RUnlock()
		return out
	}
	b.regionsMu.RUnlock()

	slugs, err := b.enabledRegionSlugs(ctx)
	if err != nil || len(slugs) == 0 {
		if b.client.region != "" {
			return []string{b.client.region}
		}
		return []string{"us-east-1"}
	}
	ordered := make([]string, 0, len(slugs)+1)
	if b.client.region != "" {
		ordered = append(ordered, b.client.region)
	}
	for _, s := range slugs {
		if s == b.client.region {
			continue
		}
		ordered = append(ordered, s)
	}
	b.regionsMu.Lock()
	b.regionsCache = ordered
	b.regionsAt = time.Now()
	b.regionsMu.Unlock()
	return append([]string(nil), ordered...)
}

func (b *awsCloud) Reachable(ctx context.Context) error {
	_, err := b.client.Client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{
		AllRegions: aws.Bool(false),
	})
	if err != nil {
		return fmt.Errorf("configured AWS account unreachable: %w", err)
	}
	return nil
}

// awsRegionNames provides human-readable names for standard AWS regions.
var awsRegionNames = map[string]string{
	"us-east-1":      "US East (N. Virginia)",
	"us-east-2":      "US East (Ohio)",
	"us-west-1":      "US West (N. California)",
	"us-west-2":      "US West (Oregon)",
	"eu-west-1":      "Europe (Ireland)",
	"eu-west-2":      "Europe (London)",
	"eu-central-1":   "Europe (Frankfurt)",
	"eu-north-1":     "Europe (Stockholm)",
	"ap-southeast-1": "Asia Pacific (Singapore)",
	"ap-southeast-2": "Asia Pacific (Sydney)",
	"ap-northeast-1": "Asia Pacific (Tokyo)",
	"ap-south-1":     "Asia Pacific (Mumbai)",
	"sa-east-1":      "South America (Sao Paulo)",
	"ca-central-1":   "Canada (Central)",
}

type awsSKU struct {
	slug       string
	vcpus      int
	memoryMB   int
	diskGB     int
	hourlyList float64 // AWS US on-demand list price (USD/hr); never surfaced directly
	gpu        *GPUSpec
	gpuRegions []string // empty = all enabled AWS regions
}

// awsCatalog defines the native AWS EC2 CPU and GPU catalog available for
// resale. Every list price passes through HanzoPrice (pricing.go) before leaving
// this package — wholesale prices are never exposed.
var awsCatalog = []awsSKU{
	// General-purpose & compute-optimized CPU
	{slug: "t3.small", vcpus: 2, memoryMB: 2048, diskGB: 30, hourlyList: 0.0208},
	{slug: "t3.medium", vcpus: 2, memoryMB: 4096, diskGB: 40, hourlyList: 0.0416},
	{slug: "t3.large", vcpus: 2, memoryMB: 8192, diskGB: 50, hourlyList: 0.0832},
	{slug: "t3.xlarge", vcpus: 4, memoryMB: 16384, diskGB: 80, hourlyList: 0.1664},
	{slug: "m7i.large", vcpus: 2, memoryMB: 8192, diskGB: 80, hourlyList: 0.1008},
	{slug: "m7i.xlarge", vcpus: 4, memoryMB: 16384, diskGB: 100, hourlyList: 0.2016},
	{slug: "m7i.2xlarge", vcpus: 8, memoryMB: 32768, diskGB: 160, hourlyList: 0.4032},
	{slug: "m7i.4xlarge", vcpus: 16, memoryMB: 65536, diskGB: 320, hourlyList: 0.8064},
	{slug: "c7i.large", vcpus: 2, memoryMB: 4096, diskGB: 50, hourlyList: 0.08925},
	{slug: "c7i.xlarge", vcpus: 4, memoryMB: 8192, diskGB: 80, hourlyList: 0.1785},
	{slug: "c7i.2xlarge", vcpus: 8, memoryMB: 16384, diskGB: 160, hourlyList: 0.357},
	{slug: "c7i.4xlarge", vcpus: 16, memoryMB: 32768, diskGB: 320, hourlyList: 0.714},
	{slug: "r7i.xlarge", vcpus: 4, memoryMB: 32768, diskGB: 160, hourlyList: 0.2646},
	{slug: "r7i.2xlarge", vcpus: 8, memoryMB: 65536, diskGB: 320, hourlyList: 0.5292},

	// NVIDIA A10G (G5)
	{slug: "g5.xlarge", vcpus: 4, memoryMB: 16384, diskGB: 250, hourlyList: 1.006, gpu: &GPUSpec{Count: 1, Model: "A10G", Vram: 24, VramUnit: "GiB"}},
	{slug: "g5.2xlarge", vcpus: 8, memoryMB: 32768, diskGB: 450, hourlyList: 1.212, gpu: &GPUSpec{Count: 1, Model: "A10G", Vram: 24, VramUnit: "GiB"}},
	{slug: "g5.12xlarge", vcpus: 48, memoryMB: 196608, diskGB: 3800, hourlyList: 5.672, gpu: &GPUSpec{Count: 4, Model: "A10G", Vram: 96, VramUnit: "GiB"}},

	// NVIDIA L4 (G6)
	{slug: "g6.xlarge", vcpus: 4, memoryMB: 16384, diskGB: 250, hourlyList: 0.8048, gpu: &GPUSpec{Count: 1, Model: "L4", Vram: 24, VramUnit: "GiB"}},
	{slug: "g6.12xlarge", vcpus: 48, memoryMB: 196608, diskGB: 3800, hourlyList: 4.602, gpu: &GPUSpec{Count: 4, Model: "L4", Vram: 96, VramUnit: "GiB"}},

	// NVIDIA L40S (G6e)
	{slug: "g6e.xlarge", vcpus: 4, memoryMB: 32768, diskGB: 250, hourlyList: 1.861, gpu: &GPUSpec{Count: 1, Model: "L40S", Vram: 48, VramUnit: "GiB"}},
	{slug: "g6e.12xlarge", vcpus: 48, memoryMB: 393216, diskGB: 3800, hourlyList: 10.493, gpu: &GPUSpec{Count: 4, Model: "L40S", Vram: 192, VramUnit: "GiB"}},
	{slug: "g6e.48xlarge", vcpus: 192, memoryMB: 1572864, diskGB: 7600, hourlyList: 30.131, gpu: &GPUSpec{Count: 8, Model: "L40S", Vram: 384, VramUnit: "GiB"}},

	// NVIDIA A100 (P4d / P4de)
	{slug: "p4d.24xlarge", vcpus: 96, memoryMB: 1179648, diskGB: 8000, hourlyList: 21.9576, gpu: &GPUSpec{Count: 8, Model: "A100-40GB", Vram: 320, VramUnit: "GiB"}, gpuRegions: []string{"us-east-1", "us-east-2", "us-west-2", "eu-west-1", "ap-northeast-1"}},
	{slug: "p4de.24xlarge", vcpus: 96, memoryMB: 1179648, diskGB: 8000, hourlyList: 27.447, gpu: &GPUSpec{Count: 8, Model: "A100-80GB", Vram: 640, VramUnit: "GiB"}, gpuRegions: []string{"us-east-1", "us-east-2", "us-west-2"}},

	// NVIDIA H100 (P5) & H200 (P5e / P5en)
	{slug: "p5.48xlarge", vcpus: 192, memoryMB: 2097152, diskGB: 30400, hourlyList: 55.04, gpu: &GPUSpec{Count: 8, Model: "H100", Vram: 640, VramUnit: "GiB"}, gpuRegions: []string{"us-east-1", "us-east-2", "us-west-2", "eu-central-1", "ap-northeast-1"}},
	{slug: "p5e.48xlarge", vcpus: 192, memoryMB: 2097152, diskGB: 30400, hourlyList: 63.30, gpu: &GPUSpec{Count: 8, Model: "H200", Vram: 1128, VramUnit: "GiB"}, gpuRegions: []string{"us-east-1", "us-east-2", "us-west-2"}},
	{slug: "p5en.48xlarge", vcpus: 192, memoryMB: 2097152, diskGB: 30400, hourlyList: 68.80, gpu: &GPUSpec{Count: 8, Model: "H200", Vram: 1128, VramUnit: "GiB"}, gpuRegions: []string{"us-east-1", "us-east-2", "us-west-2"}},
}

const hoursPerMonth = 730.0

func isAWSGPUSlug(slug string) bool {
	s := strings.ToLower(slug)
	return strings.HasPrefix(s, "p4") || strings.HasPrefix(s, "p5") ||
		strings.HasPrefix(s, "g5") || strings.HasPrefix(s, "g6") || strings.HasPrefix(s, "g4")
}

func (b *awsCloud) enabledRegionSlugs(ctx context.Context) ([]string, error) {
	out, err := b.client.Client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{
		AllRegions: aws.Bool(false),
	})
	if err != nil {
		return nil, fmt.Errorf("list AWS regions: %w", err)
	}
	slugs := make([]string, 0, len(out.Regions))
	for _, r := range out.Regions {
		if r.RegionName != nil && *r.RegionName != "" {
			slugs = append(slugs, *r.RegionName)
		}
	}
	sort.Strings(slugs)
	return slugs, nil
}

func (b *awsCloud) ListRegions(ctx context.Context) ([]RegionInfo, error) {
	slugs, err := b.enabledRegionSlugs(ctx)
	if err != nil {
		return nil, err
	}
	allSizeSlugs := make([]string, 0, len(awsCatalog))
	for _, sku := range awsCatalog {
		allSizeSlugs = append(allSizeSlugs, sku.slug)
	}
	regions := make([]RegionInfo, 0, len(slugs))
	for _, slug := range slugs {
		name := awsRegionNames[slug]
		if name == "" {
			name = slug
		}
		regions = append(regions, RegionInfo{
			Slug:      slug,
			Name:      name,
			Available: true,
			Features:  []string{"virtio", "ipv6", "metadata", "ebs"},
			Sizes:     allSizeSlugs,
		})
	}
	return regions, nil
}

func (b *awsCloud) ListSizes(ctx context.Context) ([]SizeInfo, error) {
	enabled, err := b.enabledRegionSlugs(ctx)
	if err != nil {
		return nil, err
	}
	enabledSet := make(map[string]bool, len(enabled))
	for _, r := range enabled {
		enabledSet[r] = true
	}

	sizes := make([]SizeInfo, 0, len(awsCatalog))
	for _, sku := range awsCatalog {
		isGPU := sku.gpu != nil
		var regions []string
		if len(sku.gpuRegions) > 0 {
			for _, r := range sku.gpuRegions {
				if enabledSet[r] {
					regions = append(regions, r)
				}
			}
			if len(regions) == 0 {
				regions = append(regions, enabled...)
			}
		} else {
			regions = append(regions, enabled...)
		}
		var gpuCopy *GPUSpec
		if sku.gpu != nil {
			g := *sku.gpu
			gpuCopy = &g
		}
		sizes = append(sizes, SizeInfo{
			Slug:         sku.slug,
			Vcpus:        sku.vcpus,
			MemoryMB:     sku.memoryMB,
			DiskGB:       sku.diskGB,
			Available:    len(regions) > 0,
			Regions:      regions,
			GPU:          gpuCopy,
			Currency:     "USD",
			PriceHourly:  HanzoPrice(sku.hourlyList, isGPU),
			PriceMonthly: HanzoPrice(sku.hourlyList*hoursPerMonth, isGPU),
		})
	}
	return sizes, nil
}

// isEKSWorkerInstance reports whether an EC2 instance is an EKS-managed worker
// node so the hourly machine meter never double-bills Kubernetes nodes.
func isEKSWorkerInstance(inst ec2Types.Instance) bool {
	for _, t := range inst.Tags {
		if t.Key == nil {
			continue
		}
		k := *t.Key
		if k == "eks:cluster-name" || k == "eks:nodegroup-name" || strings.HasPrefix(k, "kubernetes.io/cluster/") {
			return true
		}
	}
	return false
}

func awsTagMap(tags []ec2Types.Tag) map[string]string {
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		if t.Key != nil && t.Value != nil {
			m[*t.Key] = *t.Value
		}
	}
	return m
}

func awsMachine(inst ec2Types.Instance) *Machine {
	id := aws.ToString(inst.InstanceId)
	tags := awsTagMap(inst.Tags)
	display := tags["display-name"]
	if display == "" {
		display = tags["Name"]
	}
	if display == "" {
		display = id
	}
	az := ""
	region := ""
	if inst.Placement != nil {
		az = aws.ToString(inst.Placement.AvailabilityZone)
		if len(az) > 1 {
			region = az[:len(az)-1]
		}
	}
	state := "Unknown"
	if inst.State != nil {
		switch inst.State.Name {
		case ec2Types.InstanceStateNameRunning:
			state = "Running"
		case ec2Types.InstanceStateNameStopped:
			state = "Stopped"
		case ec2Types.InstanceStateNamePending:
			state = "Starting"
		case ec2Types.InstanceStateNameStopping, ec2Types.InstanceStateNameShuttingDown:
			state = "Stopping"
		default:
			state = string(inst.State.Name)
		}
	}
	created := ""
	if inst.LaunchTime != nil && !inst.LaunchTime.IsZero() {
		created = inst.LaunchTime.UTC().Format(time.RFC3339)
	}
	return &Machine{
		Name:        id,
		Id:          id,
		DisplayName: display,
		CreatedTime: created,
		Region:      region,
		Zone:        az,
		Size:        string(inst.InstanceType),
		State:       state,
		Image:       aws.ToString(inst.ImageId),
		Os:          tags["os"],
		PublicIp:    aws.ToString(inst.PublicIpAddress),
		PrivateIp:   aws.ToString(inst.PrivateIpAddress),
		Tag:         formatCanonicalTags(tags),
	}
}

func (b *awsCloud) ListOrgMachines(ctx context.Context, org, project string) ([]*Machine, error) {
	filters := []ec2Types.Filter{
		{Name: aws.String("tag:" + orgTagKey), Values: []string{org}},
		{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
	}
	if project != "" {
		filters = append(filters, ec2Types.Filter{
			Name:   aws.String("tag:" + projectTagKey),
			Values: []string{project},
		})
	}
	return b.describeMatching(ctx, filters, false)
}

func (b *awsCloud) ListMeteredMachines(ctx context.Context) ([]*Machine, error) {
	filters := []ec2Types.Filter{
		{Name: aws.String("instance-state-name"), Values: []string{"running"}},
		{Name: aws.String("tag-key"), Values: []string{orgTagKey}},
	}
	return b.describeMatching(ctx, filters, true)
}

func (b *awsCloud) describeRegion(ctx context.Context, region string, filters []ec2Types.Filter, excludeK8s bool) ([]*Machine, error) {
	ec2Client, err := b.ec2ForRegion(region)
	if err != nil {
		return nil, fmt.Errorf("create AWS EC2 client for %s: %w", region, err)
	}
	var machines []*Machine
	var nextToken *string
	for {
		out, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			Filters:   filters,
			NextToken: nextToken,
		})
		if err != nil {
			return nil, fmt.Errorf("describe AWS instances in %s: %w", region, err)
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				if excludeK8s && isEKSWorkerInstance(inst) {
					continue
				}
				m := awsMachine(inst)
				if m.Region == "" {
					m.Region = region
				}
				machines = append(machines, m)
			}
		}
		if out.NextToken == nil || *out.NextToken == "" {
			break
		}
		nextToken = out.NextToken
	}
	return machines, nil
}

func (b *awsCloud) describeMatching(ctx context.Context, filters []ec2Types.Filter, excludeK8s bool) ([]*Machine, error) {
	regions := b.scanRegions(ctx)
	if len(regions) == 1 {
		return b.describeRegion(ctx, regions[0], filters, excludeK8s)
	}
	type regResult struct {
		region   string
		machines []*Machine
		err      error
	}
	results := make([]regResult, len(regions))
	sem := make(chan struct{}, awsMaxRegionConcurrency)
	var wg sync.WaitGroup
	for i, r := range regions {
		wg.Add(1)
		go func(idx int, reg string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ms, err := b.describeRegion(ctx, reg, filters, excludeK8s)
			results[idx] = regResult{region: reg, machines: ms, err: err}
		}(i, r)
	}
	wg.Wait()

	var (
		all       []*Machine
		seen      = make(map[string]bool)
		failed    []string
		succeeded int
	)
	for _, res := range results {
		if res.err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", res.region, res.err))
			continue
		}
		succeeded++
		for _, m := range res.machines {
			if m.Id != "" && seen[m.Id] {
				continue
			}
			if m.Id != "" {
				seen[m.Id] = true
			}
			all = append(all, m)
		}
	}
	if succeeded == 0 {
		return nil, fmt.Errorf("describe AWS instances failed across all regions: %s", strings.Join(failed, "; "))
	}
	if len(failed) > 0 {
		logs.Warning("AWS multi-region describe partial degradation: %s", strings.Join(failed, "; "))
	}
	return all, nil
}

func (b *awsCloud) getOrgMachineInRegion(ctx context.Context, region, org, id string) (*Machine, error) {
	ec2Client, err := b.ec2ForRegion(region)
	if err != nil {
		return nil, err
	}
	out, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{id},
	})
	if err != nil {
		if strings.Contains(err.Error(), "InvalidInstanceID.NotFound") {
			return nil, nil
		}
		return nil, err
	}
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			m := awsMachine(inst)
			if m.Region == "" {
				m.Region = region
			}
			if orgFromTag(m.Tag) != org {
				return nil, nil
			}
			return m, nil
		}
	}
	return nil, nil
}

func (b *awsCloud) GetOrgMachine(ctx context.Context, org, id string) (*Machine, error) {
	if !strings.HasPrefix(id, "i-") {
		return nil, nil
	}
	regions := b.scanRegions(ctx)
	if len(regions) == 0 {
		return nil, nil
	}
	// Fast path: check default region first.
	m, firstErr := b.getOrgMachineInRegion(ctx, regions[0], org, id)
	if m != nil {
		return m, nil
	}
	if len(regions) == 1 {
		return nil, firstErr
	}

	// Fan out across remaining enabled AWS regions so instances launched outside
	// the default region are always found.
	type lookupRes struct {
		m   *Machine
		err error
	}
	results := make([]lookupRes, len(regions)-1)
	sem := make(chan struct{}, awsMaxRegionConcurrency)
	var wg sync.WaitGroup
	for i, reg := range regions[1:] {
		wg.Add(1)
		go func(idx int, r string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			found, err := b.getOrgMachineInRegion(ctx, r, org, id)
			results[idx] = lookupRes{m: found, err: err}
		}(i, reg)
	}
	wg.Wait()

	lastErr := firstErr
	anyOK := firstErr == nil
	for _, res := range results {
		if res.m != nil {
			return res.m, nil
		}
		if res.err == nil {
			anyOK = true
		} else {
			lastErr = res.err
		}
	}
	if anyOK {
		return nil, nil
	}
	return nil, lastErr
}

// resolveDefaultAWSAMI finds the latest official Ubuntu 24.04 LTS AMI (or AWS
// Deep Learning Base OSS Nvidia Driver Ubuntu AMI for GPU instances) when a
// caller omits ImageID.
func resolveDefaultAWSAMI(ctx context.Context, client *ec2.Client, isGPU bool) (string, error) {
	owner := "099720109477" // Canonical
	pattern := "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*"
	if isGPU {
		owner = "898082745236" // AWS Deep Learning AMI
		pattern = "Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)*"
	}
	out, err := client.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Owners: []string{owner},
		Filters: []ec2Types.Filter{
			{Name: aws.String("name"), Values: []string{pattern}},
			{Name: aws.String("state"), Values: []string{"available"}},
			{Name: aws.String("architecture"), Values: []string{"x86_64"}},
		},
	})
	if err != nil {
		return "", fmt.Errorf("resolve default AWS AMI: %w", err)
	}
	if len(out.Images) == 0 {
		return "", fmt.Errorf("no default AWS AMI found matching %q", pattern)
	}
	sort.Slice(out.Images, func(i, j int) bool {
		return aws.ToString(out.Images[i].CreationDate) > aws.ToString(out.Images[j].CreationDate)
	})
	return aws.ToString(out.Images[0].ImageId), nil
}

func (b *awsCloud) LaunchOrgMachine(ctx context.Context, org, project string, spec *CreateMachineSpec) (*Machine, error) {
	ec2Client, err := b.ec2ForRegion(spec.Region)
	if err != nil {
		return nil, fmt.Errorf("create regional AWS EC2 client: %w", err)
	}
	instanceType := spec.InstanceType
	if instanceType == "" {
		instanceType = "t3.medium"
	}
	imageID := spec.ImageID
	if imageID == "" {
		imageID, err = resolveDefaultAWSAMI(ctx, ec2Client, isAWSGPUSlug(instanceType))
		if err != nil {
			return nil, err
		}
	}

	tagMap := sanitizeTags(org, project, spec)
	name := spec.DisplayName
	if name == "" {
		name = spec.Name
	}
	if name != "" {
		tagMap["Name"] = name
	}
	ec2Tags := make([]ec2Types.Tag, 0, len(tagMap))
	for k, v := range tagMap {
		ec2Tags = append(ec2Tags, ec2Types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}

	clone := *spec
	if clone.Tags == nil {
		clone.Tags = map[string]string{}
	}
	clone.Tags[orgTagKey] = org
	if project != "" {
		clone.Tags[projectTagKey] = project
	}

	input := &ec2.RunInstancesInput{
		ImageId:      aws.String(imageID),
		InstanceType: ec2Types.InstanceType(instanceType),
		MinCount:     aws.Int32(1),
		MaxCount:     aws.Int32(1),
		TagSpecifications: []ec2Types.TagSpecification{
			{
				ResourceType: ec2Types.ResourceTypeInstance,
				Tags:         ec2Tags,
			},
		},
	}
	if ud := buildBotUserData(&clone); ud != "" {
		input.UserData = aws.String(base64.StdEncoding.EncodeToString([]byte(ud)))
	}

	out, err := ec2Client.RunInstances(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("launch AWS EC2 instance: %w", err)
	}
	if len(out.Instances) == 0 {
		return nil, fmt.Errorf("AWS RunInstances returned no instances")
	}
	m := awsMachine(out.Instances[0])
	if m.Region == "" && spec.Region != "" {
		m.Region = spec.Region
	}
	return m, nil
}

func (b *awsCloud) DeleteOrgMachine(ctx context.Context, org, id string) error {
	m, err := b.GetOrgMachine(ctx, org, id)
	if err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("machine %q not found for this org", id)
	}
	ec2Client, err := b.ec2ForRegion(m.Region)
	if err != nil {
		return fmt.Errorf("create regional AWS EC2 client for %s: %w", m.Region, err)
	}
	if _, err := ec2Client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
		InstanceIds: []string{id},
	}); err != nil {
		return fmt.Errorf("terminate AWS instance %s in %s: %w", id, m.Region, err)
	}
	EmitCompute(org, ComputeDestroyed, m, 0)
	return nil
}
