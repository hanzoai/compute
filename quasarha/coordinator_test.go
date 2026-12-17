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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/ha"
	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/topology"
)

type atomicClock struct {
	mu  sync.RWMutex
	now time.Time
}

func newAtomicClock(start time.Time) *atomicClock {
	return &atomicClock{now: start}
}

func (c *atomicClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *atomicClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestSingleWriterMutualExclusionAndFailover(t *testing.T) {
	store := lease.NewMemoryStore("quasar-mem")
	clk := newAtomicClock(time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC))

	peers := []ha.Member{
		{ID: "visor-0", Addr: "10.0.0.10:19000"},
		{ID: "visor-1", Addr: "10.0.0.11:19000"},
	}

	makeCoord := func(id, addr string) *Coordinator {
		c, err := NewCoordinator(Config{
			Store:         store,
			LeaseKey:      DefaultLeaseKey,
			NodeID:        id,
			Addr:          addr,
			Peers:         peers,
			LeaseTTL:      5 * time.Second,
			RenewInterval: 20 * time.Millisecond,
			RetryInterval: 10 * time.Millisecond,
			Now:           clk.Now,
		})
		if err != nil {
			t.Fatalf("NewCoordinator(%s): %v", id, err)
		}
		return c
	}

	c0 := makeCoord("visor-0", "10.0.0.10:19000")
	c1 := makeCoord("visor-1", "10.0.0.11:19000")
	defer c0.Close()
	defer c1.Close()

	// Both start standby: /readyz MUST return 503 on both before election.
	for _, c := range []*Coordinator{c0, c1} {
		rec := httptest.NewRecorder()
		ReadyzHandler(c).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s pre-election /readyz = %d, want 503", c.NodeID(), rec.Code)
		}
		if _, err := c.Membership().Members(context.Background()); err == nil {
			t.Fatalf("%s pre-election Membership() succeeded, want fail-closed error", c.NodeID())
		}
	}

	// Race both replicas simultaneously on the shared lease.Store.
	ctx0, cancel0 := context.WithCancel(context.Background())
	defer cancel0()
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	type win struct {
		coord *Coordinator
		lease lease.WriterLease
	}
	wonCh := make(chan win, 2)

	go func() {
		wl, err := c0.Acquire(ctx0)
		if err == nil {
			wonCh <- win{coord: c0, lease: wl}
		}
	}()
	go func() {
		wl, err := c1.Acquire(ctx1)
		if err == nil {
			wonCh <- win{coord: c1, lease: wl}
		}
	}()

	var first win
	select {
	case first = <-wonCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first visor instance to acquire writer lease")
	}

	if first.lease.Epoch != 1 {
		t.Fatalf("initial leader epoch = %d, want 1", first.lease.Epoch)
	}
	if first.lease.Key != DefaultLeaseKey {
		t.Fatalf("lease key = %q, want %q", first.lease.Key, DefaultLeaseKey)
	}

	var (
		leader      = first.coord
		standby     = c1
		cancelFirst = cancel0
	)
	if leader == c1 {
		standby = c0
		cancelFirst = cancel1
	}

	// Strictly 1 leader: second instance MUST remain blocked while first holds lease.
	select {
	case second := <-wonCh:
		t.Fatalf("split-brain! second instance %s acquired lease (epoch %d) while %s held epoch %d",
			second.coord.NodeID(), second.lease.Epoch, leader.NodeID(), first.lease.Epoch)
	case <-time.After(120 * time.Millisecond):
	}

	if !leader.IsLeader() || standby.IsLeader() {
		t.Fatalf("expected strictly one leader: leader(%s)=%v standby(%s)=%v",
			leader.NodeID(), leader.IsLeader(), standby.NodeID(), standby.IsLeader())
	}

	// /readyz returns 200 on leader and 503 on standby.
	{
		recL := httptest.NewRecorder()
		ReadyzHandler(leader).ServeHTTP(recL, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if recL.Code != http.StatusOK {
			t.Fatalf("leader /readyz = %d, want 200 (body=%s)", recL.Code, recL.Body.String())
		}
		recS := httptest.NewRecorder()
		ReadyzHandler(standby).ServeHTTP(recS, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if recS.Code != http.StatusServiceUnavailable {
			t.Fatalf("standby /readyz = %d, want 503 (body=%s)", recS.Code, recS.Body.String())
		}
	}

	// Simulate first leader losing lease (stops renewing + TTL expires).
	cancelFirst()
	clk.Advance(6 * time.Second)

	// Old leader MUST fail local write/readiness check once expired.
	if err := leader.ValidateWrite(); err == nil {
		t.Fatal("old leader ValidateWrite succeeded after lease TTL expired, want fail-closed error")
	}

	// Standby MUST now take over with strictly higher monotonic epoch (> 1).
	var second win
	select {
	case second = <-wonCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for standby visor instance to take over expired lease")
	}

	if second.coord != standby {
		t.Fatalf("unexpected takeover winner %s, want %s", second.coord.NodeID(), standby.NodeID())
	}
	if second.lease.Epoch <= first.lease.Epoch {
		t.Fatalf("failover epoch did not strictly advance: first=%d second=%d", first.lease.Epoch, second.lease.Epoch)
	}

	// Standby's /readyz is now 200 OK.
	recNew := httptest.NewRecorder()
	ReadyzHandler(standby).ServeHTTP(recNew, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recNew.Code != http.StatusOK {
		t.Fatalf("new leader /readyz = %d, want 200 (body=%s)", recNew.Code, recNew.Body.String())
	}

	// Verify monotonic EpochFence rejects old leader's stale epoch 1 write.
	if err := standby.fence.Validate(first.lease.ToHaLease()); !errors.Is(err, ha.ErrStaleRound) {
		t.Fatalf("EpochFence accepted stale epoch %d after takeover to epoch %d: got %v, want ha.ErrStaleRound",
			first.lease.Epoch, second.lease.Epoch, err)
	}

	// Old leader attempting RenewOnce after takeover MUST demote fail-closed.
	if err := leader.RenewOnce(context.Background()); err == nil {
		t.Fatal("old leader RenewOnce succeeded after takeover, want fail-closed demotion")
	}
	if leader.IsLeader() {
		t.Fatal("old leader still reports IsLeader()==true after demotion")
	}
}

func TestQuorumLossDemotesFailClosed(t *testing.T) {
	p1 := lease.NewMemoryStore("quasar-1")
	p2 := lease.NewMemoryStore("quasar-2")
	p3 := lease.NewMemoryStore("quasar-3")

	qStore, err := lease.NewQuorumStore(topology.ProfileCFT3, p1, p2, p3)
	if err != nil {
		t.Fatalf("NewQuorumStore: %v", err)
	}

	clk := newAtomicClock(time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC))
	coord, err := NewCoordinator(Config{
		Store:         qStore,
		LeaseKey:      DefaultLeaseKey,
		NodeID:        "visor-0",
		Addr:          "10.0.0.10:19000",
		LeaseTTL:      10 * time.Second,
		RenewInterval: 20 * time.Millisecond,
		RetryInterval: 10 * time.Millisecond,
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	defer coord.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	wl, err := coord.Acquire(ctx)
	if err != nil || wl.Epoch != 1 || !coord.IsLeader() {
		t.Fatalf("Acquire on healthy 3-peer quorum failed: wl=%+v err=%v leader=%v", wl, err, coord.IsLeader())
	}

	var demoteCount atomic.Int32
	demotedCh := make(chan error, 1)
	renewDone := coord.StartRenewal(ctx, func(reason error) {
		demoteCount.Add(1)
		demotedCh <- reason
	})

	// Drop 1 peer -> 2/3 CFT quorum still intact, leader stays active.
	p3.SetAvailable(false)
	clk.Advance(1 * time.Second)
	time.Sleep(60 * time.Millisecond)
	if !coord.IsLeader() || demoteCount.Load() != 0 {
		t.Fatalf("leader demoted while 2/3 CFT quorum was still healthy: leader=%v demotes=%d",
			coord.IsLeader(), demoteCount.Load())
	}

	// Drop 2nd peer -> 1/3 quorum LOST! Must demote fail-closed IMMEDIATELY.
	p2.SetAvailable(false)

	var reason error
	select {
	case reason = <-demotedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fail-closed demotion after Quasar quorum loss")
	}

	if !errors.Is(reason, lease.ErrQuorumLost) {
		t.Fatalf("demotion reason = %v, want lease.ErrQuorumLost", reason)
	}
	if coord.IsLeader() {
		t.Fatal("coordinator still reports IsLeader()==true after quorum loss")
	}
	if demoteCount.Load() != 1 {
		t.Fatalf("onDemote called %d times, want 1", demoteCount.Load())
	}

	// /readyz and /healthz MUST both report 503 after demotion.
	for _, tc := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"/readyz", ReadyzHandler(coord)},
		{"/healthz", HealthzHandler(coord)},
	} {
		rec := httptest.NewRecorder()
		tc.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("demoted %s = %d, want 503 (body=%s)", tc.path, rec.Code, rec.Body.String())
		}
	}

	// Membership MUST fail closed on demotion so billing cannot run.
	if _, err := coord.Membership().Members(context.Background()); err == nil {
		t.Fatal("demoted Membership().Members() succeeded, want fail-closed error")
	}

	select {
	case <-renewDone:
	case <-time.After(2 * time.Second):
		t.Fatal("renewal loop did not exit after demotion")
	}
}

func TestPurePQTLSConfigValidation(t *testing.T) {
	dir := t.TempDir()

	// 1. PurePQ=true with NO TLS material MUST fail closed with kine.ErrPQConfigRequired.
	if _, err := BuildTLSConfig(Config{Endpoints: []string{"127.0.0.1:2379"}, PurePQ: true}); !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("BuildTLSConfig(PurePQ, no TLS) = %v, want kine.ErrPQConfigRequired", err)
	}
	if _, err := NewKineStore(Config{Endpoints: []string{"127.0.0.1:2379"}, PurePQ: true}); !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("NewKineStore(PurePQ, no TLS) = %v, want kine.ErrPQConfigRequired", err)
	}
	if _, err := NewCoordinator(Config{
		Endpoints: []string{"127.0.0.1:2379"},
		NodeID:    "visor-0",
		PurePQ:    true,
	}); !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("NewCoordinator(PurePQ, no TLS) = %v, want kine.ErrPQConfigRequired", err)
	}

	// Generate ML-DSA-65 and ECDSA P-256 test cert/key PEM files.
	srvMLDSACertPath, srvMLDSAKeyPath, srvMLDSATLS, srvMLDSAX509 := writeSelfSignedMLDSA65PEM(t, dir, "quasar-server.hanzo.internal")
	cliMLDSACertPath, cliMLDSAKeyPath, _, cliMLDSAX509 := writeSelfSignedMLDSA65PEM(t, dir, "visor-client.hanzo.internal")
	ecdsaCertPath, ecdsaKeyPath, ecdsaTLS, ecdsaX509 := writeSelfSignedECDSAP256PEM(t, dir, "legacy-p256.hanzo.internal")

	// 2. PurePQ=true MUST reject ECDSA P-256 client cert/key immediately.
	if _, err := BuildTLSConfig(Config{
		TLSCertFile: ecdsaCertPath,
		TLSKeyFile:  ecdsaKeyPath,
		TLSCAFile:   srvMLDSACertPath,
		PurePQ:      true,
	}); !errors.Is(err, kine.ErrNonPQCertificate) {
		t.Fatalf("BuildTLSConfig(PurePQ, P-256 client cert) = %v, want kine.ErrNonPQCertificate", err)
	}

	// 3. PurePQ=true MUST reject ECDSA P-256 CA cert immediately.
	if _, err := BuildTLSConfig(Config{
		TLSCertFile: cliMLDSACertPath,
		TLSKeyFile:  cliMLDSAKeyPath,
		TLSCAFile:   ecdsaCertPath,
		PurePQ:      true,
	}); !errors.Is(err, kine.ErrNonPQCertificate) {
		t.Fatalf("BuildTLSConfig(PurePQ, P-256 CA cert) = %v, want kine.ErrNonPQCertificate", err)
	}

	// 4. PurePQ=true with ML-DSA-65 client cert + ML-DSA-65 CA MUST succeed and pin
	//    strictly TLS 1.3 + MLKEM1024 (zero P-256, zero X25519, zero hybrids).
	pureStore, err := NewKineStore(Config{
		Endpoints:     []string{"quasar-server.hanzo.internal:2379"},
		TLSCertFile:   cliMLDSACertPath,
		TLSKeyFile:    cliMLDSAKeyPath,
		TLSCAFile:     srvMLDSACertPath,
		TLSServerName: "quasar-server.hanzo.internal",
		PurePQ:        true,
	})
	if err != nil {
		t.Fatalf("NewKineStore(PurePQ, ML-DSA-65) failed: %v", err)
	}
	defer pureStore.Close()

	cliCfg := pureStore.TLSConfig()
	if cliCfg == nil {
		t.Fatal("pureStore.TLSConfig() returned nil")
	}
	if cliCfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("MinVersion = %#x, want TLS 1.3 (%#x)", cliCfg.MinVersion, tls.VersionTLS13)
	}
	if len(cliCfg.CurvePreferences) != 1 || cliCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("CurvePreferences = %v, want [MLKEM1024]", cliCfg.CurvePreferences)
	}

	// 5. Real TLS 1.3 MLKEM1024 + ML-DSA-65 mTLS handshake succeeds.
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(cliMLDSAX509)
	srvPure := kine.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvMLDSATLS},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
	})
	st, cliErr, srvErr := runTLSHandshake(t, srvPure, cliCfg.Clone())
	if cliErr != nil || srvErr != nil {
		t.Fatalf("Pure-PQ MLKEM1024+ML-DSA-65 handshake failed: cliErr=%v srvErr=%v", cliErr, srvErr)
	}
	if st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 {
		t.Fatalf("negotiated version=%#x curve=%v, want TLS 1.3 + MLKEM1024", st.Version, st.CurveID)
	}
	if len(st.PeerCertificates) == 0 ||
		st.PeerCertificates[0].PublicKeyAlgorithm != x509.MLDSA ||
		st.PeerCertificates[0].SignatureAlgorithm != x509.MLDSA65 {
		t.Fatalf("peer cert not ML-DSA-65: %+v", st.PeerCertificates)
	}

	// 6. Pure-PQ client MUST reject a P-256 server cert even if MLKEM1024 is negotiated.
	ecdsaRoots := x509.NewCertPool()
	ecdsaRoots.AddCert(ecdsaX509)
	cliAgainstP256 := kine.PurePQTLSConfig(&tls.Config{
		ServerName: "legacy-p256.hanzo.internal",
		RootCAs:    ecdsaRoots,
	})
	srvP256 := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		Certificates:     []tls.Certificate{ecdsaTLS},
	}
	_, cliErr, _ = runTLSHandshake(t, srvP256, cliAgainstP256)
	if !errors.Is(cliErr, kine.ErrNonPQCertificate) {
		t.Fatalf("Pure-PQ client accepted P-256 server cert: got %v, want kine.ErrNonPQCertificate", cliErr)
	}

	// 7. Pure-PQ VerifyConnection MUST reject P-256, X25519, and hybrid X25519MLKEM768.
	for _, curve := range []tls.CurveID{tls.CurveP256, tls.X25519, tls.X25519MLKEM768} {
		err := cliCfg.VerifyConnection(tls.ConnectionState{
			Version:          tls.VersionTLS13,
			CurveID:          curve,
			PeerCertificates: []*x509.Certificate{srvMLDSAX509},
		})
		if !errors.Is(err, kine.ErrNonPQCurve) {
			t.Fatalf("Pure-PQ VerifyConnection(%v) = %v, want kine.ErrNonPQCurve", curve, err)
		}
	}
	_ = srvMLDSAKeyPath
}

func TestConfigFromEnvBackwardCompatibility(t *testing.T) {
	t.Setenv("HANZO_HA_ENDPOINTS", "")
	t.Setenv("HANZO_QUASAR_ENDPOINTS", "")
	t.Setenv("HANZO_HA_PURE_PQ", "")

	cfg := ConfigFromEnv()
	if cfg.Enabled() {
		t.Fatal("ConfigFromEnv().Enabled() = true when endpoints unset; standalone mode must stay default")
	}
	if cfg.LeaseKey != DefaultLeaseKey {
		t.Fatalf("default LeaseKey = %q, want %q", cfg.LeaseKey, DefaultLeaseKey)
	}

	t.Setenv("HANZO_QUASAR_ENDPOINTS", "https://quasar-0:2379, https://quasar-1:2379")
	t.Setenv("HANZO_HA_PURE_PQ", "true")
	t.Setenv("HANZO_HA_TLS_CERT", "/tls/client.crt")
	t.Setenv("HANZO_HA_TLS_KEY", "/tls/client.key")
	t.Setenv("HANZO_HA_TLS_CA", "/tls/ca.crt")

	cfg2 := ConfigFromEnv()
	if !cfg2.Enabled() {
		t.Fatal("ConfigFromEnv().Enabled() = false with HANZO_QUASAR_ENDPOINTS set")
	}
	if len(cfg2.Endpoints) != 2 || cfg2.Endpoints[0] != "https://quasar-0:2379" || cfg2.Endpoints[1] != "https://quasar-1:2379" {
		t.Fatalf("Endpoints = %v, want 2 trimmed endpoints", cfg2.Endpoints)
	}
	if !cfg2.PurePQ || cfg2.TLSCertFile != "/tls/client.crt" || cfg2.TLSKeyFile != "/tls/client.key" || cfg2.TLSCAFile != "/tls/ca.crt" {
		t.Fatalf("unexpected TLS/PQ config: %+v", cfg2)
	}
}

func TestStandbyProbeServer(t *testing.T) {
	store := lease.NewMemoryStore("probe-mem")
	coord, err := NewCoordinator(Config{
		Store:    store,
		LeaseKey: DefaultLeaseKey,
		NodeID:   "visor-standby",
	})
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	defer coord.Close()

	srv, err := StartStandbyProbeServer("http://127.0.0.1:0", coord)
	if err != nil {
		t.Fatalf("StartStandbyProbeServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	baseURL := "http://" + srv.Addr
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/readyz", http.StatusServiceUnavailable},
		{"/v1/health", http.StatusServiceUnavailable},
		{"/healthz", http.StatusOK},
	} {
		resp, err := http.Get(baseURL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("GET %s = %d, want %d", tc.path, resp.StatusCode, tc.want)
		}
	}
}

func writeSelfSignedMLDSA65PEM(t *testing.T, dir, cn string) (string, string, tls.Certificate, *x509.Certificate) {
	t.Helper()
	priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		DNSNames:              []string{cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, priv.Public(), priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate(ML-DSA-65): %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey(ML-DSA-65): %v", err)
	}

	certPath := filepath.Join(dir, cn+".crt")
	keyPath := filepath.Join(dir, cn+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: parsed}, parsed
}

func writeSelfSignedECDSAP256PEM(t *testing.T, dir, cn string) (string, string, tls.Certificate, *x509.Certificate) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: cn},
		DNSNames:              []string{cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, priv.Public(), priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate(P-256): %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey(P-256): %v", err)
	}

	certPath := filepath.Join(dir, cn+".crt")
	keyPath := filepath.Join(dir, cn+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: parsed}, parsed
}

func runTLSHandshake(t *testing.T, serverCfg, clientCfg *tls.Config) (tls.ConnectionState, error, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	var (
		wg     sync.WaitGroup
		srvErr error
		cliErr error
		state  tls.ConnectionState
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		conn, err := ln.Accept()
		if err != nil {
			srvErr = err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		tlsSrv := tls.Server(conn, serverCfg)
		srvErr = tlsSrv.Handshake()
		if srvErr == nil {
			var buf [1]byte
			_, _ = tlsSrv.Read(buf[:])
		}
	}()
	go func() {
		defer wg.Done()
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
		if err != nil {
			cliErr = err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		tlsCli := tls.Client(conn, clientCfg)
		cliErr = tlsCli.Handshake()
		if cliErr == nil {
			state = tlsCli.ConnectionState()
		}
	}()
	wg.Wait()
	return state, cliErr, srvErr
}
