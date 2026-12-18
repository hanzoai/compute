// Copyright 2024 Hanzo Industries Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" basis,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	computeBaseURL = "https://compute.googleapis.com/compute/v1"
	computeScope   = "https://www.googleapis.com/auth/compute"
)

type MachineGcpClient struct {
	httpClient *http.Client
	projectID  string
	zone       string
	baseURL    string
}

func (client MachineGcpClient) apiBase() string {
	if client.baseURL != "" {
		return strings.TrimRight(client.baseURL, "/")
	}
	return computeBaseURL
}

// computeInstance is the subset of the compute REST instance resource this
// adapter maps. JSON over HTTP — no SDK, no gRPC.
type computeInstance struct {
	Name               string                `json:"name"`
	Id                 string                `json:"id"`
	CreationTimestamp  string                `json:"creationTimestamp"`
	LastStartTimestamp string                `json:"lastStartTimestamp"`
	Zone               string                `json:"zone"`
	MachineType        string                `json:"machineType"`
	Status             string                `json:"status"`
	SourceMachineImage string                `json:"sourceMachineImage"`
	CpuPlatform        string                `json:"cpuPlatform"`
	Labels             map[string]string     `json:"labels"`
	Disks              []computeDisk         `json:"disks"`
	NetworkInterfaces  []computeNetworkIface `json:"networkInterfaces"`
}

type computeDisk struct {
	GuestOsFeatures []computeGuestOsFeature `json:"guestOsFeatures"`
}

type computeGuestOsFeature struct {
	Type string `json:"type"`
}

type computeNetworkIface struct {
	NetworkIP     string                `json:"networkIP"`
	AccessConfigs []computeAccessConfig `json:"accessConfigs"`
}

type computeAccessConfig struct {
	NatIP string `json:"natIP"`
}

type computeInstanceList struct {
	Items []computeInstance `json:"items"`
}

// tokenSource returns an OAuth2 token source over pure HTTP token exchange:
// the service-account JSON when supplied, else Application Default Credentials
// (in-cluster workload identity). No gRPC is involved.
func gcpTokenSource(ctx context.Context, credentialsJSON string) (oauth2.TokenSource, error) {
	if credentialsJSON != "" {
		cfg, err := google.JWTConfigFromJSON([]byte(credentialsJSON), computeScope)
		if err != nil {
			return nil, err
		}
		return cfg.TokenSource(ctx), nil
	}
	return google.DefaultTokenSource(ctx, computeScope)
}

func newMachineGcpClient(projectID string, credentialsJSON string, zone string, hc *http.Client) (MachineGcpClient, error) {
	if zone == "" {
		zone = "us-central1-a"
	}
	if hc == nil {
		hc = directHTTP()
	}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, hc)
	ts, err := gcpTokenSource(ctx, credentialsJSON)
	if err != nil {
		return MachineGcpClient{}, err
	}
	oc := oauth2.NewClient(ctx, ts)
	oc.Timeout = providerTimeout
	return MachineGcpClient{httpClient: oc, projectID: projectID, zone: zone}, nil
}

// do issues an authenticated JSON request (optional body) and decodes a 2xx
// body into out (out may be nil). A non-2xx response is a hard error with a
// bounded body.
func (client MachineGcpClient) do(ctx context.Context, method string, endpoint string, out any) error {
	return client.doJSON(ctx, method, endpoint, nil, out)
}

func (client MachineGcpClient) doJSON(ctx context.Context, method string, endpoint string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("compute API %s %s: %s", method, resp.Status, string(raw))
	}

	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (client MachineGcpClient) instancesURL() string {
	return client.instancesURLForZone(client.zone)
}

func (client MachineGcpClient) instancesURLForZone(zone string) string {
	if zone == "" {
		zone = client.zone
	}
	if zone == "" {
		zone = "us-central1-a"
	}
	return fmt.Sprintf("%s/projects/%s/zones/%s/instances", client.apiBase(), url.PathEscape(client.projectID), url.PathEscape(zone))
}

func getMachineFromComputeInstance(instance *computeInstance) *Machine {
	machine := &Machine{
		Name:        instance.Name,
		Id:          instance.Id,
		CreatedTime: getLocalTimestamp(instance.CreationTimestamp),
		UpdatedTime: getLocalTimestamp(instance.LastStartTimestamp),
		DisplayName: instance.Name,
		Zone:        instance.Zone,
		Type:        instance.MachineType,
		State:       instance.Status,
		Image:       instance.SourceMachineImage,
		CpuSize:     instance.CpuPlatform,
	}

	if len(instance.Disks) > 0 && len(instance.Disks[0].GuestOsFeatures) > 0 {
		machine.Os = instance.Disks[0].GuestOsFeatures[0].Type
	}

	for key, value := range instance.Labels {
		machine.Tag += fmt.Sprintf("%s=%s,", key, value)
	}

	if len(instance.NetworkInterfaces) > 0 {
		if len(instance.NetworkInterfaces[0].AccessConfigs) > 0 {
			machine.PublicIp = instance.NetworkInterfaces[0].AccessConfigs[0].NatIP
		}
		machine.PrivateIp = instance.NetworkInterfaces[0].NetworkIP
	}

	return machine
}

func (client MachineGcpClient) GetMachines() ([]*Machine, error) {
	ctx := context.Background()
	endpoint := fmt.Sprintf("%s?maxResults=100", client.instancesURL())

	var list computeInstanceList
	if err := client.do(ctx, http.MethodGet, endpoint, &list); err != nil {
		return nil, err
	}

	machines := []*Machine{}
	for i := range list.Items {
		machines = append(machines, getMachineFromComputeInstance(&list.Items[i]))
	}

	return machines, nil
}

func (client MachineGcpClient) GetMachine(name string) (*Machine, error) {
	ctx := context.Background()
	endpoint := fmt.Sprintf("%s/%s", client.instancesURL(), url.PathEscape(name))

	var instance computeInstance
	if err := client.do(ctx, http.MethodGet, endpoint, &instance); err != nil {
		return nil, err
	}

	return getMachineFromComputeInstance(&instance), nil
}

func (client MachineGcpClient) UpdateMachineState(name string, state string) (bool, string, error) {
	machine, err := client.GetMachine(name)
	if err != nil {
		return false, "", err
	}

	if machine == nil {
		return false, fmt.Sprintf("Instance: [%s] is not found", name), nil
	}

	var action string
	switch state {
	case "Running":
		action = "start"
	case "Stopped":
		action = "stop"
	default:
		return false, fmt.Sprintf("Unsupported state: %s", state), nil
	}

	ctx := context.Background()
	endpoint := fmt.Sprintf("%s/%s/%s", client.instancesURL(), url.PathEscape(name), action)
	if err := client.do(ctx, http.MethodPost, endpoint, nil); err != nil {
		return false, "", err
	}

	return true, fmt.Sprintf("Instance: [%s]'s state has been successfully updated to: [%s]", name, state), nil
}

func gcpResolveZone(specRegion, defaultZone string) string {
	r := strings.TrimSpace(specRegion)
	if r != "" {
		// Regions have two dashes (e.g. "us-central1"), zones have three ("us-central1-a").
		if strings.Count(r, "-") == 1 {
			return r + "-a"
		}
		return r
	}
	if defaultZone != "" {
		return defaultZone
	}
	return "us-central1-a"
}

func gcpSanitizeLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 63; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func gcpInstanceName(spec *CreateMachineSpec) string {
	raw := strings.TrimSpace(spec.Name)
	if raw == "" {
		raw = strings.TrimSpace(spec.DisplayName)
	}
	if raw == "" {
		raw = "hanzo-vm"
	}
	name := strings.ToLower(raw)
	var b strings.Builder
	for i := 0; i < len(name) && b.Len() < 62; i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" || res[0] < 'a' || res[0] > 'z' {
		res = "h-" + res
	}
	return res
}

func (client MachineGcpClient) CreateMachine(spec *CreateMachineSpec) (*Machine, error) {
	return client.createMachineCtx(context.Background(), spec)
}

func (client MachineGcpClient) createMachineCtx(ctx context.Context, spec *CreateMachineSpec) (*Machine, error) {
	if spec == nil {
		return nil, fmt.Errorf("spec is required")
	}
	zone := gcpResolveZone(spec.Region, client.zone)
	machineType := strings.TrimSpace(spec.InstanceType)
	if machineType == "" {
		machineType = "e2-standard-2"
	}
	sourceImage := strings.TrimSpace(spec.ImageID)
	if sourceImage == "" {
		sourceImage = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64"
	}
	name := gcpInstanceName(spec)

	labels := map[string]string{
		"managed-by": "hanzo-visor",
	}
	for k, v := range spec.Tags {
		if strings.HasPrefix(k, "env:") {
			continue
		}
		lk := gcpSanitizeLabel(k)
		lv := gcpSanitizeLabel(v)
		if lk != "" {
			labels[lk] = lv
		}
	}

	payload := map[string]any{
		"name":        name,
		"machineType": fmt.Sprintf("zones/%s/machineTypes/%s", zone, machineType),
		"disks": []map[string]any{
			{
				"boot":       true,
				"autoDelete": true,
				"initializeParams": map[string]any{
					"sourceImage": sourceImage,
				},
			},
		},
		"networkInterfaces": []map[string]any{
			{
				"network": "global/networks/default",
				"accessConfigs": []map[string]any{
					{
						"name": "External NAT",
						"type": "ONE_TO_ONE_NAT",
					},
				},
			},
		},
		"labels": labels,
	}

	// GPU-backed GCE families (a2/a3/g2) require TERMINATE host maintenance.
	if isGCPGPUSlug(machineType) {
		payload["scheduling"] = map[string]any{
			"onHostMaintenance": "TERMINATE",
			"automaticRestart":  true,
		}
	}

	if ud := buildBotUserData(spec); ud != "" {
		payload["metadata"] = map[string]any{
			"items": []map[string]string{
				{"key": "startup-script", "value": ud},
			},
		}
	}

	endpoint := client.instancesURLForZone(zone)
	var op struct {
		TargetId string `json:"targetId"`
	}
	if err := client.doJSON(ctx, http.MethodPost, endpoint, payload, &op); err != nil {
		return nil, fmt.Errorf("create GCP instance %s: %w", name, err)
	}

	region := zone
	if idx := strings.LastIndex(zone, "-"); idx > 0 {
		region = zone[:idx]
	}
	return &Machine{
		Name:        name,
		Id:          name,
		DisplayName: spec.DisplayName,
		Region:      region,
		Zone:        zone,
		Size:        machineType,
		Type:        machineType,
		State:       "Starting",
		Image:       sourceImage,
		Tag:         formatCanonicalTags(labels),
	}, nil
}

func (client MachineGcpClient) DeleteMachine(ctx context.Context, zone, name string) error {
	endpoint := fmt.Sprintf("%s/%s", client.instancesURLForZone(zone), url.PathEscape(name))
	return client.do(ctx, http.MethodDelete, endpoint, nil)
}
