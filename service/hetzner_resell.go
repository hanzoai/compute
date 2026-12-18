// Copyright 2026 Hanzo Industries Inc. All Rights Reserved.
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

// hetzner_resell.go implements native Hetzner Cloud compute resale over
// MachineHetznerClient (which is already carrier-compatible through egress).
package service

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

// Resell exposes Hetzner Cloud's native resell backend over the same hcloud
// client MachineHetznerClient already holds (carried through egress or direct).
func (c MachineHetznerClient) Resell() ResellBackend {
	return &hetznerResellBackend{client: c}
}

type hetznerResellBackend struct {
	client MachineHetznerClient
}

func (b *hetznerResellBackend) Provider() string { return providerHetzner }

func (b *hetznerResellBackend) Reachable(ctx context.Context) error {
	if _, err := b.client.Client.Location.All(ctx); err != nil {
		return fmt.Errorf("configured Hetzner account unreachable: %w", err)
	}
	return nil
}

func (b *hetznerResellBackend) ListRegions(ctx context.Context) ([]RegionInfo, error) {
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

func (b *hetznerResellBackend) ListSizes(ctx context.Context) ([]SizeInfo, error) {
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

func hetznerResellMachine(server *hcloud.Server) *Machine {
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

func (b *hetznerResellBackend) ListOrgMachines(ctx context.Context, org, project string) ([]*Machine, error) {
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
		machines = append(machines, hetznerResellMachine(s))
	}
	return machines, nil
}

func (b *hetznerResellBackend) ListMeteredMachines(ctx context.Context) ([]*Machine, error) {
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
		machines = append(machines, hetznerResellMachine(s))
	}
	return machines, nil
}

func (b *hetznerResellBackend) GetOrgMachine(ctx context.Context, org, id string) (*Machine, error) {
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
	return hetznerResellMachine(srv), nil
}

func (b *hetznerResellBackend) LaunchOrgMachine(ctx context.Context, org, project string, spec *CreateMachineSpec) (*Machine, error) {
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

	labels := sanitizeResellTags(org, project, spec)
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
	return hetznerResellMachine(res.Server), nil
}

func (b *hetznerResellBackend) DeleteOrgMachine(ctx context.Context, org, id string) error {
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
