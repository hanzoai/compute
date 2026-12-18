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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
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

func TestHTTPKMSBroker_DiscoverIntegrationsMultiCloudAndCoexistence(t *testing.T) {
	t.Cleanup(func() {
		RegisterSecretBroker(nil)
		RegisterOrgCredentials(nil)
		RegisterCarrier(nil)
		RegisterCredentials(nil)
	})

	var mu sync.Mutex
	var fetchedUnrelated []string

	kmsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tenant-integrations-jwt" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/kms/secrets" {
			switch r.URL.Query().Get("path") {
			case "/integrations":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"secrets": []SecretMeta{
						{Name: "access_key_id", Path: "/orgs/acme/integrations/aws", Env: "default"},
						{Name: "secret_access_key", Path: "/orgs/acme/integrations/aws", Env: "default"},
						{Name: "region", Path: "/orgs/acme/integrations/aws", Env: "default"},
						{Name: "access_token", Path: "/orgs/acme/integrations/gcp", Env: "default"},
						{Name: "project_id", Path: "/orgs/acme/integrations/gcp", Env: "default"},
						{Name: "zone", Path: "/orgs/acme/integrations/gcp", Env: "default"},
						{Name: "access_token", Path: "/orgs/acme/integrations/digitalocean", Env: "default"},
						{Name: "api_token", Path: "/orgs/acme/integrations/hetzner", Env: "default"},
						// Unrelated non-compute integration must be ignored cleanly.
						{Name: "access_token", Path: "/orgs/acme/integrations/github", Env: "default"},
					},
				})
			case "/compute":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"secrets": []SecretMeta{
						{Name: "AWS_ACCESS_KEY_ID", Path: "/orgs/acme/compute/aws-eu", Env: "default"},
						{Name: "AWS_SECRET_ACCESS_KEY", Path: "/orgs/acme/compute/aws-eu", Env: "default"},
						{Name: "AWS_REGION", Path: "/orgs/acme/compute/aws-eu", Env: "default"},
						{Name: "DIGITALOCEAN_TOKEN", Path: "/orgs/acme/compute/do-backup", Env: "default"},
						// Same basename ("hetzner") across /compute and /integrations must coexist.
						{Name: "HETZNER_TOKEN", Path: "/orgs/acme/compute/hetzner", Env: "default"},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"secrets": []SecretMeta{}})
			}
			return
		}

		key := strings.TrimPrefix(r.URL.Path, "/v1/kms/secrets/") + "@" + r.URL.Query().Get("env")
		if strings.HasPrefix(key, "integrations/github/") {
			mu.Lock()
			fetchedUnrelated = append(fetchedUnrelated, key)
			mu.Unlock()
		}
		values := map[string]string{
			"integrations/aws/access_key_id@default":         "AKIA-INT-1",
			"integrations/aws/secret_access_key@default":     "SEC-INT-1",
			"integrations/aws/region@default":                "us-west-2",
			"integrations/gcp/access_token@default":          "ya29.int-gcp-oauth-token",
			"integrations/gcp/project_id@default":            "acme-gcp-prod",
			"integrations/gcp/zone@default":                  "us-central1-b",
			"integrations/digitalocean/access_token@default": "dop_v1_oauth_int_token",
			"integrations/hetzner/api_token@default":         "hz-int-api-token",
			"compute/aws-eu/AWS_ACCESS_KEY_ID@default":       "AKIA-EU-2",
			"compute/aws-eu/AWS_SECRET_ACCESS_KEY@default":   "SEC-EU-2",
			"compute/aws-eu/AWS_REGION@default":              "eu-central-1",
			"compute/do-backup/DIGITALOCEAN_TOKEN@default":   "do-backup-token",
			"compute/hetzner/HETZNER_TOKEN@default":          "hz-compute-token",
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

	// Concurrent discovery & account construction exercises race-freedom.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			creds := discoverKMSCredentials(context.Background(), "Bearer tenant-integrations-jwt")
			if len(creds) != 7 {
				t.Errorf("want 7 coexisting credentials across /integrations and /compute, got %d", len(creds))
				return
			}
			accounts, failed := orgCloudAccounts(context.Background(), "acme", "Bearer tenant-integrations-jwt")
			if len(failed) != 0 || len(accounts) != 7 {
				t.Errorf("want 7 live BYOK accounts with 0 failures, got accounts=%d failed=%v", len(accounts), failed)
			}
		}()
	}
	wg.Wait()

	creds := discoverKMSCredentials(context.Background(), "Bearer tenant-integrations-jwt")
	if len(creds) != 7 {
		t.Fatalf("want 7 discovered credentials, got %d: %+v", len(creds), creds)
	}
	byKey := map[string]Credential{}
	for _, c := range creds {
		byKey[c.Provider+"/"+c.Name] = c
	}

	if c := byKey[providerAWS+"/aws"]; c.KeyID != "AKIA-INT-1" || c.Secret != "SEC-INT-1" || c.Region != "us-west-2" {
		t.Fatalf("unexpected /integrations/aws credential: %+v", c)
	}
	if c := byKey[providerAWS+"/aws-eu"]; c.KeyID != "AKIA-EU-2" || c.Secret != "SEC-EU-2" || c.Region != "eu-central-1" {
		t.Fatalf("unexpected /compute/aws-eu credential: %+v", c)
	}
	if c := byKey[providerGCP+"/gcp"]; c.KeyID != "acme-gcp-prod" || c.Secret != "ya29.int-gcp-oauth-token" || c.Region != "us-central1-b" {
		t.Fatalf("unexpected /integrations/gcp credential: %+v", c)
	}
	if c := byKey[providerDigitalOcean+"/digitalocean"]; c.Secret != "dop_v1_oauth_int_token" {
		t.Fatalf("unexpected /integrations/digitalocean credential: %+v", c)
	}
	if c := byKey[providerDigitalOcean+"/do-backup"]; c.Secret != "do-backup-token" {
		t.Fatalf("unexpected /compute/do-backup credential: %+v", c)
	}
	if c := byKey[providerHetzner+"/hetzner"]; c.Secret != "hz-compute-token" {
		t.Fatalf("unexpected /compute/hetzner credential: %+v", c)
	}
	if c := byKey[providerHetzner+"/integrations/hetzner"]; c.Secret != "hz-int-api-token" {
		t.Fatalf("unexpected coexisting /integrations/hetzner credential: %+v", c)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(fetchedUnrelated) != 0 {
		t.Fatalf("unrelated non-compute integration secrets must not be fetched, got %v", fetchedUnrelated)
	}
}

func TestNewMachineGcpClient_OAuth2AndServiceAccountJSON(t *testing.T) {
	t.Run("oauth2_bearer_token", func(t *testing.T) {
		var mu sync.Mutex
		var gotAuth, gotPath string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotAuth = r.Header.Get("Authorization")
			gotPath = r.URL.Path
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"name": "us-west1", "status": "UP"}},
			})
		}))
		defer srv.Close()

		client, err := newMachineGcpClient("oauth-proj-123", "ya29.static-bearer-token", "us-west1-b", srv.Client())
		if err != nil {
			t.Fatalf("newMachineGcpClient(oauth2): %v", err)
		}
		if client.projectID != "oauth-proj-123" || client.zone != "us-west1-b" {
			t.Fatalf("unexpected client metadata: project=%q zone=%q", client.projectID, client.zone)
		}
		if client.httpClient.Timeout != providerTimeout {
			t.Fatalf("expected bounded timeout %v, got %v", providerTimeout, client.httpClient.Timeout)
		}
		client.baseURL = srv.URL

		if err := client.Cloud().Reachable(context.Background()); err != nil {
			t.Fatalf("Reachable(oauth2): %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if gotAuth != "Bearer ya29.static-bearer-token" {
			t.Fatalf("Authorization header = %q, want Bearer token", gotAuth)
		}
		if gotPath != "/projects/oauth-proj-123/regions" {
			t.Fatalf("request path = %q, want /projects/oauth-proj-123/regions", gotPath)
		}
	})

	t.Run("service_account_json", func(t *testing.T) {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate test rsa key: %v", err)
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{
			Type:  "PRIVATE KEY",
			Bytes: mustPKCS8(t, priv),
		})

		var mu sync.Mutex
		var tokenCalls int
		var gotAuth, gotPath string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/token" {
				mu.Lock()
				tokenCalls++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "sa-exchanged-token",
					"token_type":   "Bearer",
					"expires_in":   3600,
				})
				return
			}
			mu.Lock()
			gotAuth = r.Header.Get("Authorization")
			gotPath = r.URL.Path
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"name": "us-central1", "status": "UP"}},
			})
		}))
		defer srv.Close()

		saBytes, err := json.Marshal(map[string]string{
			"type":         "service_account",
			"project_id":   "sa-proj-456",
			"client_email": "compute@sa-proj-456.iam.gserviceaccount.com",
			"private_key":  string(pemBytes),
			"token_uri":    srv.URL + "/token",
		})
		if err != nil {
			t.Fatalf("marshal sa json: %v", err)
		}

		client, err := newMachineGcpClient("", string(saBytes), "", srv.Client())
		if err != nil {
			t.Fatalf("newMachineGcpClient(sa json): %v", err)
		}
		if client.projectID != "sa-proj-456" || client.zone != "us-central1-a" {
			t.Fatalf("unexpected SA client metadata: project=%q zone=%q", client.projectID, client.zone)
		}
		client.baseURL = srv.URL

		if err := client.Cloud().Reachable(context.Background()); err != nil {
			t.Fatalf("Reachable(sa json): %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if tokenCalls != 1 {
			t.Fatalf("expected 1 JWT token exchange call, got %d", tokenCalls)
		}
		if gotAuth != "Bearer sa-exchanged-token" {
			t.Fatalf("Authorization header = %q, want Bearer sa-exchanged-token", gotAuth)
		}
		if gotPath != "/projects/sa-proj-456/regions" {
			t.Fatalf("request path = %q, want /projects/sa-proj-456/regions", gotPath)
		}
	})

	t.Run("malformed_json_rejected", func(t *testing.T) {
		if _, err := newMachineGcpClient("proj", "{not-valid-sa-json", "us-central1-a", directHTTP()); err == nil {
			t.Fatal("expected error for malformed service account JSON")
		}
	})
}

func mustPKCS8(t *testing.T, key *rsa.PrivateKey) []byte {
	t.Helper()
	b, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	return b
}
