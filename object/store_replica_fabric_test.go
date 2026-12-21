// Copyright 2026 Hanzo Industries Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package object

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"hanzo.ai/fabric"
)

type fabricReplicaEdgeConn struct {
	edge.Conn
	nc net.Conn
}

func (c fabricReplicaEdgeConn) Read(p []byte) (int, error)         { return c.nc.Read(p) }
func (c fabricReplicaEdgeConn) Write(p []byte) (int, error)        { return c.nc.Write(p) }
func (c fabricReplicaEdgeConn) Close() error                       { return c.nc.Close() }
func (c fabricReplicaEdgeConn) LocalAddr() net.Addr                { return c.nc.LocalAddr() }
func (c fabricReplicaEdgeConn) RemoteAddr() net.Addr               { return c.nc.RemoteAddr() }
func (c fabricReplicaEdgeConn) SetDeadline(t time.Time) error      { return c.nc.SetDeadline(t) }
func (c fabricReplicaEdgeConn) SetReadDeadline(t time.Time) error  { return c.nc.SetReadDeadline(t) }
func (c fabricReplicaEdgeConn) SetWriteDeadline(t time.Time) error { return c.nc.SetWriteDeadline(t) }

type fabricReplicaZTX struct {
	sdkzt.Context
	mu       sync.Mutex
	dialed   []string
	backends map[string]string
}

func (f *fabricReplicaZTX) Authenticate() error { return nil }
func (f *fabricReplicaZTX) Close()              {}
func (f *fabricReplicaZTX) Dial(service string) (edge.Conn, error) {
	return f.DialWithOptions(service, nil)
}
func (f *fabricReplicaZTX) DialWithOptions(service string, _ *sdkzt.DialOptions) (edge.Conn, error) {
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
	return fabricReplicaEdgeConn{nc: nc}, nil
}

func (f *fabricReplicaZTX) services() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.dialed))
	copy(out, f.dialed)
	return out
}

func TestReplicator_FabricS3ZeroDNS(t *testing.T) {
	var (
		mu      sync.Mutex
		objects = map[string][]byte{}
	)
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		switch r.Method {
		case http.MethodPut:
			var body []byte
			var err error
			if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				body, err = readAWSChunked(r.Body)
			} else {
				body, err = io.ReadAll(r.Body)
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sum := md5.Sum(body)
			mu.Lock()
			objects[key] = body
			mu.Unlock()
			w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead, http.MethodGet:
			mu.Lock()
			data, ok := objects[key]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			sum := md5.Sum(data)
			w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(data)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s3Srv.Close)

	ztx := &fabricReplicaZTX{
		backends: map[string]string{
			"s3-http": s3Srv.Listener.Addr().String(),
		},
	}
	restore := fabric.SetOpenerForTest(func() (sdkzt.Context, error) {
		return ztx, nil
	})
	t.Cleanup(restore)

	t.Setenv("AWS_ACCESS_KEY_ID", "test-ak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-sk")

	for _, replicaURL := range []string{
		"s3://visor-db?endpoint=zt://s3-http&region=us-east-1",
		"s3://visor-db?endpoint=http://s3-http.zt:9005&region=us-east-1",
	} {
		t.Setenv("REPLICA_STORE", replicaURL)
		rootA := t.TempDir()
		repA := newReplicator(rootA)
		if repA == nil {
			t.Fatalf("newReplicator(%s) returned nil", replicaURL)
		}

		pathA := DBPath(rootA, "acme")
		engA := openTestOrgDB(t, pathA)
		if _, err := engA.Exec(`CREATE TABLE IF NOT EXISTS t(x INT)`); err != nil {
			t.Fatalf("create: %v", err)
		}
		if _, err := engA.Exec(`INSERT INTO t VALUES(42)`); err != nil {
			t.Fatalf("insert: %v", err)
		}
		_ = engA.Close()

		if err := repA.pushNow("acme", pathA); err != nil {
			repA.close()
			t.Fatalf("pushNow(%s): %v", replicaURL, err)
		}
		repA.close()

		rootB := t.TempDir()
		repB := newReplicator(rootB)
		if repB == nil {
			t.Fatalf("newReplicator B(%s) returned nil", replicaURL)
		}
		pathB := DBPath(rootB, "acme")
		if err := repB.hydrate("acme", pathB); err != nil {
			repB.close()
			t.Fatalf("hydrate(%s): %v", replicaURL, err)
		}
		repB.close()

		engB := openTestOrgDB(t, pathB)
		rows, err := engB.QueryInterface(`SELECT x FROM t`)
		_ = engB.Close()
		if err != nil || len(rows) == 0 {
			t.Fatalf("hydrated DB(%s) missing rows: rows=%v err=%v", replicaURL, rows, err)
		}
	}

	var sawS3 bool
	for _, s := range ztx.services() {
		if s == "s3-http" {
			sawS3 = true
		}
	}
	if !sawS3 {
		t.Fatalf("expected fabric dial for s3-http, got %v", ztx.services())
	}
}

func readAWSChunked(r io.Reader) ([]byte, error) {
	br := bufio.NewReader(r)
	var out bytes.Buffer
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		if idx := strings.IndexByte(line, ';'); idx >= 0 {
			line = line[:idx]
		}
		n, err := strconv.ParseInt(line, 16, 64)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out.Bytes(), nil
		}
		if _, err := io.CopyN(&out, br, n); err != nil {
			return nil, err
		}
		if _, err := br.ReadString('\n'); err != nil {
			return nil, err
		}
	}
}
