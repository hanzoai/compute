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

// resell.go defines the multi-cloud native resell capability (ResellBackend /
// ResellCapable) across DigitalOcean, AWS, Google Cloud, and Hetzner.
//
// Same architectural rule as KubernetesCapable (kubernetes.go): a cloud joins
// the resell surface by implementing ResellCapable on the provider client
// NewMachineClient already builds — never by adding a second registry of cloud
// names. Wholesale costs and upstream vendor identities never leak onto the
// public SizeInfo wire payload; HanzoPrice (pricing.go) remains the single
// markup source of truth across every cloud.
package service

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hanzoai/compute/logs"
)

const (
	providerAWS     = "AWS"
	providerGCP     = "Google Cloud"
	providerHetzner = "Hetzner"
)

// ResellBackend is the native multi-cloud resell interface implemented by
// platform cloud providers (DigitalOcean, AWS, Google Cloud, Hetzner).
//
// Every implementation enforces the same invariants:
//   - Per-org tenant isolation via authoritative hanzo-org tag/label.
//   - Resale pricing exclusively via HanzoPrice (pricing.go).
//   - Managed Kubernetes worker nodes excluded from ListMeteredMachines so
//     node-pool metering never double-bills a worker VM.
//   - Canonical "key:value," Machine.Tag encoding so orgFromTag, projectFromTag,
//     MachineApp, MachineKind, and meterMachines operate identically across clouds.
type ResellBackend interface {
	Provider() string
	Reachable(ctx context.Context) error
	ListRegions(ctx context.Context) ([]RegionInfo, error)
	ListSizes(ctx context.Context) ([]SizeInfo, error)
	ListOrgMachines(ctx context.Context, org, project string) ([]*Machine, error)
	ListMeteredMachines(ctx context.Context) ([]*Machine, error)
	GetOrgMachine(ctx context.Context, org, id string) (*Machine, error)
	LaunchOrgMachine(ctx context.Context, org, project string, spec *CreateMachineSpec) (*Machine, error)
	DeleteOrgMachine(ctx context.Context, org, id string) error
}

// ResellCapable is a provider client that participates in Hanzo's native resell
// compute surface (/v1/regions, /v1/sizes, /v1/gpus, /v1/machines, metering).
type ResellCapable interface {
	Resell() ResellBackend
}

func resellFor(c MachineClientInterface) (ResellBackend, bool) {
	r, ok := c.(ResellCapable)
	if !ok {
		return nil, false
	}
	return r.Resell(), true
}

// resellBackends constructs every configured cloud account that implements
// ResellCapable via the single NewMachineClient factory. A single broken cloud
// credential is recorded in failed rather than hiding the remaining healthy clouds.
func resellBackends() ([]ResellBackend, []string) {
	var backends []ResellBackend
	var failed []string
	for _, b := range cloudProviders() {
		mc, err := NewMachineClient(Credential{
			Provider: b.provider,
			Name:     b.name,
			KeyID:    b.keyID,
			Secret:   b.secret,
			Region:   b.region,
		})
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", b.provider, err))
			continue
		}
		rb, ok := resellFor(mc)
		if !ok {
			continue
		}
		backends = append(backends, rb)
	}
	return backends, failed
}

// sanitizeResellTags builds the unforgeable key->value tag map for any cloud
// backend. It enforces the exact same attribution rules as buildDropletTags:
// client tags cannot forge or overwrite hanzo-org / hanzo-project, env: tags
// are excluded from provider resource tags, and separator characters ("," / ":")
// that could corrupt comma-delimited tag read-back are rejected.
func sanitizeResellTags(org, project string, spec *CreateMachineSpec) map[string]string {
	out := map[string]string{
		"managed-by": "hanzo-visor",
	}
	if spec != nil {
		if spec.DisplayName != "" && safeTagField(spec.DisplayName) {
			out["display-name"] = spec.DisplayName
		}
		if spec.OS != "" && safeTagField(spec.OS) {
			out["os"] = spec.OS
		}
		for k, v := range spec.Tags {
			if strings.HasPrefix(k, "env:") {
				continue
			}
			if k == orgTagKey || k == projectTagKey || !safeTagField(k) || !safeTagField(v) {
				continue
			}
			out[k] = v
		}
	}
	if org != "" {
		out[orgTagKey] = org
	}
	if project != "" {
		out[projectTagKey] = project
	}
	return out
}

// formatCanonicalTags encodes a cloud's tag/label map into the canonical
// comma-terminated "key:value," string parsed by orgFromTag, projectFromTag,
// MachineApp, and MachineKind. Sorted by key for deterministic test output.
func formatCanonicalTags(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(tags[k])
		b.WriteByte(',')
	}
	return b.String()
}

// findBackendForLaunch resolves the ResellBackend that owns the requested size
// slug (or region if no size was named). Falls back to DigitalOcean (or the
// first configured backend) when the catalog has not mapped the slug yet.
func findBackendForLaunch(backends []ResellBackend, slug, region string) ResellBackend {
	if len(backends) == 0 {
		return nil
	}
	if slug != "" {
		if provider := catalog.providerForSize(slug); provider != "" {
			for _, b := range backends {
				if strings.EqualFold(b.Provider(), provider) {
					return b
				}
			}
		}
		// Heuristic fallback by unambiguous vendor slug shape when catalog was
		// seeded externally or before refresh.
		if hint := inferProviderFromSlug(slug); hint != "" {
			for _, b := range backends {
				if strings.EqualFold(b.Provider(), hint) {
					return b
				}
			}
		}
	}
	if region != "" {
		if provider := catalog.providerForRegion(region); provider != "" {
			for _, b := range backends {
				if strings.EqualFold(b.Provider(), provider) {
					return b
				}
			}
		}
	}
	for _, b := range backends {
		if b.Provider() == providerDigitalOcean {
			return b
		}
	}
	return backends[0]
}

// inferProviderFromSlug identifies a cloud from unambiguous native slug shapes
// (AWS EC2 uses dot-separated family.size like "p5.48xlarge"; GCP uses
// e2-/n2-/c3-/g2-/a2-/a3- families; Hetzner uses cx/cpx/cax/ccx prefixes;
// DigitalOcean uses s-/c-/g-/m-/so-/gpu- prefixes).
func inferProviderFromSlug(slug string) string {
	s := strings.ToLower(strings.TrimSpace(slug))
	if s == "" {
		return ""
	}
	if strings.Contains(s, ".") {
		return providerAWS
	}
	for _, p := range []string{"e2-", "n2-", "n2d-", "c3-", "g2-", "a2-", "a3-"} {
		if strings.HasPrefix(s, p) {
			return providerGCP
		}
	}
	for _, p := range []string{"cx", "cpx", "cax", "ccx"} {
		if strings.HasPrefix(s, p) && len(s) > len(p) && s[len(p)] >= '0' && s[len(p)] <= '9' {
			return providerHetzner
		}
	}
	for _, p := range []string{"s-", "c-", "g-", "m-", "so-", "gpu-"} {
		if strings.HasPrefix(s, p) {
			return providerDigitalOcean
		}
	}
	return ""
}

// orderBackendsForID prioritizes backends whose native machine ID shape matches
// id so single-machine GET/DELETE hits the owning cloud first without wasting
// round trips on other providers.
func orderBackendsForID(backends []ResellBackend, id string) []ResellBackend {
	if len(backends) <= 1 {
		return backends
	}
	preferred := ""
	switch {
	case strings.HasPrefix(id, "i-"):
		preferred = providerAWS
	case isAllDigits(id):
		preferred = providerDigitalOcean
	default:
		preferred = providerGCP
	}
	ordered := make([]ResellBackend, 0, len(backends))
	for _, b := range backends {
		if b.Provider() == preferred {
			ordered = append(ordered, b)
		}
	}
	for _, b := range backends {
		if b.Provider() != preferred {
			ordered = append(ordered, b)
		}
	}
	return ordered
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// gatherCatalogAcross aggregates regions and resale-priced sizes from every
// configured resell backend. One degraded cloud logs a warning and costs only
// its own entries; an error is returned only when NO backend answered.
func gatherCatalogAcross(ctx context.Context, backends []ResellBackend) (
	regions []RegionInfo,
	sizes []SizeInfo,
	regionOwner map[string]string,
	sizeOwner map[string]string,
	err error,
) {
	if len(backends) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("hanzo compute is not configured: no cloud resell backend available")
	}
	regionOwner = make(map[string]string)
	sizeOwner = make(map[string]string)
	seenRegion := make(map[string]bool)
	seenSize := make(map[string]bool)

	var failed []string
	succeeded := 0
	for _, b := range backends {
		rList, rErr := b.ListRegions(ctx)
		if rErr != nil {
			failed = append(failed, fmt.Sprintf("%s regions: %v", b.Provider(), rErr))
			continue
		}
		sList, sErr := b.ListSizes(ctx)
		if sErr != nil {
			failed = append(failed, fmt.Sprintf("%s sizes: %v", b.Provider(), sErr))
			continue
		}
		succeeded++
		for _, r := range rList {
			if seenRegion[r.Slug] {
				continue
			}
			seenRegion[r.Slug] = true
			regionOwner[r.Slug] = b.Provider()
			regions = append(regions, r)
		}
		for _, s := range sList {
			if seenSize[s.Slug] {
				continue
			}
			seenSize[s.Slug] = true
			sizeOwner[s.Slug] = b.Provider()
			sizes = append(sizes, s)
		}
	}
	if succeeded == 0 {
		return nil, nil, nil, nil, fmt.Errorf("all compute providers failed catalog refresh: %s", strings.Join(failed, "; "))
	}
	if len(failed) > 0 {
		logs.Warning("compute catalog partial refresh (degraded clouds): %s", strings.Join(failed, "; "))
	}
	return regions, sizes, regionOwner, sizeOwner, nil
}
