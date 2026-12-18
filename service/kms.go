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

// kms.go resolves tenant-owned cloud credentials from Hanzo KMS (/v1/kms/secrets)
// so users can Bring Your Own Key (BYOK) without ever storing plaintext cloud
// keys in visor's database.
//
// Every KMS request forwards the caller's validated Authorization bearer token:
// KMS derives the tenant org from that token (principal.OrgFrom), making
// cross-tenant secret access structurally impossible.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/hanzoai/compute/conf"
	"github.com/hanzoai/compute/logs"
)

const (
	kmsRefPrefix  = "kms://"
	kmsDefaultEnv = "default"
	kmsMaxBody    = 2 << 20
)

var errKMSUnauthorized = errors.New("kms unauthorized")

// SecretMeta is a secret's non-sensitive metadata returned by GET /v1/kms/secrets.
type SecretMeta struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Env  string `json:"env"`
}

// SecretBroker reads an org's sealed secrets from Hanzo KMS on the caller's behalf.
type SecretBroker interface {
	List(ctx context.Context, authHeader, subpath string) ([]SecretMeta, error)
	Get(ctx context.Context, authHeader, subpath, name, env string) (string, error)
}

var (
	secretBrokerMu sync.RWMutex
	secretBroker   SecretBroker
)

// RegisterSecretBroker installs a SecretBroker (e.g. an in-process KMS client
// or a test double). Passing nil restores the default HTTP KMS broker.
func RegisterSecretBroker(b SecretBroker) {
	secretBrokerMu.Lock()
	defer secretBrokerMu.Unlock()
	secretBroker = b
}

func activeSecretBroker() SecretBroker {
	secretBrokerMu.RLock()
	b := secretBroker
	secretBrokerMu.RUnlock()
	if b != nil {
		return b
	}
	base := kmsBaseURL()
	if base == "" {
		return nil
	}
	return &httpKMSBroker{base: base, hc: directHTTP()}
}

func kmsBaseURL() string {
	for _, v := range []string{
		os.Getenv("KMS_URL"),
		conf.GetConfigString("kmsUrl"),
		os.Getenv("COMMERCE_URL"),
		conf.GetConfigString("commerceUrl"),
		conf.GetConfigString("iamEndpoint"),
	} {
		v = strings.TrimRight(strings.TrimSpace(v), "/")
		if v != "" {
			return v
		}
	}
	return ""
}

type httpKMSBroker struct {
	base string
	hc   *http.Client
}

type kmsListResponse struct {
	Secrets []SecretMeta `json:"secrets"`
}

type kmsGetResponse struct {
	Name  string `json:"name"`
	Env   string `json:"env"`
	Value string `json:"value"`
}

func (b *httpKMSBroker) List(ctx context.Context, authHeader, subpath string) ([]SecretMeta, error) {
	if strings.TrimSpace(authHeader) == "" {
		return nil, fmt.Errorf("kms: caller authorization is required")
	}
	u := b.base + "/v1/kms/secrets"
	if subpath != "" {
		u += "?path=" + url.QueryEscape(subpath)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", "application/json")

	resp, err := b.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kms list %s: %w", subpath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, kmsMaxBody))
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return nil, nil
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("kms list %s: status %d: %w", subpath, resp.StatusCode, errKMSUnauthorized)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("kms list %s: status %d", subpath, resp.StatusCode)
	}
	var out kmsListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("kms list %s: decode: %w", subpath, err)
	}
	return out.Secrets, nil
}

func (b *httpKMSBroker) Get(ctx context.Context, authHeader, subpath, name, env string) (string, error) {
	if strings.TrimSpace(authHeader) == "" {
		return "", fmt.Errorf("kms: caller authorization is required")
	}
	if env == "" {
		env = kmsDefaultEnv
	}
	coord := strings.Trim(subpath, "/")
	if coord != "" {
		coord += "/" + name
	} else {
		coord = name
	}
	// Escape each path segment individually so '/' separators remain intact.
	segs := strings.Split(coord, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	u := fmt.Sprintf("%s/v1/kms/secrets/%s?env=%s", b.base, strings.Join(segs, "/"), url.QueryEscape(env))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", "application/json")

	resp, err := b.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("kms get %s: %w", coord, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, kmsMaxBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("kms get %s: status %d", coord, resp.StatusCode)
	}
	var out kmsGetResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("kms get %s: decode: %w", coord, err)
	}
	return out.Value, nil
}

// IsKMSRef reports whether val is a Hanzo KMS secret reference ("kms://...").
func IsKMSRef(val string) bool {
	return strings.HasPrefix(strings.TrimSpace(val), kmsRefPrefix)
}

// ParseKMSRef splits "kms://[path/]name[@env]" into validated (subpath, name, env).
func ParseKMSRef(ref string) (subpath, name, env string, err error) {
	s := strings.TrimSpace(ref)
	if !strings.HasPrefix(s, kmsRefPrefix) {
		return "", "", "", fmt.Errorf("not a kms:// reference")
	}
	body := strings.TrimPrefix(s, kmsRefPrefix)
	env = kmsDefaultEnv
	if idx := strings.LastIndex(body, "@"); idx >= 0 {
		env = strings.TrimSpace(body[idx+1:])
		body = body[:idx]
		if env == "" || strings.ContainsAny(env, "/\x00\r\n") {
			return "", "", "", fmt.Errorf("invalid kms env in reference")
		}
	}
	body = strings.Trim(strings.TrimSpace(body), "/")
	if body == "" {
		return "", "", "", fmt.Errorf("empty kms secret name")
	}
	segs := strings.Split(body, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\x00\r\n") {
			return "", "", "", fmt.Errorf("invalid kms path segment")
		}
	}
	name = segs[len(segs)-1]
	if len(segs) > 1 {
		subpath = "/" + strings.Join(segs[:len(segs)-1], "/")
	}
	return subpath, name, env, nil
}

// ResolveSecret expands a "kms://..." reference via the caller's Hanzo KMS
// scope. Plain values are returned unchanged.
func ResolveSecret(ctx context.Context, authHeader, val string) (string, error) {
	if !IsKMSRef(val) {
		return val, nil
	}
	broker := activeSecretBroker()
	if broker == nil {
		return "", fmt.Errorf("kms is not configured to resolve secret reference")
	}
	subpath, name, env, err := ParseKMSRef(val)
	if err != nil {
		return "", err
	}
	return broker.Get(ctx, authHeader, subpath, name, env)
}

// ResolveCredential expands any "kms://..." fields on cred using the caller's
// KMS scope. The returned Credential holds ephemeral resolved values in memory
// only and is never persisted back to disk.
func ResolveCredential(ctx context.Context, authHeader string, cred Credential) (Credential, error) {
	out := cred
	if IsKMSRef(out.KeyID) {
		v, err := ResolveSecret(ctx, authHeader, out.KeyID)
		if err != nil {
			return Credential{}, fmt.Errorf("resolve %s keyId from kms: %w", cred.Provider, err)
		}
		out.KeyID = v
	}
	if IsKMSRef(out.Secret) {
		v, err := ResolveSecret(ctx, authHeader, out.Secret)
		if err != nil {
			return Credential{}, fmt.Errorf("resolve %s secret from kms: %w", cred.Provider, err)
		}
		out.Secret = v
	}
	return out, nil
}

// stripKMSOrgRoot removes the "/orgs/<org>" prefix KMS attaches to SecretMeta.Path
// so subpaths can be passed back to GET /v1/kms/secrets/<subpath>/<name>.
func stripKMSOrgRoot(metaPath string) string {
	p := "/" + strings.Trim(strings.TrimSpace(metaPath), "/")
	if strings.HasPrefix(p, "/orgs/") {
		rest := strings.TrimPrefix(p, "/orgs/")
		if _, after, ok := strings.Cut(rest, "/"); ok {
			p = "/" + strings.Trim(after, "/")
		} else {
			p = "/"
		}
	}
	return p
}

// inferProviderFromPath derives a cloud provider from a KMS subpath segment
// such as "/compute/aws", "/compute/aws-eu", "/cloud/gcp-prod",
// "/integrations/aws", "/integrations/gcp", "/integrations/digitalocean",
// or "/integrations/hetzner".
func inferProviderFromPath(subpath string) string {
	lower := strings.ToLower(subpath)
	for _, seg := range strings.Split(lower, "/") {
		switch {
		case seg == "aws" || strings.HasPrefix(seg, "aws-") || strings.HasPrefix(seg, "aws_"):
			return providerAWS
		case seg == "gcp" || seg == "google" || strings.HasPrefix(seg, "gcp-") || strings.HasPrefix(seg, "gcp_") || strings.HasPrefix(seg, "google-") || strings.HasPrefix(seg, "google_"):
			return providerGCP
		case seg == "do" || seg == "digitalocean" || strings.HasPrefix(seg, "do-") || strings.HasPrefix(seg, "do_") || strings.HasPrefix(seg, "digitalocean-") || strings.HasPrefix(seg, "digitalocean_"):
			return providerDigitalOcean
		case seg == "hetzner" || seg == "hcloud" || strings.HasPrefix(seg, "hetzner-") || strings.HasPrefix(seg, "hetzner_") || strings.HasPrefix(seg, "hcloud-") || strings.HasPrefix(seg, "hcloud_"):
			return providerHetzner
		}
	}
	return ""
}

// discoverKMSCredentials scans the caller org's KMS under /compute, /cloud, and
// /integrations to assemble BYOK cloud credentials (multiple providers, accounts,
// and regions) without requiring any Provider DB rows.
//
// Supported secret names (case-insensitive, per subpath+env group):
//   - AWS:          AWS_ACCESS_KEY_ID + AWS_SECRET_ACCESS_KEY (+ optional AWS_REGION),
//     or ACCESS_KEY_ID + SECRET_ACCESS_KEY (+ REGION) under an aws* subpath.
//   - Google Cloud: GCP_CREDENTIALS / GOOGLE_CREDENTIALS / GCP_SERVICE_ACCOUNT_JSON /
//     GCP_ACCESS_TOKEN / GOOGLE_ACCESS_TOKEN, or SERVICE_ACCOUNT_JSON / CREDENTIALS /
//     ACCESS_TOKEN under a gcp* subpath (+ optional PROJECT_ID / GCP_PROJECT, ZONE / GCP_ZONE).
//   - DigitalOcean: DIGITALOCEAN_TOKEN / DO_TOKEN / DIGITALOCEAN_ACCESS_TOKEN,
//     or ACCESS_TOKEN / API_TOKEN / TOKEN under a do* or digitalocean* subpath.
//   - Hetzner:      HETZNER_TOKEN / HCLOUD_TOKEN, or API_TOKEN / TOKEN under a hetzner* subpath.
func discoverKMSCredentials(ctx context.Context, authHeader string) []Credential {
	if strings.TrimSpace(authHeader) == "" {
		return nil
	}
	broker := activeSecretBroker()
	if broker == nil {
		return nil
	}

	type groupKey struct {
		subpath string
		env     string
	}
	groups := map[groupKey]map[string]SecretMeta{}
	for _, root := range []string{"/compute", "/cloud", "/integrations"} {
		metas, err := broker.List(ctx, authHeader, root)
		if err != nil {
			logs.Warning("kms byok discovery (%s): %v", root, err)
			if errors.Is(err, errKMSUnauthorized) {
				return nil
			}
			continue
		}
		for _, m := range metas {
			sub := stripKMSOrgRoot(m.Path)
			env := m.Env
			if env == "" {
				env = kmsDefaultEnv
			}
			gk := groupKey{subpath: sub, env: env}
			if groups[gk] == nil {
				groups[gk] = map[string]SecretMeta{}
			}
			groups[gk][strings.ToUpper(strings.TrimSpace(m.Name))] = m
		}
	}
	if len(groups) == 0 {
		return nil
	}

	// Sort group keys for deterministic account ordering across requests.
	keys := make([]groupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].subpath != keys[j].subpath {
			return keys[i].subpath < keys[j].subpath
		}
		return keys[i].env < keys[j].env
	})

	fetch := func(gk groupKey, names ...string) string {
		g := groups[gk]
		for _, n := range names {
			if meta, ok := g[n]; ok {
				val, err := broker.Get(ctx, authHeader, gk.subpath, meta.Name, gk.env)
				if err == nil && strings.TrimSpace(val) != "" {
					return strings.TrimSpace(val)
				}
			}
		}
		return ""
	}
	accountName := func(gk groupKey) string {
		base := strings.Trim(gk.subpath, "/")
		base = strings.TrimPrefix(base, "compute/")
		base = strings.TrimPrefix(base, "cloud/")
		base = strings.TrimPrefix(base, "integrations/")
		if base == "" || base == "compute" || base == "cloud" || base == "integrations" {
			base = "kms"
		}
		if gk.env != "" && gk.env != kmsDefaultEnv {
			return base + "@" + gk.env
		}
		return base
	}
	usedNames := map[string]bool{}
	uniqueAccountName := func(provider string, gk groupKey) string {
		name := accountName(gk)
		k := strings.ToLower(provider) + "/" + strings.ToLower(name)
		if !usedNames[k] {
			usedNames[k] = true
			return name
		}
		full := strings.Trim(gk.subpath, "/")
		if gk.env != "" && gk.env != kmsDefaultEnv {
			full += "@" + gk.env
		}
		usedNames[strings.ToLower(provider)+"/"+strings.ToLower(full)] = true
		return full
	}

	var creds []Credential
	for _, gk := range keys {
		pathHint := inferProviderFromPath(gk.subpath)

		// AWS
		awsID := fetch(gk, "AWS_ACCESS_KEY_ID")
		awsSec := fetch(gk, "AWS_SECRET_ACCESS_KEY")
		if pathHint == providerAWS {
			if awsID == "" {
				awsID = fetch(gk, "ACCESS_KEY_ID")
			}
			if awsSec == "" {
				awsSec = fetch(gk, "SECRET_ACCESS_KEY")
			}
		}
		if awsID != "" && awsSec != "" {
			reg := fetch(gk, "AWS_REGION", "AWS_DEFAULT_REGION", "REGION")
			if reg == "" {
				reg = "us-east-1"
			}
			creds = append(creds, Credential{
				Provider: providerAWS,
				Name:     uniqueAccountName(providerAWS, gk),
				KeyID:    awsID,
				Secret:   awsSec,
				Region:   reg,
			})
		}

		// Google Cloud
		gcpSecret := fetch(gk, "GCP_CREDENTIALS", "GOOGLE_CREDENTIALS", "GCP_SERVICE_ACCOUNT_JSON", "GCP_ACCESS_TOKEN", "GOOGLE_ACCESS_TOKEN")
		if gcpSecret == "" && pathHint == providerGCP {
			gcpSecret = fetch(gk, "SERVICE_ACCOUNT_JSON", "CREDENTIALS", "ACCESS_TOKEN", "KEY")
		}
		if gcpSecret != "" {
			projectID := fetch(gk, "GCP_PROJECT", "GCP_PROJECT_ID", "GOOGLE_CLOUD_PROJECT")
			if projectID == "" && pathHint == providerGCP {
				projectID = fetch(gk, "PROJECT_ID")
			}
			zone := fetch(gk, "GCP_ZONE", "GCP_REGION", "ZONE", "REGION")
			creds = append(creds, Credential{
				Provider: providerGCP,
				Name:     uniqueAccountName(providerGCP, gk),
				KeyID:    projectID,
				Secret:   gcpSecret,
				Region:   zone,
			})
		}

		// DigitalOcean
		doTok := fetch(gk, "DIGITALOCEAN_TOKEN", "DO_TOKEN", "DIGITALOCEAN_ACCESS_TOKEN", "DO_ACCESS_TOKEN")
		if doTok == "" && pathHint == providerDigitalOcean {
			doTok = fetch(gk, "ACCESS_TOKEN", "API_TOKEN", "TOKEN")
		}
		if doTok != "" {
			reg := fetch(gk, "DIGITALOCEAN_REGION", "DO_REGION", "REGION")
			creds = append(creds, Credential{
				Provider: providerDigitalOcean,
				Name:     uniqueAccountName(providerDigitalOcean, gk),
				Secret:   doTok,
				Region:   reg,
			})
		}

		// Hetzner
		hzTok := fetch(gk, "HETZNER_TOKEN", "HCLOUD_TOKEN")
		if hzTok == "" && pathHint == providerHetzner {
			hzTok = fetch(gk, "API_TOKEN", "TOKEN")
		}
		if hzTok != "" {
			reg := fetch(gk, "HETZNER_REGION", "HCLOUD_REGION", "REGION")
			creds = append(creds, Credential{
				Provider: providerHetzner,
				Name:     uniqueAccountName(providerHetzner, gk),
				Secret:   hzTok,
				Region:   reg,
			})
		}
	}
	return creds
}
