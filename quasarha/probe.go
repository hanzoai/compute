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

package quasarha

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

type probeStatus struct {
	Status string `json:"status"`
	Leader bool   `json:"leader"`
	Node   string `json:"node"`
	Key    string `json:"key"`
	Epoch  uint64 `json:"epoch"`
	Error  string `json:"error,omitempty"`
}

// ReadyzHandler returns an http.HandlerFunc serving /readyz:
//   - 200 OK iff coord holds the active, fenced single-writer lease.
//   - 503 Service Unavailable when standby or demoted (so k8s Service routes
//     traffic ONLY to the fenced single writer).
func ReadyzHandler(coord *Coordinator) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := coord.Ready(); err != nil {
			status := "standby"
			if errors.Is(err, ErrDemoted) {
				status = "demoted"
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(probeStatus{
				Status: status,
				Leader: false,
				Node:   coord.NodeID(),
				Key:    coord.Key(),
				Epoch:  coord.Epoch(),
				Error:  err.Error(),
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(probeStatus{
			Status: "ready",
			Leader: true,
			Node:   coord.NodeID(),
			Key:    coord.Key(),
			Epoch:  coord.Epoch(),
		})
	}
}

// HealthzHandler returns an http.HandlerFunc serving /healthz:
//   - 200 OK while alive (active leader or healthy standby).
//   - 503 Service Unavailable once demoted so kubelet restarts the pod cleanly.
func HealthzHandler(coord *Coordinator) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := coord.Ready(); errors.Is(err, ErrDemoted) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(probeStatus{
				Status: "demoted",
				Leader: false,
				Node:   coord.NodeID(),
				Key:    coord.Key(),
				Epoch:  coord.Epoch(),
				Error:  err.Error(),
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(probeStatus{
			Status: "ok",
			Leader: coord.IsLeader(),
			Node:   coord.NodeID(),
			Key:    coord.Key(),
			Epoch:  coord.Epoch(),
		})
	}
}

// StartStandbyProbeServer binds listenAddr (accepting "http://:19000" or ":19000")
// while this replica is blocked in standby waiting to acquire the writer lease.
// It answers /readyz and /v1/health with 503 (preventing k8s Service traffic)
// and /healthz with 200 (keeping standby pods alive without opening SQLite).
func StartStandbyProbeServer(listenAddr string, coord *Coordinator) (*http.Server, error) {
	addr := normalizeListenAddr(listenAddr)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	ready := ReadyzHandler(coord)
	mux.HandleFunc("/readyz", ready)
	mux.HandleFunc("/v1/health", ready)
	mux.HandleFunc("/healthz", HealthzHandler(coord))
	mux.HandleFunc("/", ready)

	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return srv, nil
}

func normalizeListenAddr(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "https://")
	if s == "" {
		return ":19000"
	}
	return s
}
