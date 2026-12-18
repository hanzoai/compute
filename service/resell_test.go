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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

type fakeResell struct {
	provider string
	regions  []RegionInfo
	sizes    []SizeInfo
	machines []*Machine
	err      error
	launched *CreateMachineSpec
	deleted  []string
}

func (f *fakeResell) Provider() string              { return f.provider }
func (f *fakeResell) Reachable(context.Context) error { return f.err }
func (f *fakeResell) ListRegions(context.Context) ([]RegionInfo, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.regions, nil
}
func (f *fakeResell) ListSizes(context.Context) ([]SizeInfo, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.sizes, nil
}
func (f *fakeResell) ListOrgMachines(_ context.Context, org, _ string) ([]*Machine, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []*Machine
	for _, m := range f.machines {
		if orgFromTag(m.Tag) == org {
			out = append(out, m)
		}
	}
	return out, nil
}
func (f *fakeResell) ListMeteredMachines(context.Context) ([]*Machine, error) {
	return f.machines, f.err
}
func (f *fakeResell) GetOrgMachine(_ context.Context, org, id string) (*Machine, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, m := range f.machines {
		if m.Id == id && orgFromTag(m.Tag) == org {
			return m, nil
		}
	}
	return nil, nil
}
func (f *fakeResell) LaunchOrgMachine(_ context.Context, org, project string, spec *CreateMachineSpec) (*Machine, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.launched = spec
	return &Machine{Id: "new-" + f.provider, Provider: f.provider, Size: spec.InstanceType, Tag: formatCanonicalTags(sanitizeResellTags(org, project, spec))}, nil
}
func (f *fakeResell) DeleteOrgMachine(_ context.Context, _ string, id string) error {
	if f.err != nil {
		return f.err
	}
	f.deleted = append(f.deleted, id)
	return nil
}

func TestAllFourCloudsExposeResellCapability(t *testing.T) {
	t.Cleanup(func() { RegisterCarrier(nil); RegisterCredentials(nil) })
	RegisterCarrier(nil)

	cases := []Credential{
		{Provider: providerDigitalOcean, Secret: "do-tok"},
		{Provider: providerHetzner, Secret: "hz-tok", Region: "ash"},
		{Provider: providerAWS, KeyID: "AKIAEXAMPLE", Secret: "secret", Region: "us-east-1"},
	}
	for _, cred := range cases {
		mc, err := NewMachineClient(cred)
		if err != nil {
			t.Fatalf("NewMachineClient(%s): %v", cred.Provider, err)
		}
		rb, ok := resellFor(mc)
		if !ok {
			t.Fatalf("%s does not implement ResellCapable", cred.Provider)
		}
		if rb.Provider() != cred.Provider {
			t.Fatalf("Provider() = %q, want %q", rb.Provider(), cred.Provider)
		}
	}

	// MachineGcpClient also satisfies ResellCapable directly (OAuth token source
	// requires real SA JSON when constructed via NewMachineClient).
	gcp := MachineGcpClient{httpClient: directHTTP(), projectID: "proj", zone: "us-central1-a"}
	if rb, ok := resellFor(gcp); !ok || rb.Provider() != providerGCP {
		t.Fatalf("Google Cloud does not implement ResellCapable: ok=%v", ok)
	}
}

func TestGatherCatalogAcross_MultiCloudAndPartialFailure(t *testing.T) {
	awsB := &fakeResell{
		provider: providerAWS,
		regions:  []RegionInfo{{Slug: "us-east-1", Name: "US East", Available: true}},
		sizes:    []SizeInfo{{Slug: "p5.48xlarge", PriceHourly: HanzoPrice(55.04, true), Currency: "USD", GPU: &GPUSpec{Count: 8, Model: "H100", Vram: 640, VramUnit: "GiB"}}},
	}
	gcpB := &fakeResell{
		provider: providerGCP,
		regions:  []RegionInfo{{Slug: "us-central1", Name: "Iowa", Available: true}},
		sizes:    []SizeInfo{{Slug: "a3-highgpu-8g", PriceHourly: HanzoPrice(88.49, true), Currency: "USD", GPU: &GPUSpec{Count: 8, Model: "H100", Vram: 640, VramUnit: "GiB"}}},
	}
	deadB := &fakeResell{
		provider: providerDigitalOcean,
		err:      errors.New("401 unauthorized"),
	}

	regions, sizes, regOwner, sizeOwner, err := gatherCatalogAcross(context.Background(), []resellAccount{
		{ResellBackend: awsB, account: "aws-us"},
		{ResellBackend: gcpB, account: "gcp-us"},
		{ResellBackend: deadB, account: "do-down"},
	})
	if err != nil {
		t.Fatalf("partial outage must still return healthy clouds, got error: %v", err)
	}
	if len(regions) != 2 || len(sizes) != 2 {
		t.Fatalf("got %d regions, %d sizes; want 2, 2", len(regions), len(sizes))
	}
	if len(sizeOwner["p5.48xlarge"]) != 1 || sizeOwner["p5.48xlarge"][0] != providerAWS ||
		len(sizeOwner["a3-highgpu-8g"]) != 1 || sizeOwner["a3-highgpu-8g"][0] != providerGCP {
		t.Fatalf("unexpected sizeOwner map: %+v", sizeOwner)
	}
	if len(regOwner["us-east-1"]) != 1 || regOwner["us-east-1"][0] != providerAWS ||
		len(regOwner["us-central1"]) != 1 || regOwner["us-central1"][0] != providerGCP {
		t.Fatalf("unexpected regOwner map: %+v", regOwner)
	}

	// All clouds failing MUST error (never silent empty list).
	if _, _, _, _, err := gatherCatalogAcross(context.Background(), []resellAccount{{ResellBackend: deadB, account: "do-down"}}); err == nil {
		t.Fatal("all providers failing must return an error")
	}
}

func TestBackendRoutingAndSlugInference(t *testing.T) {
	backends := []resellAccount{
		{ResellBackend: &fakeResell{provider: providerDigitalOcean}, account: "do-1"},
		{ResellBackend: &fakeResell{provider: providerAWS}, account: "aws-1"},
		{ResellBackend: &fakeResell{provider: providerGCP}, account: "gcp-1"},
		{ResellBackend: &fakeResell{provider: providerHetzner}, account: "hz-1"},
	}
	for slug, want := range map[string]string{
		"p5.48xlarge":     providerAWS,
		"g6e.xlarge":      providerAWS,
		"t3.medium":       providerAWS,
		"a3-highgpu-8g":   providerGCP,
		"g2-standard-4":   providerGCP,
		"cx22":            providerHetzner,
		"ccx33":           providerHetzner,
		"s-2vcpu-4gb":     providerDigitalOcean,
		"gpu-h100x1-80gb": providerDigitalOcean,
	} {
		got := findBackendForLaunch(backends, slug, "")
		if got == nil || got.Provider() != want {
			t.Fatalf("findBackendForLaunch(%q) = %v, want %q", slug, got, want)
		}
	}

	if got := orderBackendsForID(backends, "i-0123456789abcdef0")[0].Provider(); got != providerAWS {
		t.Fatalf("AWS id routed first to %q, want AWS", got)
	}
	if got := orderBackendsForID(backends, "12345678")[0].Provider(); got != providerDigitalOcean {
		t.Fatalf("numeric id routed first to %q, want DigitalOcean", got)
	}
	if got := orderBackendsForID(backends, "my-gce-vm")[0].Provider(); got != providerGCP {
		t.Fatalf("name id routed first to %q, want Google Cloud", got)
	}
}

func TestSanitizeResellTags_BlocksAttributionSmuggling(t *testing.T) {
	spec := &CreateMachineSpec{
		DisplayName: "box,hanzo-org:victim",
		OS:          "ubuntu:hanzo-org:victim",
		Tags: map[string]string{
			orgTagKey:  "forged",
			"note":     "x,hanzo-org:victim",
			"env:KEY":  "secret",
			"team":     "ml",
			kindTagKey: KindBot,
		},
	}
	tags := sanitizeResellTags("acme", "train", spec)
	canonical := formatCanonicalTags(tags)
	if got := orgFromTag(canonical); got != "acme" {
		t.Fatalf("orgFromTag = %q, want acme (canonical=%q)", got, canonical)
	}
	if got := projectFromTag(canonical); got != "train" {
		t.Fatalf("projectFromTag = %q, want train (canonical=%q)", got, canonical)
	}
	if _, leaked := tags["env:KEY"]; leaked {
		t.Fatal("env: tag must never reach provider resource tags")
	}
	if _, smuggled := tags["note"]; smuggled {
		t.Fatal("comma-smuggled tag must be dropped")
	}
	if tags["team"] != "ml" {
		t.Fatalf("clean tag dropped: %+v", tags)
	}
}

func TestAWSResellBackend_EndToEndMockEC2(t *testing.T) {
	var mu sync.Mutex
	var sawActions []string
	var terminatedID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(body, "Action=DescribeRegions"):
			sawActions = append(sawActions, "DescribeRegions")
			_, _ = w.Write([]byte(`<DescribeRegionsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
				<regionInfo>
					<item><regionName>us-east-1</regionName><optInStatus>opt-in-not-required</optInStatus></item>
					<item><regionName>us-west-2</regionName><optInStatus>opt-in-not-required</optInStatus></item>
				</regionInfo>
			</DescribeRegionsResponse>`))
		case strings.Contains(body, "Action=DescribeImages"):
			sawActions = append(sawActions, "DescribeImages")
			_, _ = w.Write([]byte(`<DescribeImagesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
				<imagesSet>
					<item><imageId>ami-0ubuntu2404</imageId><creationDate>2026-12-01T00:00:00.000Z</creationDate></item>
				</imagesSet>
			</DescribeImagesResponse>`))
		case strings.Contains(body, "Action=RunInstances"):
			sawActions = append(sawActions, "RunInstances")
			_, _ = w.Write([]byte(`<RunInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
				<instancesSet>
					<item>
						<instanceId>i-0hanzo999</instanceId>
						<instanceType>g6e.xlarge</instanceType>
						<imageId>ami-0ubuntu2404</imageId>
						<instanceState><name>pending</name></instanceState>
						<placement><availabilityZone>us-east-1a</availabilityZone></placement>
						<tagSet>
							<item><key>hanzo-org</key><value>acme</value></item>
							<item><key>hanzo-project</key><value>train</value></item>
							<item><key>Name</key><value>l40s-box</value></item>
						</tagSet>
					</item>
				</instancesSet>
			</RunInstancesResponse>`))
		case strings.Contains(body, "Action=DescribeInstances"):
			sawActions = append(sawActions, "DescribeInstances")
			_, _ = w.Write([]byte(`<DescribeInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
				<reservationSet>
					<item><instancesSet>
						<item>
							<instanceId>i-0hanzo999</instanceId>
							<instanceType>g6e.xlarge</instanceType>
							<instanceState><name>running</name></instanceState>
							<placement><availabilityZone>us-east-1a</availabilityZone></placement>
							<tagSet>
								<item><key>hanzo-org</key><value>acme</value></item>
								<item><key>hanzo-project</key><value>train</value></item>
							</tagSet>
						</item>
						<item>
							<instanceId>i-0eksworker</instanceId>
							<instanceType>m7i.xlarge</instanceType>
							<instanceState><name>running</name></instanceState>
							<placement><availabilityZone>us-east-1a</availabilityZone></placement>
							<tagSet>
								<item><key>hanzo-org</key><value>acme</value></item>
								<item><key>eks:cluster-name</key><value>prod-eks</value></item>
							</tagSet>
						</item>
					</instancesSet></item>
				</reservationSet>
			</DescribeInstancesResponse>`))
		case strings.Contains(body, "Action=TerminateInstances"):
			sawActions = append(sawActions, "TerminateInstances")
			if strings.Contains(body, "i-0hanzo999") {
				terminatedID = "i-0hanzo999"
			}
			_, _ = w.Write([]byte(`<TerminateInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><instancesSet/></TerminateInstancesResponse>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	ec2Client, err := buildEC2Client("AKIA", "SECRET", "us-east-1", srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("buildEC2Client: %v", err)
	}
	backend := MachineAwsClient{
		Client:          ec2Client,
		region:          "us-east-1",
		accessKeyID:     "AKIA",
		accessKeySecret: "SECRET",
		httpClient:      srv.Client(),
		endpointURL:     srv.URL,
	}.Resell()

	ctx := context.Background()
	if err := backend.Reachable(ctx); err != nil {
		t.Fatalf("Reachable: %v", err)
	}
	regions, err := backend.ListRegions(ctx)
	if err != nil || len(regions) != 2 {
		t.Fatalf("ListRegions: regions=%v err=%v", regions, err)
	}
	sizes, err := backend.ListSizes(ctx)
	if err != nil || len(sizes) < 20 {
		t.Fatalf("ListSizes: len=%d err=%v", len(sizes), err)
	}
	var foundH100 bool
	for _, s := range sizes {
		if s.PriceHourly <= 0 || s.PriceMonthly <= 0 {
			t.Fatalf("AWS size %q missing positive resale price: %+v", s.Slug, s)
		}
		if s.Slug == "p5.48xlarge" && s.GPU != nil && s.GPU.Model == "H100" && s.GPU.Count == 8 {
			foundH100 = true
		}
	}
	if !foundH100 {
		t.Fatal("AWS catalog missing p5.48xlarge H100 SKU")
	}

	launched, err := backend.LaunchOrgMachine(ctx, "acme", "train", &CreateMachineSpec{
		Name:         "l40s-box",
		DisplayName:  "l40s-box",
		InstanceType: "g6e.xlarge",
		Region:       "us-east-1",
	})
	if err != nil {
		t.Fatalf("LaunchOrgMachine: %v", err)
	}
	if launched.Id != "i-0hanzo999" || orgFromTag(launched.Tag) != "acme" || projectFromTag(launched.Tag) != "train" {
		t.Fatalf("unexpected launched AWS machine: %+v", launched)
	}

	// Metered list MUST exclude EKS worker i-0eksworker.
	metered, err := backend.ListMeteredMachines(ctx)
	if err != nil {
		t.Fatalf("ListMeteredMachines: %v", err)
	}
	if len(metered) != 1 || metered[0].Id != "i-0hanzo999" {
		t.Fatalf("ListMeteredMachines must exclude EKS workers, got %+v", metered)
	}

	// Cross-tenant isolation: another org must NOT see or delete i-0hanzo999.
	if m, err := backend.GetOrgMachine(ctx, "other-org", "i-0hanzo999"); err != nil || m != nil {
		t.Fatalf("cross-tenant leak on AWS GetOrgMachine: m=%+v err=%v", m, err)
	}
	if err := backend.DeleteOrgMachine(ctx, "other-org", "i-0hanzo999"); err == nil {
		t.Fatal("cross-tenant AWS DeleteOrgMachine must fail")
	}

	// Owning org delete succeeds.
	if err := backend.DeleteOrgMachine(ctx, "acme", "i-0hanzo999"); err != nil {
		t.Fatalf("DeleteOrgMachine(acme): %v", err)
	}
	if terminatedID != "i-0hanzo999" {
		t.Fatalf("expected TerminateInstances for i-0hanzo999, got %q (actions=%v)", terminatedID, sawActions)
	}
}

func TestGCPResellBackend_EndToEndMockGCE(t *testing.T) {
	var createdBody map[string]any
	var deletedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/regions"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "us-central1", "description": "us-central1", "status": "UP"},
					{"name": "europe-west4", "description": "europe-west4", "status": "UP"},
				},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/instances"):
			_ = json.NewDecoder(r.Body).Decode(&createdBody)
			_ = json.NewEncoder(w).Encode(map[string]any{"targetId": "999001"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/aggregated/instances"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/us-central1-a": map[string]any{
						"instances": []map[string]any{
							{
								"name":        "a3-train-1",
								"id":          "999001",
								"zone":        "https://compute.googleapis.com/compute/v1/projects/p/zones/us-central1-a",
								"machineType": "https://compute.googleapis.com/compute/v1/projects/p/zones/us-central1-a/machineTypes/a3-highgpu-8g",
								"status":      "RUNNING",
								"labels":      map[string]string{"hanzo-org": "acme", "hanzo-project": "ai"},
							},
							{
								"name":        "gke-pool-node-1",
								"id":          "999002",
								"zone":        "https://compute.googleapis.com/compute/v1/projects/p/zones/us-central1-a",
								"machineType": "https://compute.googleapis.com/compute/v1/projects/p/zones/us-central1-a/machineTypes/n2-standard-4",
								"status":      "RUNNING",
								"labels":      map[string]string{"hanzo-org": "acme", "goog-gke-node": "true"},
							},
						},
					},
				},
			})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/instances/"):
			deletedPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	backend := MachineGcpClient{
		httpClient: srv.Client(),
		projectID:  "hanzo-prod",
		zone:       "us-central1-a",
		baseURL:    srv.URL,
	}.Resell()

	ctx := context.Background()
	if err := backend.Reachable(ctx); err != nil {
		t.Fatalf("GCP Reachable: %v", err)
	}
	sizes, err := backend.ListSizes(ctx)
	if err != nil || len(sizes) < 15 {
		t.Fatalf("GCP ListSizes: len=%d err=%v", len(sizes), err)
	}
	launched, err := backend.LaunchOrgMachine(ctx, "acme", "ai", &CreateMachineSpec{
		Name:         "a3-train-1",
		DisplayName:  "a3-train-1",
		InstanceType: "a3-highgpu-8g",
		Region:       "us-central1",
	})
	if err != nil {
		t.Fatalf("GCP LaunchOrgMachine: %v", err)
	}
	if launched.Id != "a3-train-1" || orgFromTag(launched.Tag) != "acme" {
		t.Fatalf("unexpected GCP launched machine: %+v", launched)
	}
	if sched, ok := createdBody["scheduling"].(map[string]any); !ok || sched["onHostMaintenance"] != "TERMINATE" {
		t.Fatalf("GPU GCP launch must set onHostMaintenance=TERMINATE, got %+v", createdBody["scheduling"])
	}

	// Metered list excludes GKE worker node.
	metered, err := backend.ListMeteredMachines(ctx)
	if err != nil {
		t.Fatalf("GCP ListMeteredMachines: %v", err)
	}
	if len(metered) != 1 || metered[0].Id != "a3-train-1" {
		t.Fatalf("GCP ListMeteredMachines must exclude GKE workers, got %+v", metered)
	}

	// Cross-tenant isolation.
	if m, err := backend.GetOrgMachine(ctx, "other-org", "a3-train-1"); err != nil || m != nil {
		t.Fatalf("GCP cross-tenant leak: m=%+v err=%v", m, err)
	}
	if err := backend.DeleteOrgMachine(ctx, "acme", "a3-train-1"); err != nil {
		t.Fatalf("GCP DeleteOrgMachine: %v", err)
	}
	if !strings.HasSuffix(deletedPath, "/zones/us-central1-a/instances/a3-train-1") {
		t.Fatalf("unexpected GCP delete path: %q", deletedPath)
	}
}

func TestHetznerResellBackend_EndToEndMockHCloud(t *testing.T) {
	var deleted bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/locations":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"locations": []map[string]any{
					{"id": 1, "name": "ash", "description": "Ashburn, VA", "city": "Ashburn"},
					{"id": 2, "name": "fsn1", "description": "Falkenstein DC Park 1", "city": "Falkenstein"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/server_types":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"server_types": []map[string]any{
					{
						"id": 1, "name": "ccx13", "cores": 2, "memory": 8, "disk": 80,
						"prices": []map[string]any{
							{"location": "ash", "price_hourly": map[string]string{"net": "0.02"}, "price_monthly": map[string]string{"net": "12.49"}},
						},
					},
					{
						"id": 2, "name": "old-cx11", "cores": 1, "memory": 2, "disk": 20,
						"deprecation": map[string]string{"announced": "2024-01-01T00:00:00Z", "unavailable_after": "2024-06-01T00:00:00Z"},
						"prices": []map[string]any{
							{"location": "fsn1", "price_hourly": map[string]string{"net": "0.01"}, "price_monthly": map[string]string{"net": "4.00"}},
						},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/servers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"server": map[string]any{
					"id": 4242, "name": "hz-box", "status": "initializing",
					"labels":      map[string]string{"hanzo-org": "acme", "hanzo-project": "web"},
					"server_type": map[string]any{"name": "ccx13", "cores": 2, "memory": 8},
					"datacenter":  map[string]any{"name": "ash-dc1", "location": map[string]any{"name": "ash"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/servers/4242":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"server": map[string]any{
					"id": 4242, "name": "hz-box", "status": "running",
					"labels":      map[string]string{"hanzo-org": "acme"},
					"server_type": map[string]any{"name": "ccx13", "cores": 2, "memory": 8},
					"datacenter":  map[string]any{"name": "ash-dc1", "location": map[string]any{"name": "ash"}},
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/servers/4242":
			deleted = true
			_ = json.NewEncoder(w).Encode(map[string]any{"action": map[string]any{"id": 1, "status": "success"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	hc := hcloud.NewClient(hcloud.WithEndpoint(srv.URL), hcloud.WithHTTPClient(srv.Client()), hcloud.WithToken("test"))
	backend := MachineHetznerClient{Client: hc, region: "ash"}.Resell()

	ctx := context.Background()
	if err := backend.Reachable(ctx); err != nil {
		t.Fatalf("Hetzner Reachable: %v", err)
	}
	sizes, err := backend.ListSizes(ctx)
	if err != nil {
		t.Fatalf("Hetzner ListSizes: %v", err)
	}
	if len(sizes) != 1 || sizes[0].Slug != "ccx13" || sizes[0].PriceHourly <= 0.02*hetznerEURToUSD {
		t.Fatalf("unexpected Hetzner sizes (deprecated must be excluded, markup applied): %+v", sizes)
	}
	m, err := backend.LaunchOrgMachine(ctx, "acme", "web", &CreateMachineSpec{
		Name:         "hz-box",
		DisplayName:  "hz-box",
		InstanceType: "ccx13",
		Region:       "ash",
	})
	if err != nil || m.Id != "4242" || orgFromTag(m.Tag) != "acme" {
		t.Fatalf("Hetzner LaunchOrgMachine: m=%+v err=%v", m, err)
	}
	if other, err := backend.GetOrgMachine(ctx, "other-org", "4242"); err != nil || other != nil {
		t.Fatalf("Hetzner cross-tenant leak: m=%+v err=%v", other, err)
	}
	if err := backend.DeleteOrgMachine(ctx, "acme", "4242"); err != nil || !deleted {
		t.Fatalf("Hetzner DeleteOrgMachine: deleted=%v err=%v", deleted, err)
	}
}

func TestGatherCatalogAcross_MultiAccountRegionUnion(t *testing.T) {
	awsUS := &fakeResell{
		provider: providerAWS,
		regions:  []RegionInfo{{Slug: "us-east-1", Name: "US East", Available: true, Sizes: []string{"p5.48xlarge"}}},
		sizes:    []SizeInfo{{Slug: "p5.48xlarge", Available: true, Regions: []string{"us-east-1"}, PriceHourly: HanzoPrice(55.04, true), Currency: "USD"}},
	}
	awsEU := &fakeResell{
		provider: providerAWS,
		regions: []RegionInfo{
			{Slug: "us-east-1", Name: "US East", Available: true, Sizes: []string{"g6e.xlarge"}},
			{Slug: "eu-central-1", Name: "Frankfurt", Available: true, Sizes: []string{"p5.48xlarge"}},
		},
		sizes: []SizeInfo{
			{Slug: "p5.48xlarge", Available: true, Regions: []string{"eu-central-1"}, PriceHourly: HanzoPrice(55.04, true), Currency: "USD"},
			{Slug: "g6e.xlarge", Available: true, Regions: []string{"us-east-1", "eu-central-1"}, PriceHourly: HanzoPrice(1.861, true), Currency: "USD"},
		},
	}

	regions, sizes, _, _, err := gatherCatalogAcross(context.Background(), []resellAccount{
		{ResellBackend: awsUS, account: "aws-us", region: "us-east-1"},
		{ResellBackend: awsEU, account: "aws-eu", region: "eu-central-1"},
	})
	if err != nil {
		t.Fatalf("gatherCatalogAcross: %v", err)
	}
	if len(regions) != 2 || len(sizes) != 2 {
		t.Fatalf("got %d regions, %d sizes; want 2, 2", len(regions), len(sizes))
	}
	for _, s := range sizes {
		if s.Slug == "p5.48xlarge" {
			if len(s.Regions) != 2 || s.Regions[0] != "eu-central-1" || s.Regions[1] != "us-east-1" {
				t.Fatalf("multi-account size regions must union, got %v", s.Regions)
			}
		}
	}
	for _, r := range regions {
		if r.Slug == "us-east-1" {
			if len(r.Sizes) != 2 || r.Sizes[0] != "g6e.xlarge" || r.Sizes[1] != "p5.48xlarge" {
				t.Fatalf("multi-account region sizes must union, got %v", r.Sizes)
			}
		}
	}
}

func TestCandidateBackendsForLaunch_RegionAffinityAndCrossAccountFailover(t *testing.T) {
	awsUS := &fakeResell{provider: providerAWS}
	awsEU := &fakeResell{provider: providerAWS}
	awsBackup := &fakeResell{provider: providerAWS}
	gcpUS := &fakeResell{provider: providerGCP}

	accounts := []resellAccount{
		{ResellBackend: awsUS, account: "aws-us", region: "us-east-1"},
		{ResellBackend: awsEU, account: "aws-eu", region: "eu-central-1"},
		{ResellBackend: awsBackup, account: "aws-backup", region: "us-west-2"},
		{ResellBackend: gcpUS, account: "gcp-us", region: "us-central1"},
	}

	cands := candidateBackendsForLaunch(accounts, "p5.48xlarge", "eu-central-1")
	if len(cands) != 3 {
		t.Fatalf("want all 3 AWS accounts as candidates for failover, got %d", len(cands))
	}
	if cands[0].account != "aws-eu" {
		t.Fatalf("region-matched account must come first: got %q, want aws-eu", cands[0].account)
	}
	if cands[1].account != "aws-us" || cands[2].account != "aws-backup" {
		t.Fatalf("remaining AWS accounts must follow as failover targets, got [%s, %s]", cands[1].account, cands[2].account)
	}
}

func TestCloudProviders_MultiAccountCarriedPlatformProviders(t *testing.T) {
	t.Cleanup(func() { RegisterCarrier(nil); RegisterCredentials(nil) })
	t.Setenv("PLATFORM_PROVIDERS", "DigitalOcean/primary, DigitalOcean/backup, Hetzner/eu, Hetzner/us")
	RegisterCarrier(func(Credential) (*http.Client, error) { return directHTTP(), nil })
	RegisterCredentials(func() []Credential {
		return []Credential{
			{Provider: providerAWS, Name: "aws-us", KeyID: "k1", Secret: "s1", Region: "us-east-1"},
			{Provider: providerAWS, Name: "aws-eu", KeyID: "k2", Secret: "s2", Region: "eu-central-1"},
			{Provider: providerDigitalOcean, Name: "primary", Secret: "do-dup"}, // deduped against PLATFORM_PROVIDERS
		}
	})

	got := cloudProviders()
	if len(got) != 6 {
		t.Fatalf("want 6 distinct (provider, account) entries across AWS(2)+DO(2)+Hetzner(2), got %d: %+v", len(got), got)
	}
	seen := map[string]bool{}
	for _, p := range got {
		seen[p.provider+"/"+p.name] = true
	}
	for _, want := range []string{"AWS/aws-us", "AWS/aws-eu", "DigitalOcean/primary", "DigitalOcean/backup", "Hetzner/eu", "Hetzner/us"} {
		if !seen[want] {
			t.Fatalf("missing expected account %q in %+v", want, got)
		}
	}
}

func TestAWSResellBackend_MultiRegionListGetDeleteAndPartialOutage(t *testing.T) {
	var mu sync.Mutex
	var terminatedRegion string
	var terminatedID string

	extractSigV4Region := func(auth string) string {
		// Authorization: AWS4-HMAC-SHA256 Credential=AKIA/20261218/<region>/ec2/aws4_request, ...
		_, after, ok := strings.Cut(auth, "Credential=")
		if !ok {
			return ""
		}
		cred, _, _ := strings.Cut(after, ",")
		parts := strings.Split(cred, "/")
		if len(parts) >= 3 {
			return parts[2]
		}
		return ""
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		region := extractSigV4Region(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/xml")
		switch {
		case strings.Contains(body, "Action=DescribeRegions"):
			_, _ = w.Write([]byte(`<DescribeRegionsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
				<regionInfo>
					<item><regionName>us-east-1</regionName></item>
					<item><regionName>us-west-2</regionName></item>
					<item><regionName>eu-central-1</regionName></item>
				</regionInfo>
			</DescribeRegionsResponse>`))
		case strings.Contains(body, "Action=DescribeInstances"):
			switch region {
			case "eu-central-1":
				// Simulate one degraded AWS region; healthy regions MUST still succeed.
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`<Response><Errors><Error><Code>ServiceUnavailable</Code></Error></Errors></Response>`))
			case "us-east-1":
				if strings.Contains(body, "InstanceId.1=i-0westgpu") {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`<Response><Errors><Error><Code>InvalidInstanceID.NotFound</Code></Error></Errors></Response>`))
					return
				}
				_, _ = w.Write([]byte(`<DescribeInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
					<reservationSet><item><instancesSet>
						<item>
							<instanceId>i-0eastcpu</instanceId>
							<instanceType>m7i.xlarge</instanceType>
							<instanceState><name>running</name></instanceState>
							<placement><availabilityZone>us-east-1a</availabilityZone></placement>
							<tagSet><item><key>hanzo-org</key><value>acme</value></item></tagSet>
						</item>
					</instancesSet></item></reservationSet>
				</DescribeInstancesResponse>`))
			case "us-west-2":
				_, _ = w.Write([]byte(`<DescribeInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
					<reservationSet><item><instancesSet>
						<item>
							<instanceId>i-0westgpu</instanceId>
							<instanceType>p5.48xlarge</instanceType>
							<instanceState><name>running</name></instanceState>
							<placement><availabilityZone>us-west-2b</availabilityZone></placement>
							<tagSet><item><key>hanzo-org</key><value>acme</value></item></tagSet>
						</item>
					</instancesSet></item></reservationSet>
				</DescribeInstancesResponse>`))
			}
		case strings.Contains(body, "Action=TerminateInstances"):
			mu.Lock()
			terminatedRegion = region
			if strings.Contains(body, "i-0westgpu") {
				terminatedID = "i-0westgpu"
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`<TerminateInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><instancesSet/></TerminateInstancesResponse>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	ec2Client, err := buildEC2Client("AKIA", "SECRET", "us-east-1", srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("buildEC2Client: %v", err)
	}
	backend := MachineAwsClient{
		Client:          ec2Client,
		region:          "us-east-1",
		accessKeyID:     "AKIA",
		accessKeySecret: "SECRET",
		httpClient:      srv.Client(),
		endpointURL:     srv.URL,
	}.Resell()

	ctx := context.Background()
	list, err := backend.ListOrgMachines(ctx, "acme", "")
	if err != nil {
		t.Fatalf("multi-region ListOrgMachines failed despite 2/3 healthy regions: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("want 2 instances across us-east-1 + us-west-2, got %d: %+v", len(list), list)
	}

	got, err := backend.GetOrgMachine(ctx, "acme", "i-0westgpu")
	if err != nil || got == nil || got.Region != "us-west-2" {
		t.Fatalf("multi-region GetOrgMachine(us-west-2) = %+v, err=%v", got, err)
	}

	if err := backend.DeleteOrgMachine(ctx, "acme", "i-0westgpu"); err != nil {
		t.Fatalf("multi-region DeleteOrgMachine(us-west-2): %v", err)
	}
	mu.Lock()
	gotReg, gotID := terminatedRegion, terminatedID
	mu.Unlock()
	if gotID != "i-0westgpu" || gotReg != "us-west-2" {
		t.Fatalf("TerminateInstances routed to region=%q id=%q, want region=us-west-2 id=i-0westgpu", gotReg, gotID)
	}
}

func TestLaunchOrgMachine_MultiAccountAutomaticFailover(t *testing.T) {
	t.Cleanup(func() {
		RegisterCarrier(nil)
		RegisterCredentials(nil)
	})
	t.Setenv("PLATFORM_PROVIDERS", "DigitalOcean/primary,DigitalOcean/backup")
	RegisterCredentials(nil)

	var mu sync.Mutex
	var primaryCalls, backupCalls int

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		primaryCalls++
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"id":"service_unavailable","message":"capacity exhausted"}`))
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		backupCalls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/account") {
			_, _ = w.Write([]byte(`{"account":{"status":"active"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"droplet":{"id":9001,"name":"failover-box","status":"active","size_slug":"s-2vcpu-4gb","region":{"slug":"nyc3"},"tags":["hanzo-org:acme","managed-by:hanzo-visor"]}}`))
	}))
	defer backupSrv.Close()

	// Rewrite requests per carried account to prove real LaunchOrgMachine and
	// ResellProviderStatus end-to-end across 2 DigitalOcean accounts.
	RegisterCarrier(func(c Credential) (*http.Client, error) {
		target := backupSrv.URL
		if c.Name == "primary" {
			target = primarySrv.URL
		}
		return &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				cloned := req.Clone(req.Context())
				cloned.URL.Scheme = "http"
				cloned.URL.Host = strings.TrimPrefix(target, "http://")
				return http.DefaultTransport.RoundTrip(cloned)
			}),
		}, nil
	})

	// ResellProviderStatus reports primary degraded AND backup healthy.
	statuses := ResellProviderStatus(context.Background())
	if len(statuses) != 2 {
		t.Fatalf("want 2 ResellProviderStatus entries, got %d: %+v", len(statuses), statuses)
	}
	if statuses[0].Account != "primary" || statuses[0].OK {
		t.Fatalf("expected primary degraded, got %+v", statuses[0])
	}
	if statuses[1].Account != "backup" || !statuses[1].OK {
		t.Fatalf("expected backup healthy, got %+v", statuses[1])
	}

	// LaunchOrgMachine tries primary first, fails over to backup, succeeds once.
	m, err := LaunchOrgMachine("acme", "web", &CreateMachineSpec{
		Name:         "failover-box",
		DisplayName:  "failover-box",
		InstanceType: "s-2vcpu-4gb",
		Region:       "nyc3",
	})
	if err != nil {
		t.Fatalf("LaunchOrgMachine failover failed: %v", err)
	}
	if m == nil || m.Id != "9001" || m.Provider != providerDigitalOcean {
		t.Fatalf("unexpected failover machine: %+v", m)
	}
	mu.Lock()
	pc, bc := primaryCalls, backupCalls
	mu.Unlock()
	if pc < 2 || bc < 2 {
		t.Fatalf("expected both primary and backup to receive probe+launch calls, got primary=%d backup=%d", pc, bc)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
