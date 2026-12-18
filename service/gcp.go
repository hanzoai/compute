// Copyright 2024 Hanzo Industries Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" basis,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	computeBaseURL = "https://compute.googleapis.com/compute/v1"
	computeScope   = "https://www.googleapis.com/auth/compute"
)

type MachineGcpClient struct {
	httpClient *http.Client
	projectID  string
	zone       string
	baseURL    string
}

func (client MachineGcpClient) apiBase() string {
	if client.baseURL != "" {
		return strings.TrimRight(client.baseURL, "/")
	}
	return computeBaseURL
}

// computeInstance is the subset of the compute REST instance resource this
// adapter maps. JSON over HTTP — no SDK, no gRPC.
type computeInstance struct {
	Name               string                `json:"name"`
	Id                 string                `json:"id"`
	CreationTimestamp  string                `json:"creationTimestamp"`
	LastStartTimestamp string                `json:"lastStartTimestamp"`
	Zone               string                `json:"zone"`
	MachineType        string                `json:"machineType"`
	Status             string                `json:"status"`
	SourceMachineImage string                `json:"sourceMachineImage"`
	CpuPlatform        string                `json:"cpuPlatform"`
	Labels             map[string]string     `json:"labels"`
	Disks              []computeDisk         `json:"disks"`
	NetworkInterfaces  []computeNetworkIface `json:"networkInterfaces"`
}

type computeDisk struct {
	GuestOsFeatures []computeGuestOsFeature `json:"guestOsFeatures"`
}

type computeGuestOsFeature struct {
	Type string `json:"type"`
}

type computeNetworkIface struct {
	NetworkIP     string                `json:"networkIP"`
	AccessConfigs []computeAccessConfig `json:"accessConfigs"`
}

type computeAccessConfig struct {
	NatIP string `json:"natIP"`
}

type computeInstanceList struct {
	Items []computeInstance `json:"items"`
}

// gcpTokenSource returns an OAuth2 token source over pure HTTP:
// a service-account JSON key (starts with "{"), a pre-minted OAuth2 bearer
// access token, or Application Default Credentials when secret is empty.
// No gRPC is involved.
func gcpTokenSource(ctx context.Context, secret string) (oauth2.TokenSource, error) {
	s := strings.TrimSpace(secret)
	if s == "" {
		return google.DefaultTokenSource(ctx, computeScope)
	}
	if strings.HasPrefix(s, "{") {
		cfg, err := google.JWTConfigFromJSON([]byte(s), computeScope)
		if err != nil {
			return nil, err
		}
		return cfg.TokenSource(ctx), nil
	}
	return oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: s,
		TokenType:   "Bearer",
	}), nil
}

func newMachineGcpClient(projectID string, secret string, zone string, hc *http.Client) (MachineGcpClient, error) {
	if zone == "" {
		zone = "us-central1-a"
	}
	if hc == nil {
		hc = directHTTP()
	}
	projectID = strings.TrimSpace(projectID)
	s := strings.TrimSpace(secret)
	if projectID == "" && strings.HasPrefix(s, "{") {
		var sa struct {
			ProjectID string `json:"project_id"`
		}
		if err := json.Unmarshal([]byte(s), &sa); err == nil {
			projectID = strings.TrimSpace(sa.ProjectID)
		}
	}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, hc)
	ts, err := gcpTokenSource(ctx, s)
	if err != nil {
		return MachineGcpClient{}, err
	}
	oc := oauth2.NewClient(ctx, ts)
	oc.Timeout = providerTimeout
	return MachineGcpClient{httpClient: oc, projectID: projectID, zone: zone}, nil
}

// do issues an authenticated JSON request (optional body) and decodes a 2xx
// body into out (out may be nil). A non-2xx response is a hard error with a
// bounded body.
func (client MachineGcpClient) do(ctx context.Context, method string, endpoint string, out any) error {
	return client.doJSON(ctx, method, endpoint, nil, out)
}

func (client MachineGcpClient) doJSON(ctx context.Context, method string, endpoint string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("compute API %s %s: %s", method, resp.Status, string(raw))
	}

	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (client MachineGcpClient) instancesURL() string {
	return client.instancesURLForZone(client.zone)
}

func (client MachineGcpClient) instancesURLForZone(zone string) string {
	if zone == "" {
		zone = client.zone
	}
	if zone == "" {
		zone = "us-central1-a"
	}
	return fmt.Sprintf("%s/projects/%s/zones/%s/instances", client.apiBase(), url.PathEscape(client.projectID), url.PathEscape(zone))
}

func getMachineFromComputeInstance(instance *computeInstance) *Machine {
	machine := &Machine{
		Name:        instance.Name,
		Id:          instance.Id,
		CreatedTime: getLocalTimestamp(instance.CreationTimestamp),
		UpdatedTime: getLocalTimestamp(instance.LastStartTimestamp),
		DisplayName: instance.Name,
		Zone:        instance.Zone,
		Type:        instance.MachineType,
		State:       instance.Status,
		Image:       instance.SourceMachineImage,
		CpuSize:     instance.CpuPlatform,
	}

	if len(instance.Disks) > 0 && len(instance.Disks[0].GuestOsFeatures) > 0 {
		machine.Os = instance.Disks[0].GuestOsFeatures[0].Type
	}

	for key, value := range instance.Labels {
		machine.Tag += fmt.Sprintf("%s=%s,", key, value)
	}

	if len(instance.NetworkInterfaces) > 0 {
		if len(instance.NetworkInterfaces[0].AccessConfigs) > 0 {
			machine.PublicIp = instance.NetworkInterfaces[0].AccessConfigs[0].NatIP
		}
		machine.PrivateIp = instance.NetworkInterfaces[0].NetworkIP
	}

	return machine
}

func (client MachineGcpClient) GetMachines() ([]*Machine, error) {
	ctx := context.Background()
	endpoint := fmt.Sprintf("%s?maxResults=100", client.instancesURL())

	var list computeInstanceList
	if err := client.do(ctx, http.MethodGet, endpoint, &list); err != nil {
		return nil, err
	}

	machines := []*Machine{}
	for i := range list.Items {
		machines = append(machines, getMachineFromComputeInstance(&list.Items[i]))
	}

	return machines, nil
}

func (client MachineGcpClient) GetMachine(name string) (*Machine, error) {
	ctx := context.Background()
	endpoint := fmt.Sprintf("%s/%s", client.instancesURL(), url.PathEscape(name))

	var instance computeInstance
	if err := client.do(ctx, http.MethodGet, endpoint, &instance); err != nil {
		return nil, err
	}

	return getMachineFromComputeInstance(&instance), nil
}

func (client MachineGcpClient) UpdateMachineState(name string, state string) (bool, string, error) {
	machine, err := client.GetMachine(name)
	if err != nil {
		return false, "", err
	}

	if machine == nil {
		return false, fmt.Sprintf("Instance: [%s] is not found", name), nil
	}

	var action string
	switch state {
	case "Running":
		action = "start"
	case "Stopped":
		action = "stop"
	default:
		return false, fmt.Sprintf("Unsupported state: %s", state), nil
	}

	ctx := context.Background()
	endpoint := fmt.Sprintf("%s/%s/%s", client.instancesURL(), url.PathEscape(name), action)
	if err := client.do(ctx, http.MethodPost, endpoint, nil); err != nil {
		return false, "", err
	}

	return true, fmt.Sprintf("Instance: [%s]'s state has been successfully updated to: [%s]", name, state), nil
}

func gcpResolveZone(specRegion, defaultZone string) string {
	r := strings.TrimSpace(specRegion)
	if r != "" {
		// Regions have two dashes (e.g. "us-central1"), zones have three ("us-central1-a").
		if strings.Count(r, "-") == 1 {
			return r + "-a"
		}
		return r
	}
	if defaultZone != "" {
		return defaultZone
	}
	return "us-central1-a"
}

func gcpSanitizeLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 63; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func gcpInstanceName(spec *CreateMachineSpec) string {
	raw := strings.TrimSpace(spec.Name)
	if raw == "" {
		raw = strings.TrimSpace(spec.DisplayName)
	}
	if raw == "" {
		raw = "hanzo-vm"
	}
	name := strings.ToLower(raw)
	var b strings.Builder
	for i := 0; i < len(name) && b.Len() < 62; i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" || res[0] < 'a' || res[0] > 'z' {
		res = "h-" + res
	}
	return res
}

func (client MachineGcpClient) CreateMachine(spec *CreateMachineSpec) (*Machine, error) {
	return client.createMachineCtx(context.Background(), spec)
}

func (client MachineGcpClient) createMachineCtx(ctx context.Context, spec *CreateMachineSpec) (*Machine, error) {
	if spec == nil {
		return nil, fmt.Errorf("spec is required")
	}
	zone := gcpResolveZone(spec.Region, client.zone)
	machineType := strings.TrimSpace(spec.InstanceType)
	if machineType == "" {
		machineType = "e2-standard-2"
	}
	sourceImage := strings.TrimSpace(spec.ImageID)
	if sourceImage == "" {
		sourceImage = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64"
	}
	name := gcpInstanceName(spec)

	labels := map[string]string{
		"managed-by": "hanzo-visor",
	}
	for k, v := range spec.Tags {
		if strings.HasPrefix(k, "env:") {
			continue
		}
		lk := gcpSanitizeLabel(k)
		lv := gcpSanitizeLabel(v)
		if lk != "" {
			labels[lk] = lv
		}
	}

	payload := map[string]any{
		"name":        name,
		"machineType": fmt.Sprintf("zones/%s/machineTypes/%s", zone, machineType),
		"disks": []map[string]any{
			{
				"boot":       true,
				"autoDelete": true,
				"initializeParams": map[string]any{
					"sourceImage": sourceImage,
				},
			},
		},
		"networkInterfaces": []map[string]any{
			{
				"network": "global/networks/default",
				"accessConfigs": []map[string]any{
					{
						"name": "External NAT",
						"type": "ONE_TO_ONE_NAT",
					},
				},
			},
		},
		"labels": labels,
	}

	// GPU-backed GCE families (a2/a3/g2) require TERMINATE host maintenance.
	if isGCPGPUSlug(machineType) {
		payload["scheduling"] = map[string]any{
			"onHostMaintenance": "TERMINATE",
			"automaticRestart":  true,
		}
	}

	if ud := buildBotUserData(spec); ud != "" {
		payload["metadata"] = map[string]any{
			"items": []map[string]string{
				{"key": "startup-script", "value": ud},
			},
		}
	}

	endpoint := client.instancesURLForZone(zone)
	var op struct {
		TargetId string `json:"targetId"`
	}
	if err := client.doJSON(ctx, http.MethodPost, endpoint, payload, &op); err != nil {
		return nil, fmt.Errorf("create GCP instance %s: %w", name, err)
	}

	region := zone
	if idx := strings.LastIndex(zone, "-"); idx > 0 {
		region = zone[:idx]
	}
	return &Machine{
		Name:        name,
		Id:          name,
		DisplayName: spec.DisplayName,
		Region:      region,
		Zone:        zone,
		Size:        machineType,
		Type:        machineType,
		State:       "Starting",
		Image:       sourceImage,
		Tag:         formatCanonicalTags(labels),
	}, nil
}

func (client MachineGcpClient) DeleteMachine(ctx context.Context, zone, name string) error {
	endpoint := fmt.Sprintf("%s/%s", client.instancesURLForZone(zone), url.PathEscape(name))
	return client.do(ctx, http.MethodDelete, endpoint, nil)
}

// Resell exposes Google Cloud's cloud compute backend over the same OAuth2
// HTTP client MachineGcpClient already holds.
func (c MachineGcpClient) Cloud() Cloud {
	return &gcpCloud{client: c}
}

type gcpCloud struct {
	client MachineGcpClient
}

func (b *gcpCloud) Provider() string { return providerGCP }

type gcpSKU struct {
	slug       string
	vcpus      int
	memoryMB   int
	diskGB     int
	hourlyList float64 // GCP on-demand list price (USD/hr); never surfaced directly
	gpu        *GPUSpec
	gpuRegions []string
}

var gcpCatalog = []gcpSKU{
	// General-purpose & compute-optimized CPU
	{slug: "e2-standard-2", vcpus: 2, memoryMB: 8192, diskGB: 50, hourlyList: 0.067011},
	{slug: "e2-standard-4", vcpus: 4, memoryMB: 16384, diskGB: 80, hourlyList: 0.134022},
	{slug: "e2-standard-8", vcpus: 8, memoryMB: 32768, diskGB: 160, hourlyList: 0.268044},
	{slug: "n2-standard-4", vcpus: 4, memoryMB: 16384, diskGB: 100, hourlyList: 0.194236},
	{slug: "n2-standard-8", vcpus: 8, memoryMB: 32768, diskGB: 160, hourlyList: 0.388472},
	{slug: "n2-standard-16", vcpus: 16, memoryMB: 65536, diskGB: 320, hourlyList: 0.776944},
	{slug: "c3-standard-4", vcpus: 4, memoryMB: 16384, diskGB: 100, hourlyList: 0.208808},
	{slug: "c3-standard-8", vcpus: 8, memoryMB: 32768, diskGB: 160, hourlyList: 0.417616},
	{slug: "c3-standard-22", vcpus: 22, memoryMB: 88064, diskGB: 320, hourlyList: 1.148444},

	// NVIDIA L4 (G2)
	{slug: "g2-standard-4", vcpus: 4, memoryMB: 16384, diskGB: 200, hourlyList: 0.7068, gpu: &GPUSpec{Count: 1, Model: "L4", Vram: 24, VramUnit: "GiB"}},
	{slug: "g2-standard-48", vcpus: 48, memoryMB: 196608, diskGB: 1000, hourlyList: 4.5572, gpu: &GPUSpec{Count: 4, Model: "L4", Vram: 96, VramUnit: "GiB"}},

	// NVIDIA A100 40GB / 80GB (A2)
	{slug: "a2-highgpu-1g", vcpus: 12, memoryMB: 87040, diskGB: 500, hourlyList: 3.673382, gpu: &GPUSpec{Count: 1, Model: "A100-40GB", Vram: 40, VramUnit: "GiB"}, gpuRegions: []string{"us-central1", "us-east1", "us-west1", "europe-west4", "asia-southeast1"}},
	{slug: "a2-highgpu-8g", vcpus: 96, memoryMB: 696320, diskGB: 3000, hourlyList: 29.387056, gpu: &GPUSpec{Count: 8, Model: "A100-40GB", Vram: 320, VramUnit: "GiB"}, gpuRegions: []string{"us-central1", "us-east1", "us-west1", "europe-west4"}},
	{slug: "a2-ultragpu-1g", vcpus: 12, memoryMB: 174080, diskGB: 500, hourlyList: 5.0686, gpu: &GPUSpec{Count: 1, Model: "A100-80GB", Vram: 80, VramUnit: "GiB"}, gpuRegions: []string{"us-central1", "us-east4", "europe-west4"}},
	{slug: "a2-ultragpu-8g", vcpus: 96, memoryMB: 1392640, diskGB: 3000, hourlyList: 40.5488, gpu: &GPUSpec{Count: 8, Model: "A100-80GB", Vram: 640, VramUnit: "GiB"}, gpuRegions: []string{"us-central1", "us-east4", "europe-west4"}},

	// NVIDIA H100 80GB & H200 141GB (A3)
	{slug: "a3-highgpu-8g", vcpus: 208, memoryMB: 1914880, diskGB: 6000, hourlyList: 88.49, gpu: &GPUSpec{Count: 8, Model: "H100", Vram: 640, VramUnit: "GiB"}, gpuRegions: []string{"us-central1", "us-west1", "us-east4", "europe-west4"}},
	{slug: "a3-ultragpu-8g", vcpus: 224, memoryMB: 3022848, diskGB: 6000, hourlyList: 109.90, gpu: &GPUSpec{Count: 8, Model: "H200", Vram: 1128, VramUnit: "GiB"}, gpuRegions: []string{"us-central1", "us-east4", "europe-west4"}},
}

func isGCPGPUSlug(slug string) bool {
	s := strings.ToLower(slug)
	return strings.HasPrefix(s, "g2-") || strings.HasPrefix(s, "a2-") || strings.HasPrefix(s, "a3-")
}

type gcpRegionList struct {
	Items []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Status      string `json:"status"`
	} `json:"items"`
}

func (b *gcpCloud) Reachable(ctx context.Context) error {
	endpoint := fmt.Sprintf("%s/projects/%s/regions?maxResults=1", b.client.apiBase(), url.PathEscape(b.client.projectID))
	var out gcpRegionList
	if err := b.client.do(ctx, http.MethodGet, endpoint, &out); err != nil {
		return fmt.Errorf("configured GCP account unreachable: %w", err)
	}
	return nil
}

func (b *gcpCloud) fetchRegionSlugs(ctx context.Context) ([]RegionInfo, error) {
	endpoint := fmt.Sprintf("%s/projects/%s/regions", b.client.apiBase(), url.PathEscape(b.client.projectID))
	var out gcpRegionList
	if err := b.client.do(ctx, http.MethodGet, endpoint, &out); err != nil {
		return nil, fmt.Errorf("list GCP regions: %w", err)
	}
	allSizeSlugs := make([]string, 0, len(gcpCatalog))
	for _, sku := range gcpCatalog {
		allSizeSlugs = append(allSizeSlugs, sku.slug)
	}
	regions := make([]RegionInfo, 0, len(out.Items))
	for _, r := range out.Items {
		name := r.Description
		if name == "" {
			name = r.Name
		}
		regions = append(regions, RegionInfo{
			Slug:      r.Name,
			Name:      name,
			Available: r.Status == "" || strings.EqualFold(r.Status, "UP"),
			Features:  []string{"virtio", "ipv6", "metadata"},
			Sizes:     allSizeSlugs,
		})
	}
	sort.Slice(regions, func(i, j int) bool { return regions[i].Slug < regions[j].Slug })
	return regions, nil
}

func (b *gcpCloud) ListRegions(ctx context.Context) ([]RegionInfo, error) {
	return b.fetchRegionSlugs(ctx)
}

func (b *gcpCloud) ListSizes(ctx context.Context) ([]SizeInfo, error) {
	regionInfos, err := b.fetchRegionSlugs(ctx)
	if err != nil {
		return nil, err
	}
	availSlugs := make([]string, 0, len(regionInfos))
	availSet := make(map[string]bool, len(regionInfos))
	for _, r := range regionInfos {
		if r.Available {
			availSlugs = append(availSlugs, r.Slug)
			availSet[r.Slug] = true
		}
	}

	sizes := make([]SizeInfo, 0, len(gcpCatalog))
	for _, sku := range gcpCatalog {
		isGPU := sku.gpu != nil
		var regions []string
		if len(sku.gpuRegions) > 0 {
			for _, r := range sku.gpuRegions {
				if availSet[r] {
					regions = append(regions, r)
				}
			}
			if len(regions) == 0 {
				regions = append(regions, availSlugs...)
			}
		} else {
			regions = append(regions, availSlugs...)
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

type gcpAggregatedInstances struct {
	Items map[string]struct {
		Instances []computeInstance `json:"instances"`
	} `json:"items"`
}

func gcpShortSegment(urlOrName string) string {
	if idx := strings.LastIndex(urlOrName, "/"); idx >= 0 {
		return urlOrName[idx+1:]
	}
	return urlOrName
}

func isGKEWorkerInstance(inst *computeInstance) bool {
	if _, ok := inst.Labels["goog-gke-node"]; ok {
		return true
	}
	if _, ok := inst.Labels["goog-k8s-cluster-name"]; ok {
		return true
	}
	return false
}

func gcpMachine(inst *computeInstance) *Machine {
	zone := gcpShortSegment(inst.Zone)
	region := zone
	if idx := strings.LastIndex(zone, "-"); idx > 0 {
		region = zone[:idx]
	}
	mtype := gcpShortSegment(inst.MachineType)
	state := inst.Status
	switch strings.ToUpper(inst.Status) {
	case "RUNNING":
		state = "Running"
	case "TERMINATED", "STOPPED", "SUSPENDED":
		state = "Stopped"
	case "PROVISIONING", "STAGING":
		state = "Starting"
	case "STOPPING", "SUSPENDING":
		state = "Stopping"
	}
	m := &Machine{
		Name:        inst.Name,
		Id:          inst.Name,
		CreatedTime: getLocalTimestamp(inst.CreationTimestamp),
		UpdatedTime: getLocalTimestamp(inst.LastStartTimestamp),
		DisplayName: inst.Name,
		Region:      region,
		Zone:        zone,
		Size:        mtype,
		Type:        mtype,
		State:       state,
		Image:       inst.SourceMachineImage,
		CpuSize:     inst.CpuPlatform,
		Tag:         formatCanonicalTags(inst.Labels),
	}
	if len(inst.NetworkInterfaces) > 0 {
		if len(inst.NetworkInterfaces[0].AccessConfigs) > 0 {
			m.PublicIp = inst.NetworkInterfaces[0].AccessConfigs[0].NatIP
		}
		m.PrivateIp = inst.NetworkInterfaces[0].NetworkIP
	}
	return m
}

func (b *gcpCloud) aggregatedInstances(ctx context.Context, filter string) ([]computeInstance, error) {
	endpoint := fmt.Sprintf("%s/projects/%s/aggregated/instances", b.client.apiBase(), url.PathEscape(b.client.projectID))
	if filter != "" {
		endpoint += "?filter=" + url.QueryEscape(filter)
	}
	var agg gcpAggregatedInstances
	if err := b.client.do(ctx, http.MethodGet, endpoint, &agg); err != nil {
		return nil, fmt.Errorf("list GCP instances: %w", err)
	}
	var out []computeInstance
	for _, scope := range agg.Items {
		out = append(out, scope.Instances...)
	}
	return out, nil
}

func (b *gcpCloud) ListOrgMachines(ctx context.Context, org, project string) ([]*Machine, error) {
	wantOrg := gcpSanitizeLabel(org)
	filter := fmt.Sprintf("labels.%s=%s", orgTagKey, wantOrg)
	if project != "" {
		filter += fmt.Sprintf(" AND labels.%s=%s", projectTagKey, gcpSanitizeLabel(project))
	}
	items, err := b.aggregatedInstances(ctx, filter)
	if err != nil {
		return nil, err
	}
	var machines []*Machine
	for i := range items {
		m := gcpMachine(&items[i])
		if orgFromTag(m.Tag) != wantOrg {
			continue
		}
		if project != "" && projectFromTag(m.Tag) != gcpSanitizeLabel(project) {
			continue
		}
		machines = append(machines, m)
	}
	return machines, nil
}

func (b *gcpCloud) ListMeteredMachines(ctx context.Context) ([]*Machine, error) {
	items, err := b.aggregatedInstances(ctx, "status=RUNNING")
	if err != nil {
		return nil, err
	}
	var machines []*Machine
	for i := range items {
		if isGKEWorkerInstance(&items[i]) {
			continue
		}
		if items[i].Labels[orgTagKey] == "" {
			continue
		}
		machines = append(machines, gcpMachine(&items[i]))
	}
	return machines, nil
}

func (b *gcpCloud) GetOrgMachine(ctx context.Context, org, id string) (*Machine, error) {
	items, err := b.aggregatedInstances(ctx, fmt.Sprintf("name=%s", id))
	if err != nil {
		return nil, err
	}
	wantOrg := gcpSanitizeLabel(org)
	for i := range items {
		if items[i].Name != id {
			continue
		}
		m := gcpMachine(&items[i])
		if orgFromTag(m.Tag) != wantOrg {
			return nil, nil
		}
		return m, nil
	}
	return nil, nil
}

func (b *gcpCloud) LaunchOrgMachine(ctx context.Context, org, project string, spec *CreateMachineSpec) (*Machine, error) {
	clone := *spec
	clone.Tags = sanitizeTags(org, project, spec)
	// Carry env: tags through to buildBotUserData without putting them in labels.
	for k, v := range spec.Tags {
		if strings.HasPrefix(k, "env:") {
			clone.Tags[k] = v
		}
	}
	return b.client.createMachineCtx(ctx, &clone)
}

func (b *gcpCloud) DeleteOrgMachine(ctx context.Context, org, id string) error {
	m, err := b.GetOrgMachine(ctx, org, id)
	if err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("machine %q not found for this org", id)
	}
	if err := b.client.DeleteMachine(ctx, m.Zone, id); err != nil {
		return fmt.Errorf("delete GCP instance %s: %w", id, err)
	}
	EmitCompute(org, ComputeDestroyed, m, 0)
	return nil
}
