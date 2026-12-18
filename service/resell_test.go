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

	regions, sizes, regOwner, sizeOwner, err := gatherCatalogAcross(context.Background(), []ResellBackend{awsB, gcpB, deadB})
	if err != nil {
		t.Fatalf("partial outage must still return healthy clouds, got error: %v", err)
	}
	if len(regions) != 2 || len(sizes) != 2 {
		t.Fatalf("got %d regions, %d sizes; want 2, 2", len(regions), len(sizes))
	}
	if sizeOwner["p5.48xlarge"] != providerAWS || sizeOwner["a3-highgpu-8g"] != providerGCP {
		t.Fatalf("unexpected sizeOwner map: %+v", sizeOwner)
	}
	if regOwner["us-east-1"] != providerAWS || regOwner["us-central1"] != providerGCP {
		t.Fatalf("unexpected regOwner map: %+v", regOwner)
	}

	// All clouds failing MUST error (never silent empty list).
	if _, _, _, _, err := gatherCatalogAcross(context.Background(), []ResellBackend{deadB}); err == nil {
		t.Fatal("all providers failing must return an error")
	}
}

func TestBackendRoutingAndSlugInference(t *testing.T) {
	backends := []ResellBackend{
		&fakeResell{provider: providerDigitalOcean},
		&fakeResell{provider: providerAWS},
		&fakeResell{provider: providerGCP},
		&fakeResell{provider: providerHetzner},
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
	var sawActions []string
	var terminatedID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml")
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
