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

package service

import (
	"context"
	"fmt"
	"strconv"

	"github.com/digitalocean/godo"
)

// Resell exposes DigitalOcean's native resell backend over the same godo client
// MachineDigitalOceanClient already holds (carried through egress or direct).
func (c MachineDigitalOceanClient) Resell() ResellBackend {
	return &doResellBackend{client: c}
}

type doResellBackend struct {
	client MachineDigitalOceanClient
}

func (b *doResellBackend) Provider() string { return providerDigitalOcean }

func (b *doResellBackend) Reachable(ctx context.Context) error {
	if _, _, err := b.client.Client.Account.Get(ctx); err != nil {
		return fmt.Errorf("configured DigitalOcean account unreachable: %w", err)
	}
	return nil
}

func (b *doResellBackend) ListRegions(ctx context.Context) ([]RegionInfo, error) {
	var regions []RegionInfo
	opt := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		list, resp, err := b.client.Client.Regions.List(ctx, opt)
		if err != nil {
			return nil, fmt.Errorf("list DigitalOcean regions: %w", err)
		}
		for _, r := range list {
			regions = append(regions, RegionInfo{
				Slug:      r.Slug,
				Name:      r.Name,
				Available: r.Available,
				Features:  r.Features,
				Sizes:     r.Sizes,
			})
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opt.Page++
	}
	return regions, nil
}

func (b *doResellBackend) ListSizes(ctx context.Context) ([]SizeInfo, error) {
	var sizes []SizeInfo
	opt := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		list, resp, err := b.client.Client.Sizes.List(ctx, opt)
		if err != nil {
			return nil, fmt.Errorf("list DigitalOcean sizes: %w", err)
		}
		for _, s := range list {
			sizes = append(sizes, sizeInfoFromDO(s))
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opt.Page++
	}
	return sizes, nil
}

func (b *doResellBackend) ListOrgMachines(ctx context.Context, org, project string) ([]*Machine, error) {
	want := ""
	if project != "" {
		want = projectTag(project)
	}
	var machines []*Machine
	opt := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		droplets, resp, err := b.client.Client.Droplets.ListByTag(ctx, orgTag(org), opt)
		if err != nil {
			return nil, fmt.Errorf("list droplets for org %q: %w", org, err)
		}
		for _, d := range droplets {
			if want != "" && !dropletHasTag(d, want) {
				continue
			}
			machines = append(machines, getMachineFromDroplet(d))
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opt.Page++
	}
	return machines, nil
}

func (b *doResellBackend) ListMeteredMachines(ctx context.Context) ([]*Machine, error) {
	var machines []*Machine
	opt := &godo.ListOptions{Page: 1, PerPage: 200}
	for {
		droplets, resp, err := b.client.Client.Droplets.List(ctx, opt)
		if err != nil {
			return nil, fmt.Errorf("list platform droplets: %w", err)
		}
		for _, d := range droplets {
			if !billableDroplet(d) {
				continue
			}
			machines = append(machines, getMachineFromDroplet(d))
		}
		if resp == nil || resp.Links == nil || resp.Links.IsLastPage() {
			break
		}
		opt.Page++
	}
	return machines, nil
}

func (b *doResellBackend) GetOrgMachine(ctx context.Context, org, id string) (*Machine, error) {
	dropletID, err := strconv.Atoi(id)
	if err != nil {
		return nil, nil
	}
	d, resp, err := b.client.Client.Droplets.Get(ctx, dropletID)
	if err != nil {
		if resp != nil && resp.StatusCode == 404 {
			return nil, nil
		}
		return nil, err
	}
	if d == nil || !dropletHasOrgTag(d, org) {
		return nil, nil
	}
	return getMachineFromDroplet(*d), nil
}

func (b *doResellBackend) LaunchOrgMachine(_ context.Context, org, project string, spec *CreateMachineSpec) (*Machine, error) {
	clone := *spec
	clone.Tags = make(map[string]string, len(spec.Tags)+2)
	for k, v := range spec.Tags {
		clone.Tags[k] = v
	}
	clone.Tags[orgTagKey] = org
	if project != "" {
		clone.Tags[projectTagKey] = project
	}
	return b.client.CreateMachine(&clone)
}

func (b *doResellBackend) DeleteOrgMachine(ctx context.Context, org, id string) error {
	m, err := b.GetOrgMachine(ctx, org, id)
	if err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("machine %q not found for this org", id)
	}
	dropletID, _ := strconv.Atoi(id)
	if _, err := b.client.Client.Droplets.Delete(ctx, dropletID); err != nil {
		return fmt.Errorf("delete droplet %s: %w", id, err)
	}
	EmitCompute(org, ComputeDestroyed, m, 0)
	return nil
}
