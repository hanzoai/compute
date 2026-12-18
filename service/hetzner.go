// Copyright 2025 Hanzo Industries Inc. All Rights Reserved.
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
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

type MachineHetznerClient struct {
	Client *hcloud.Client
	region string
}

// Volumes is Hetzner's volume noun over the same hcloud client. Hetzner sells no
// managed Kubernetes, VPC or load balancer through this service, so it implements
// none of those capabilities and the factories say so without a list.
func (c MachineHetznerClient) Volumes() VolumeClientInterface {
	return &VolumeHetznerClient{Client: c.Client, region: c.region}
}

func newMachineHetznerClient(accessKeySecret string, accessKeyId string, region string, hc *http.Client) (MachineHetznerClient, error) {
	token := accessKeySecret
	if token == "" {
		token = accessKeyId
	}

	// Options in order: the carried transport, then the token only if we hold
	// one. Under a carrier the token is empty and egress attaches it.
	opts := []hcloud.ClientOption{}
	if hc != nil {
		opts = append(opts, hcloud.WithHTTPClient(hc))
	}
	if token != "" {
		opts = append(opts, hcloud.WithToken(token))
	}
	return MachineHetznerClient{Client: hcloud.NewClient(opts...), region: region}, nil
}

func getMachineFromHetznerServer(server *hcloud.Server) *Machine {
	machine := &Machine{
		Name:        strconv.FormatInt(server.ID, 10),
		Id:          strconv.FormatInt(server.ID, 10),
		DisplayName: server.Name,
		State:       "Unknown",
	}

	if server.Datacenter != nil {
		machine.Region = server.Datacenter.Name
	}

	if server.ServerType != nil {
		machine.Size = server.ServerType.Name
		machine.CpuSize = strconv.Itoa(int(server.ServerType.Cores))
		machine.MemSize = fmt.Sprintf("%.0f", server.ServerType.Memory)
	}

	if server.Image != nil {
		machine.Image = server.Image.Name
		if server.Image.OSFlavor != "" {
			machine.Os = fmt.Sprintf("%s %s", server.Image.OSFlavor, server.Image.OSVersion)
		} else {
			machine.Os = server.Image.Description
		}
	}

	if !server.PublicNet.IPv4.IP.IsUnspecified() {
		machine.PublicIp = server.PublicNet.IPv4.IP.String()
	}

	if len(server.PrivateNet) > 0 {
		machine.PrivateIp = server.PrivateNet[0].IP.String()
	}

	switch server.Status {
	case hcloud.ServerStatusRunning:
		machine.State = "Running"
	case hcloud.ServerStatusOff:
		machine.State = "Stopped"
	case hcloud.ServerStatusInitializing:
		machine.State = "Starting"
	case hcloud.ServerStatusStarting:
		machine.State = "Starting"
	case hcloud.ServerStatusStopping:
		machine.State = "Stopping"
	default:
		machine.State = string(server.Status)
	}

	for k, v := range server.Labels {
		machine.Tag += fmt.Sprintf("%s=%s,", k, v)
	}

	return machine
}

func (client MachineHetznerClient) GetMachines() ([]*Machine, error) {
	servers, err := client.Client.Server.All(context.TODO())
	if err != nil {
		return nil, err
	}

	var allMachines []*Machine
	for _, server := range servers {
		if client.region != "" && server.Datacenter != nil && server.Datacenter.Location != nil {
			if server.Datacenter.Location.Name != client.region {
				continue
			}
		}
		allMachines = append(allMachines, getMachineFromHetznerServer(server))
	}

	return allMachines, nil
}

func (client MachineHetznerClient) GetMachine(name string) (*Machine, error) {
	id, err := strconv.ParseInt(name, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid Hetzner server ID: %s", name)
	}

	server, _, err := client.Client.Server.GetByID(context.TODO(), id)
	if err != nil {
		return nil, err
	}
	if server == nil {
		return nil, fmt.Errorf("Hetzner server not found: %s", name)
	}

	return getMachineFromHetznerServer(server), nil
}

func (client MachineHetznerClient) UpdateMachineState(name string, state string) (bool, string, error) {
	id, err := strconv.ParseInt(name, 10, 64)
	if err != nil {
		return false, "", fmt.Errorf("invalid Hetzner server ID: %s", name)
	}

	server := &hcloud.Server{ID: id}

	switch state {
	case "Running":
		_, _, err = client.Client.Server.Poweron(context.TODO(), server)
		if err != nil {
			return false, "", err
		}
	case "Stopped":
		_, _, err = client.Client.Server.Shutdown(context.TODO(), server)
		if err != nil {
			return false, "", err
		}
	case "Rebooting":
		_, _, err = client.Client.Server.Reboot(context.TODO(), server)
		if err != nil {
			return false, "", err
		}
	default:
		return false, fmt.Sprintf("Unsupported state: %s", state), nil
	}

	return true, fmt.Sprintf("Hetzner server: [%s]'s state has been successfully updated to: [%s]", name, state), nil
}

func (client MachineHetznerClient) CreateMachine(spec *CreateMachineSpec) (*Machine, error) {
	if spec.ImageID == "" {
		return nil, fmt.Errorf("imageId is required for Hetzner server creation")
	}

	serverType := spec.InstanceType
	if serverType == "" {
		serverType = "cx22"
	}

	location := spec.Region
	if location == "" {
		location = client.region
	}
	if location == "" {
		location = "fsn1"
	}

	labels := map[string]string{
		"managed-by": "hanzo-visor",
	}
	if spec.OS != "" {
		labels["os"] = spec.OS
	}
	maps.Copy(labels, spec.Tags)

	opts := hcloud.ServerCreateOpts{
		Name:       spec.DisplayName,
		ServerType: &hcloud.ServerType{Name: serverType},
		Image:      &hcloud.Image{Name: spec.ImageID},
		Location:   &hcloud.Location{Name: location},
		Labels:     labels,
	}

	result, _, err := client.Client.Server.Create(context.TODO(), opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create Hetzner server: %w", err)
	}

	return getMachineFromHetznerServer(result.Server), nil
}

// Resell exposes Hetzner Cloud's cloud compute backend over the same hcloud
// client MachineHetznerClient already holds (carried through egress or direct).
func (c MachineHetznerClient) Cloud() Cloud {
	return &hetznerCloud{client: c}
}

type hetznerCloud struct {
	client MachineHetznerClient
}

func (b *hetznerCloud) Provider() string { return providerHetzner }

func (b *hetznerCloud) Reachable(ctx context.Context) error {
	if _, err := b.client.Client.Location.All(ctx); err != nil {
		return fmt.Errorf("configured Hetzner account unreachable: %w", err)
	}
	return nil
}

func (b *hetznerCloud) ListRegions(ctx context.Context) ([]RegionInfo, error) {
	locs, err := b.client.Client.Location.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list Hetzner locations: %w", err)
	}
	regions := make([]RegionInfo, 0, len(locs))
	for _, l := range locs {
		name := l.Description
		if name == "" {
			name = l.City
		}
		if name == "" {
			name = l.Name
		}
		regions = append(regions, RegionInfo{
			Slug:      l.Name,
			Name:      name,
			Available: true,
			Features:  []string{"virtio", "ipv6", "metadata"},
		})
	}
	sort.Slice(regions, func(i, j int) bool { return regions[i].Slug < regions[j].Slug })
	return regions, nil
}

// hetznerEURToUSD converts Hetzner's EUR net prices to USD before applying
// HanzoPrice markup so every SKU in /v1/sizes is consistently USD.
const hetznerEURToUSD = 1.10

func (b *hetznerCloud) ListSizes(ctx context.Context) ([]SizeInfo, error) {
	types, err := b.client.Client.ServerType.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list Hetzner server types: %w", err)
	}
	sizes := make([]SizeInfo, 0, len(types))
	for _, st := range types {
		if st.IsDeprecated() || len(st.Pricings) == 0 {
			continue
		}
		var regions []string
		var hourlyUSD, monthlyUSD float64
		for _, p := range st.Pricings {
			if p.Location != nil && p.Location.Name != "" {
				regions = append(regions, p.Location.Name)
			}
			if hourlyUSD == 0 && p.Hourly.Net != "" {
				if v, err := strconv.ParseFloat(p.Hourly.Net, 64); err == nil && v > 0 {
					hourlyUSD = v * hetznerEURToUSD
				}
			}
			if monthlyUSD == 0 && p.Monthly.Net != "" {
				if v, err := strconv.ParseFloat(p.Monthly.Net, 64); err == nil && v > 0 {
					monthlyUSD = v * hetznerEURToUSD
				}
			}
		}
		if hourlyUSD <= 0 {
			continue
		}
		if monthlyUSD <= 0 {
			monthlyUSD = hourlyUSD * hoursPerMonth
		}
		sort.Strings(regions)
		sizes = append(sizes, SizeInfo{
			Slug:         st.Name,
			Vcpus:        st.Cores,
			MemoryMB:     int(st.Memory * 1024),
			DiskGB:       st.Disk,
			Available:    len(regions) > 0,
			Regions:      regions,
			Currency:     "USD",
			PriceHourly:  HanzoPrice(hourlyUSD, false),
			PriceMonthly: HanzoPrice(monthlyUSD, false),
		})
	}
	return sizes, nil
}

func hetznerMachine(server *hcloud.Server) *Machine {
	m := getMachineFromHetznerServer(server)
	if !server.Created.IsZero() {
		m.CreatedTime = server.Created.UTC().Format(time.RFC3339)
	}
	if server.Datacenter != nil && server.Datacenter.Location != nil && server.Datacenter.Location.Name != "" {
		m.Region = server.Datacenter.Location.Name
		m.Zone = server.Datacenter.Name
	}
	// Canonical "key:value," tags so orgFromTag / projectFromTag / MachineKind work identically.
	m.Tag = formatCanonicalTags(server.Labels)
	return m
}

func (b *hetznerCloud) ListOrgMachines(ctx context.Context, org, project string) ([]*Machine, error) {
	selector := fmt.Sprintf("%s=%s", orgTagKey, org)
	if project != "" {
		selector += fmt.Sprintf(",%s=%s", projectTagKey, project)
	}
	servers, err := b.client.Client.Server.AllWithOpts(ctx, hcloud.ServerListOpts{
		ListOpts: hcloud.ListOpts{LabelSelector: selector},
	})
	if err != nil {
		return nil, fmt.Errorf("list Hetzner servers for org %q: %w", org, err)
	}
	machines := make([]*Machine, 0, len(servers))
	for _, s := range servers {
		machines = append(machines, hetznerMachine(s))
	}
	return machines, nil
}

func (b *hetznerCloud) ListMeteredMachines(ctx context.Context) ([]*Machine, error) {
	servers, err := b.client.Client.Server.AllWithOpts(ctx, hcloud.ServerListOpts{
		Status: []hcloud.ServerStatus{hcloud.ServerStatusRunning},
	})
	if err != nil {
		return nil, fmt.Errorf("list running Hetzner servers: %w", err)
	}
	var machines []*Machine
	for _, s := range servers {
		if s.Labels[orgTagKey] == "" {
			continue
		}
		machines = append(machines, hetznerMachine(s))
	}
	return machines, nil
}

func (b *hetznerCloud) GetOrgMachine(ctx context.Context, org, id string) (*Machine, error) {
	srvID, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return nil, nil
	}
	srv, _, err := b.client.Client.Server.GetByID(ctx, srvID)
	if err != nil {
		return nil, err
	}
	if srv == nil || srv.Labels[orgTagKey] != org {
		return nil, nil
	}
	return hetznerMachine(srv), nil
}

func (b *hetznerCloud) LaunchOrgMachine(ctx context.Context, org, project string, spec *CreateMachineSpec) (*Machine, error) {
	serverType := strings.TrimSpace(spec.InstanceType)
	if serverType == "" {
		serverType = "cx22"
	}
	location := strings.TrimSpace(spec.Region)
	if location == "" {
		location = b.client.region
	}
	if location == "" {
		location = "ash"
	}
	image := strings.TrimSpace(spec.ImageID)
	if image == "" {
		image = "ubuntu-24.04"
	}
	name := strings.TrimSpace(spec.DisplayName)
	if name == "" {
		name = strings.TrimSpace(spec.Name)
	}

	labels := sanitizeTags(org, project, spec)
	clone := *spec
	if clone.Tags == nil {
		clone.Tags = map[string]string{}
	}
	clone.Tags[orgTagKey] = org
	if project != "" {
		clone.Tags[projectTagKey] = project
	}

	opts := hcloud.ServerCreateOpts{
		Name:       name,
		ServerType: &hcloud.ServerType{Name: serverType},
		Image:      &hcloud.Image{Name: image},
		Location:   &hcloud.Location{Name: location},
		Labels:     labels,
		UserData:   buildBotUserData(&clone),
	}
	res, _, err := b.client.Client.Server.Create(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("create Hetzner server: %w", err)
	}
	return hetznerMachine(res.Server), nil
}

func (b *hetznerCloud) DeleteOrgMachine(ctx context.Context, org, id string) error {
	m, err := b.GetOrgMachine(ctx, org, id)
	if err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("machine %q not found for this org", id)
	}
	srvID, _ := strconv.ParseInt(id, 10, 64)
	if _, _, err := b.client.Client.Server.DeleteWithResult(ctx, &hcloud.Server{ID: srvID}); err != nil {
		return fmt.Errorf("delete Hetzner server %s: %w", id, err)
	}
	EmitCompute(org, ComputeDestroyed, m, 0)
	return nil
}
