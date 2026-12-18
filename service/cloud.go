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

// cloud.go defines the multi-cloud compute capability (Cloud /
// CloudCapable) across DigitalOcean, AWS, Google Cloud, and Hetzner.
//
// Same architectural rule as KubernetesCapable (kubernetes.go): a cloud joins
// the resell surface by implementing CloudCapable on the provider client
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
	"sync"

	"github.com/hanzoai/compute/logs"
)

const (
	providerAWS     = "AWS"
	providerGCP     = "Google Cloud"
	providerHetzner = "Hetzner"
)

// Cloud is the multi-cloud compute interface implemented by
// platform cloud providers (DigitalOcean, AWS, Google Cloud, Hetzner).
//
// Every implementation enforces the same invariants:
//   - Per-org tenant isolation via authoritative hanzo-org tag/label.
//   - Resale pricing exclusively via HanzoPrice (pricing.go).
//   - Managed Kubernetes worker nodes excluded from ListMeteredMachines so
//     node-pool metering never double-bills a worker VM.
//   - Canonical "key:value," Machine.Tag encoding so orgFromTag, projectFromTag,
//     MachineApp, MachineKind, and meterMachines operate identically across clouds.
type Cloud interface {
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

// CloudCapable is a provider client that participates in Hanzo's compute surface (/v1/regions, /v1/sizes, /v1/gpus, /v1/machines, metering).
type CloudCapable interface {
	Cloud() Cloud
}

func cloudFor(c MachineClientInterface) (Cloud, bool) {
	r, ok := c.(CloudCapable)
	if !ok {
		return nil, false
	}
	return r.Cloud(), true
}

// cloudAccount pairs a Cloud with the account name and default region
// from its Credential row (mirroring kubernetes.go's account wrapper). Multiple
// accounts on the same provider (e.g. AWS/us-prod + AWS/eu-gpu + DigitalOcean/a
// + DigitalOcean/b) participate simultaneously in catalog union, machine
// discovery, metering, and automatic launch failover.
type cloudAccount struct {
	Cloud
	account string
	region  string
}

func (a cloudAccount) ref() string {
	if a.account == "" {
		return a.Provider()
	}
	return a.Provider() + "/" + a.account
}

// cloudBackends constructs every configured cloud account that implements
// CloudCapable via the single NewMachineClient factory. A single broken cloud
// credential is recorded in failed rather than hiding the remaining healthy
// accounts.
func cloudBackends() ([]cloudAccount, []string) {
	var backends []cloudAccount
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
			label := b.provider
			if b.name != "" {
				label += "/" + b.name
			}
			failed = append(failed, fmt.Sprintf("%s: %v", label, err))
			continue
		}
		rb, ok := cloudFor(mc)
		if !ok {
			continue
		}
		backends = append(backends, cloudAccount{
			Cloud:   rb,
			account: b.name,
			region:  strings.TrimSpace(b.region),
		})
	}
	return backends, failed
}

var (
	orgCredentialsMu sync.RWMutex
	orgCredentials   func(org string) []Credential
)

// RegisterOrgCredentials teaches service how to read an organization's own
// active BYOK Provider rows (the inward seam mirroring RegisterCredentials).
func RegisterOrgCredentials(f func(org string) []Credential) {
	orgCredentialsMu.Lock()
	defer orgCredentialsMu.Unlock()
	orgCredentials = f
}

// orgCloudAccounts builds every BYOK cloudAccount available to org by combining:
//  1. Active Provider rows owned by org (expanding any kms:// refs via authHeader).
//  2. Cloud credentials stored directly in the org's Hanzo KMS under /compute,
//     /cloud, or /integrations (discovered via authHeader).
//
// Multiple providers, accounts, and regions participate simultaneously.
func orgCloudAccounts(ctx context.Context, org, authHeader string) ([]cloudAccount, []string) {
	var raw []Credential
	seen := map[string]bool{}
	keyOf := func(c Credential) string {
		return strings.ToLower(strings.TrimSpace(c.Provider)) + "/" + strings.ToLower(strings.TrimSpace(c.Name))
	}

	orgCredentialsMu.RLock()
	f := orgCredentials
	orgCredentialsMu.RUnlock()
	if f != nil && org != "" {
		for _, c := range f(org) {
			k := keyOf(c)
			if seen[k] {
				continue
			}
			seen[k] = true
			raw = append(raw, c)
		}
	}
	for _, c := range discoverKMSCredentials(ctx, authHeader) {
		k := keyOf(c)
		if seen[k] {
			continue
		}
		seen[k] = true
		raw = append(raw, c)
	}

	var accounts []cloudAccount
	var failed []string
	for _, c := range raw {
		resolved, err := ResolveCredential(ctx, authHeader, c)
		if err != nil {
			label := c.Provider
			if c.Name != "" {
				label += "/" + c.Name
			}
			failed = append(failed, fmt.Sprintf("%s: %v", label, err))
			continue
		}
		mc, err := newDirectCloudClient(resolved)
		if err != nil {
			label := resolved.Provider
			if resolved.Name != "" {
				label += "/" + resolved.Name
			}
			failed = append(failed, fmt.Sprintf("%s: %v", label, err))
			continue
		}
		cl, ok := cloudFor(mc)
		if !ok {
			continue
		}
		accounts = append(accounts, cloudAccount{
			Cloud:   cl,
			account: resolved.Name,
			region:  strings.TrimSpace(resolved.Region),
		})
	}
	return accounts, failed
}

// HasOrgBYOK reports whether org has at least one usable BYOK cloud account
// (from its Hanzo KMS secrets or active Provider rows).
func HasOrgBYOK(ctx context.Context, org, authHeader string) bool {
	accounts, _ := orgCloudAccounts(ctx, org, authHeader)
	return len(accounts) > 0
}

// OrgCloudStatus probes every BYOK cloud account owned by org (KMS + Provider)
// and reports per-account health.
func OrgCloudStatus(ctx context.Context, org, authHeader string) []ProviderStatus {
	accounts, failed := orgCloudAccounts(ctx, org, authHeader)
	out := make([]ProviderStatus, 0, len(accounts)+len(failed))
	for _, msg := range failed {
		prov, reason, _ := strings.Cut(msg, ": ")
		p, acct, _ := strings.Cut(prov, "/")
		out = append(out, ProviderStatus{Provider: p, Account: acct, Reason: reason})
	}
	for _, a := range accounts {
		st := ProviderStatus{Provider: a.Provider(), Account: a.account}
		if err := a.Reachable(ctx); err != nil {
			st.Reason = err.Error()
		} else {
			st.OK = true
		}
		out = append(out, st)
	}
	return out
}

// CloudStatus probes every configured cloud account and returns
// its per-account health (mirroring KubernetesProviderStatus). One degraded
// account is reported honestly alongside healthy accounts rather than hiding
// fleet status.
func CloudStatus(ctx context.Context) []ProviderStatus {
	var out []ProviderStatus
	for _, b := range cloudProviders() {
		st := ProviderStatus{Provider: b.provider, Account: b.name}
		mc, err := NewMachineClient(Credential{
			Provider: b.provider,
			Name:     b.name,
			KeyID:    b.keyID,
			Secret:   b.secret,
			Region:   b.region,
		})
		if err != nil {
			st.Reason = err.Error()
			out = append(out, st)
			continue
		}
		rb, ok := cloudFor(mc)
		if !ok {
			continue
		}
		if err := rb.Reachable(ctx); err != nil {
			st.Reason = err.Error()
		} else {
			st.OK = true
		}
		out = append(out, st)
	}
	return out
}

// sanitizeTags builds the unforgeable key->value tag map for any cloud
// backend. It enforces the exact same attribution rules as buildDropletTags:
// client tags cannot forge or overwrite hanzo-org / hanzo-project, env: tags
// are excluded from provider resource tags, and separator characters ("," / ":")
// that could corrupt comma-delimited tag read-back are rejected.
func sanitizeTags(org, project string, spec *CreateMachineSpec) map[string]string {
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

// candidateCloudsForLaunch orders every eligible cloudAccount for launching
// (slug, region) so launches route to the best-matching provider & region first
// and automatically fail over across redundant accounts of that provider (e.g.
// AWS/us-primary -> AWS/us-backup) on quota, capacity, or transient errors.
func candidateCloudsForLaunch(backends []cloudAccount, slug, region string) []cloudAccount {
	if len(backends) == 0 {
		return nil
	}
	targetRegion := strings.TrimSpace(region)

	// Determine the ordered list of target providers that serve this size/region.
	var targetProviders []string
	addProvider := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		for _, existing := range targetProviders {
			if strings.EqualFold(existing, p) {
				return
			}
		}
		targetProviders = append(targetProviders, p)
	}
	if slug != "" {
		for _, p := range catalog.providersForSize(slug) {
			addProvider(p)
		}
		if hint := inferProviderFromSlug(slug); hint != "" {
			addProvider(hint)
		}
	}
	if targetRegion != "" {
		for _, p := range catalog.providersForRegion(targetRegion) {
			addProvider(p)
		}
	}

	var matched []cloudAccount
	if len(targetProviders) > 0 {
		// Preserve target provider order; within each provider put accounts
		// whose configured default region matches targetRegion first, then
		// remaining accounts of that provider for cross-account failover.
		for _, tp := range targetProviders {
			var exact, others []cloudAccount
			for _, b := range backends {
				if !strings.EqualFold(b.Provider(), tp) {
					continue
				}
				if targetRegion != "" && strings.EqualFold(b.region, targetRegion) {
					exact = append(exact, b)
				} else {
					others = append(others, b)
				}
			}
			matched = append(matched, exact...)
			matched = append(matched, others...)
		}
		if len(matched) > 0 {
			return matched
		}
	}

	// Unpinned fallback (e.g. blank size/region): prefer exact region match,
	// then DigitalOcean accounts, then every remaining configured account so
	// every cloud participates in redundancy.
	var exact, doAccts, rest []cloudAccount
	for _, b := range backends {
		switch {
		case targetRegion != "" && strings.EqualFold(b.region, targetRegion):
			exact = append(exact, b)
		case b.Provider() == providerDigitalOcean:
			doAccts = append(doAccts, b)
		default:
			rest = append(rest, b)
		}
	}
	matched = append(matched, exact...)
	matched = append(matched, doAccts...)
	matched = append(matched, rest...)
	return matched
}

// findCloudForLaunch returns the primary Cloud for (slug, region).
func findCloudForLaunch(backends []cloudAccount, slug, region string) Cloud {
	cands := candidateCloudsForLaunch(backends, slug, region)
	if len(cands) == 0 {
		return nil
	}
	return cands[0].Cloud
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

// orderCloudsForID prioritizes accounts whose native machine ID shape matches
// id so single-machine GET/DELETE hits the owning cloud accounts first without
// wasting round trips on other providers.
func orderCloudsForID(backends []cloudAccount, id string) []cloudAccount {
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
	ordered := make([]cloudAccount, 0, len(backends))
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

func mergeSortedUnique(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, v := range a {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, v := range b {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func appendUniqueProvider(list []string, provider string) []string {
	for _, existing := range list {
		if strings.EqualFold(existing, provider) {
			return list
		}
	}
	return append(list, provider)
}

// gatherCatalogAcross aggregates regions and resale-priced sizes from every
// configured cloud account across every provider. When multiple accounts serve
// the same region or size slug, their enabled regions/sizes are unioned rather
// than dropped. One degraded account logs a warning and costs only its own
// entries; an error is returned only when NO account answered.
func gatherCatalogAcross(ctx context.Context, backends []cloudAccount) (
	regions []RegionInfo,
	sizes []SizeInfo,
	regionOwners map[string][]string,
	sizeOwners map[string][]string,
	err error,
) {
	if len(backends) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("hanzo compute is not configured: no cloud cloud backend available")
	}
	regionOwners = make(map[string][]string)
	sizeOwners = make(map[string][]string)
	regionIdx := make(map[string]int)
	sizeIdx := make(map[string]int)

	var failed []string
	succeeded := 0
	for _, b := range backends {
		rList, rErr := b.ListRegions(ctx)
		if rErr != nil {
			failed = append(failed, fmt.Sprintf("%s regions: %v", b.ref(), rErr))
			continue
		}
		sList, sErr := b.ListSizes(ctx)
		if sErr != nil {
			failed = append(failed, fmt.Sprintf("%s sizes: %v", b.ref(), sErr))
			continue
		}
		succeeded++
		for _, r := range rList {
			regionOwners[r.Slug] = appendUniqueProvider(regionOwners[r.Slug], b.Provider())
			if idx, ok := regionIdx[r.Slug]; ok {
				regions[idx].Available = regions[idx].Available || r.Available
				regions[idx].Sizes = mergeSortedUnique(regions[idx].Sizes, r.Sizes)
				regions[idx].Features = mergeSortedUnique(regions[idx].Features, r.Features)
				continue
			}
			regionIdx[r.Slug] = len(regions)
			regions = append(regions, r)
		}
		for _, s := range sList {
			sizeOwners[s.Slug] = appendUniqueProvider(sizeOwners[s.Slug], b.Provider())
			if idx, ok := sizeIdx[s.Slug]; ok {
				sizes[idx].Available = sizes[idx].Available || s.Available
				sizes[idx].Regions = mergeSortedUnique(sizes[idx].Regions, s.Regions)
				continue
			}
			sizeIdx[s.Slug] = len(sizes)
			sizes = append(sizes, s)
		}
	}
	if succeeded == 0 {
		return nil, nil, nil, nil, fmt.Errorf("all compute providers failed catalog refresh: %s", strings.Join(failed, "; "))
	}
	if len(failed) > 0 {
		logs.Warning("compute catalog partial refresh (degraded accounts): %s", strings.Join(failed, "; "))
	}
	return regions, sizes, regionOwners, sizeOwners, nil
}
