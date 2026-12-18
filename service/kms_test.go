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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestParseKMSRef(t *testing.T) {
	cases := []struct {
		ref      string
		wantPath string
		wantName string
		wantEnv  string
		wantErr  bool
	}{
		{"kms://AWS_SECRET_ACCESS_KEY", "", "AWS_SECRET_ACCESS_KEY", "default", false},
		{"kms://compute/aws/AWS_SECRET_ACCESS_KEY@prod", "/compute/aws", "AWS_SECRET_ACCESS_KEY", "prod", false},
		{"kms:///cloud/hetzner/HETZNER_TOKEN@staging", "/cloud/hetzner", "HETZNER_TOKEN", "staging", false},
		{"kms://../escape/SECRET", "", "", "", true},
		{"kms://", "", "", "", true},
		{"kms://SECRET@", "", "", "", true},
		{"not-a-ref", "", "", "", true},
	}
	for _, tc := range cases {
		p, n, e, err := ParseKMSRef(tc.ref)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseKMSRef(%q) succeeded (%q,%q,%q), want error", tc.ref, p, n, e)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseKMSRef(%q) unexpected error: %v", tc.ref, err)
			continue
		}
		if p != tc.wantPath || n != tc.wantName || e != tc.wantEnv {
			t.Errorf("ParseKMSRef(%q) = (%q,%q,%q), want (%q,%q,%q)", tc.ref, p, n, e, tc.wantPath, tc.wantName, tc.wantEnv)
		}
	}
}

func TestHTTPKMSBroker_DiscoverMultiCloudBYOKAndResolveRefs(t *testing.T) {
	t.Cleanup(func() {
		RegisterSecretBroker(nil)
		RegisterOrgCredentials(nil)
	})

	var mu sync.Mutex
	var sawAuthHeaders []string

	kmsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		sawAuthHeaders = append(sawAuthHeaders, auth)
		mu.Unlock()
		if auth != "Bearer tenant-acme-jwt" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/kms/secrets" {
			switch r.URL.Query().Get("path") {
			case "/compute":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"secrets": []SecretMeta{
						{Name: "AWS_ACCESS_KEY_ID", Path: "/orgs/acme/compute/aws-us", Env: "prod"},
						{Name: "AWS_SECRET_ACCESS_KEY", Path: "/orgs/acme/compute/aws-us", Env: "prod"},
						{Name: "AWS_REGION", Path: "/orgs/acme/compute/aws-us", Env: "prod"},
						{Name: "AWS_ACCESS_KEY_ID", Path: "/orgs/acme/compute/aws-eu", Env: "prod"},
						{Name: "AWS_SECRET_ACCESS_KEY", Path: "/orgs/acme/compute/aws-eu", Env: "prod"},
						{Name: "AWS_REGION", Path: "/orgs/acme/compute/aws-eu", Env: "prod"},
						{Name: "HETZNER_TOKEN", Path: "/orgs/acme/compute/hetzner", Env: "prod"},
						{Name: "HETZNER_REGION", Path: "/orgs/acme/compute/hetzner", Env: "prod"},
					},
				})
			case "/cloud":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"secrets": []SecretMeta{
						{Name: "DIGITALOCEAN_TOKEN", Path: "/orgs/acme/cloud/do-main", Env: "prod"},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"secrets": []SecretMeta{}})
			}
			return
		}

		// GET /v1/kms/secrets/<subpath>/<name>?env=<env>
		key := strings.TrimPrefix(r.URL.Path, "/v1/kms/secrets/") + "@" + r.URL.Query().Get("env")
		values := map[string]string{
			"compute/aws-us/AWS_ACCESS_KEY_ID@prod":     "AKIA-US-1",
			"compute/aws-us/AWS_SECRET_ACCESS_KEY@prod": "SECRET-US-1",
			"compute/aws-us/AWS_REGION@prod":            "us-east-1",
			"compute/aws-eu/AWS_ACCESS_KEY_ID@prod":     "AKIA-EU-2",
			"compute/aws-eu/AWS_SECRET_ACCESS_KEY@prod": "SECRET-EU-2",
			"compute/aws-eu/AWS_REGION@prod":            "eu-central-1",
			"compute/hetzner/HETZNER_TOKEN@prod":        "hz-tok-1",
			"compute/hetzner/HETZNER_REGION@prod":       "ash",
			"cloud/do-main/DIGITALOCEAN_TOKEN@prod":     "do-tok-1",
			"custom/provider/SECRET_KEY@prod":           "resolved-from-kms",
		}
		v, ok := values[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": r.URL.Path, "env": r.URL.Query().Get("env"), "value": v})
	}))
	defer kmsSrv.Close()

	RegisterSecretBroker(&httpKMSBroker{base: kmsSrv.URL, hc: kmsSrv.Client()})

	// Anonymous/unauthenticated caller gets zero KMS secrets (tenant isolation).
	if creds := discoverKMSCredentials(context.Background(), ""); len(creds) != 0 {
		t.Fatalf("empty auth must discover 0 KMS credentials, got %d", len(creds))
	}
	if creds := discoverKMSCredentials(context.Background(), "Bearer wrong-org"); len(creds) != 0 {
		t.Fatalf("unauthorized caller must discover 0 KMS credentials, got %d", len(creds))
	}

	// Authenticated tenant discovers 4 accounts across 3 clouds (2 AWS regions + DO + Hetzner).
	creds := discoverKMSCredentials(context.Background(), "Bearer tenant-acme-jwt")
	if len(creds) != 4 {
		t.Fatalf("want 4 discovered BYOK credentials across AWS(2)+DO+Hetzner, got %d: %+v", len(creds), creds)
	}
	byKey := map[string]Credential{}
	for _, c := range creds {
		byKey[c.Provider+"/"+c.Name] = c
	}
	if c := byKey["AWS/aws-us@prod"]; c.KeyID != "AKIA-US-1" || c.Secret != "SECRET-US-1" || c.Region != "us-east-1" {
		t.Fatalf("unexpected AWS us credential: %+v", c)
	}
	if c := byKey["AWS/aws-eu@prod"]; c.KeyID != "AKIA-EU-2" || c.Secret != "SECRET-EU-2" || c.Region != "eu-central-1" {
		t.Fatalf("unexpected AWS eu credential: %+v", c)
	}
	if c := byKey["DigitalOcean/do-main@prod"]; c.Secret != "do-tok-1" {
		t.Fatalf("unexpected DO credential: %+v", c)
	}
	if c := byKey["Hetzner/hetzner@prod"]; c.Secret != "hz-tok-1" || c.Region != "ash" {
		t.Fatalf("unexpected Hetzner credential: %+v", c)
	}

	// ResolveCredential expands kms:// references on org Provider rows ephemerally.
	resolved, err := ResolveCredential(context.Background(), "Bearer tenant-acme-jwt", Credential{
		Provider: providerHetzner,
		Name:     "byok-hz",
		Secret:   "kms://custom/provider/SECRET_KEY@prod",
	})
	if err != nil {
		t.Fatalf("ResolveCredential: %v", err)
	}
	if resolved.Secret != "resolved-from-kms" {
		t.Fatalf("ResolveCredential Secret = %q, want resolved-from-kms", resolved.Secret)
	}

	// Org BYOK accounts are immediately usable even when platform compute is unconfigured.
	RegisterCarrier(nil)
	RegisterCredentials(nil)
	if ComputeConfigured() {
		t.Fatal("expected platform ComputeConfigured() == false in this test")
	}
	if !HasOrgBYOK(context.Background(), "acme", "Bearer tenant-acme-jwt") {
		t.Fatal("HasOrgBYOK should be true when org has BYOK keys in Hanzo KMS")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sawAuthHeaders) == 0 {
		t.Fatal("expected KMS server to receive forwarded Authorization headers")
	}
}

func TestOrgBYOK_ZeroResaleMarkupAndCarrierCompatibility(t *testing.T) {
	t.Cleanup(func() {
		RegisterCarrier(nil)
		RegisterCredentials(nil)
		RegisterOrgCredentials(nil)
		RegisterSecretBroker(nil)
	})

	// Even when a platform carrier (egress) IS registered, tenant BYOK keys
	// stored in the tenant's own KMS still build direct clients for AWS/Hetzner/DO.
	RegisterCarrier(func(Credential) (*http.Client, error) { return directHTTP(), nil })
	RegisterOrgCredentials(func(org string) []Credential {
		if org != "acme" {
			return nil
		}
		return []Credential{
			{Provider: providerAWS, Name: "acme-aws", KeyID: "AKIAEXAMPLE", Secret: "secret", Region: "us-east-1"},
		}
	})

	accounts, failed := orgCloudAccounts(context.Background(), "acme", "")
	if len(failed) != 0 || len(accounts) != 1 || accounts[0].Provider() != providerAWS {
		t.Fatalf("expected 1 BYOK AWS account under active carrier, got accounts=%d failed=%v", len(accounts), failed)
	}
	// Other org must never see acme's BYOK accounts.
	other, _ := orgCloudAccounts(context.Background(), "other-org", "")
	if len(other) != 0 {
		t.Fatalf("cross-tenant BYOK leak: other-org saw %d accounts", len(other))
	}
}
