// Copyright 2026 Hanzo Industries Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package service

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"hanzo.ai/fabric"
)

type fabricServiceEdgeConn struct {
	edge.Conn
	nc net.Conn
}

func (c fabricServiceEdgeConn) Read(p []byte) (int, error)         { return c.nc.Read(p) }
func (c fabricServiceEdgeConn) Write(p []byte) (int, error)        { return c.nc.Write(p) }
func (c fabricServiceEdgeConn) Close() error                       { return c.nc.Close() }
func (c fabricServiceEdgeConn) LocalAddr() net.Addr                { return c.nc.LocalAddr() }
func (c fabricServiceEdgeConn) RemoteAddr() net.Addr               { return c.nc.RemoteAddr() }
func (c fabricServiceEdgeConn) SetDeadline(t time.Time) error      { return c.nc.SetDeadline(t) }
func (c fabricServiceEdgeConn) SetReadDeadline(t time.Time) error  { return c.nc.SetReadDeadline(t) }
func (c fabricServiceEdgeConn) SetWriteDeadline(t time.Time) error { return c.nc.SetWriteDeadline(t) }

type fabricServiceZTX struct {
	sdkzt.Context
	mu       sync.Mutex
	dialed   []string
	backends map[string]string
}

func (f *fabricServiceZTX) Authenticate() error { return nil }
func (f *fabricServiceZTX) Close()              {}
func (f *fabricServiceZTX) Dial(service string) (edge.Conn, error) {
	return f.DialWithOptions(service, nil)
}
func (f *fabricServiceZTX) DialWithOptions(service string, _ *sdkzt.DialOptions) (edge.Conn, error) {
	f.mu.Lock()
	f.dialed = append(f.dialed, service)
	addr := f.backends[service]
	f.mu.Unlock()
	if addr == "" {
		return nil, &net.DNSError{Err: "unexpected service", Name: service}
	}
	nc, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	return fabricServiceEdgeConn{nc: nc}, nil
}

func (f *fabricServiceZTX) services() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.dialed))
	copy(out, f.dialed)
	return out
}

func TestFabricHTTPClients_ZeroDNS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/iam/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"tok-fabric-1","expires_in":600}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(srv.Close)

	ztx := &fabricServiceZTX{
		backends: map[string]string{
			"cloud-http": srv.Listener.Addr().String(),
		},
	}
	restore := fabric.SetOpenerForTest(func() (sdkzt.Context, error) {
		return ztx, nil
	})
	t.Cleanup(restore)

	// 1. Identity client dials http://cloud-http.zt via fabric.HTTPClient with zero DNS lookup.
	id := NewIdentity("http://cloud-http.zt", "hanzo-visor", "sec", "", nil)
	tok, err := id.Token()
	if err != nil || tok != "tok-fabric-1" {
		t.Fatalf("Identity.Token() over cloud-http.zt = %q, %v", tok, err)
	}

	// 2. commerceHTTP and directHTTP dial zt://cloud-http via fabric.HTTPTransport with zero DNS lookup.
	for name, hc := range map[string]*http.Client{
		"commerceHTTP": commerceHTTP,
		"directHTTP":   directHTTP(),
	} {
		resp, err := hc.Get("zt://cloud-http/v1/health")
		if err != nil {
			t.Fatalf("%s GET zt://cloud-http failed: %v", name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", name, resp.StatusCode)
		}
	}

	var sawCloudHTTP bool
	for _, s := range ztx.services() {
		if s == "cloud-http" {
			sawCloudHTTP = true
		}
	}
	if !sawCloudHTTP {
		t.Fatalf("expected fabric dial for cloud-http, got %v", ztx.services())
	}
}
