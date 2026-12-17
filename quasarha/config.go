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

// Package quasarha wires Hanzo HA v1 (hanzo.ai/ha) single-writer lease fencing
// into Visor so active-standby replicas (replicas > 1) never write concurrently
// to per-org SQLite databases or s3://visor-db (REPLICA_STORE).
package quasarha

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/ha"
	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
)

const (
	// DefaultLeaseKey is the canonical Quasar/kine key fencing Visor's active writer.
	DefaultLeaseKey = "/hanzo/ha/visor/writer"

	DefaultLeaseTTL      = 15 * time.Second
	DefaultRenewInterval = 4 * time.Second
	DefaultRetryInterval = 1 * time.Second
)

// Config configures Visor's Quasar HA single-writer lease coordinator.
type Config struct {
	Endpoints     []string
	LeaseKey      string
	NodeID        string
	Addr          string
	Peers         []ha.Member
	LeaseTTL      time.Duration
	RenewInterval time.Duration
	RetryInterval time.Duration

	TLSCertFile   string
	TLSKeyFile    string
	TLSCAFile     string
	TLSServerName string
	RequirePQ     bool
	PurePQ        bool

	// TLSConfig optionally supplies a pre-built TLS config (wrapped with
	// kine.PurePQTLSConfig when PurePQ is true, else kine.PQTLSConfig).
	TLSConfig *tls.Config

	// Store optionally injects a lease.Store (e.g. lease.MemoryStore or
	// lease.QuorumStore in tests). When nil, NewCoordinator dials kine.Store.
	Store lease.Store

	// Now optionally overrides wall-clock time for deterministic tests.
	Now func() time.Time
}

// Enabled reports whether Quasar HA single-writer coordination is configured.
// When false (HANZO_HA_ENDPOINTS and HANZO_QUASAR_ENDPOINTS both unset), Visor
// runs in standalone single-replica mode with unchanged startup semantics.
func (c Config) Enabled() bool {
	return c.Store != nil || len(c.Endpoints) > 0
}

// ConfigFromEnv loads Quasar HA configuration from standard Hanzo HA env vars.
func ConfigFromEnv() Config {
	rawEndpoints := strings.TrimSpace(os.Getenv("HANZO_HA_ENDPOINTS"))
	if rawEndpoints == "" {
		rawEndpoints = strings.TrimSpace(os.Getenv("HANZO_QUASAR_ENDPOINTS"))
	}

	leaseKey := strings.TrimSpace(os.Getenv("HANZO_HA_LEASE_KEY"))
	if leaseKey == "" {
		leaseKey = DefaultLeaseKey
	}

	nodeID := strings.TrimSpace(os.Getenv("HANZO_HA_NODE_ID"))
	if nodeID == "" {
		nodeID = strings.TrimSpace(os.Getenv("POD_NAME"))
	}
	if nodeID == "" {
		if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
			nodeID = strings.TrimSpace(h)
		} else {
			nodeID = "visor"
		}
	}

	return Config{
		Endpoints:     splitCSV(rawEndpoints),
		LeaseKey:      leaseKey,
		NodeID:        nodeID,
		Addr:          strings.TrimSpace(os.Getenv("HANZO_HA_ADDR")),
		LeaseTTL:      parseDurationEnv("HANZO_HA_LEASE_TTL", DefaultLeaseTTL),
		RenewInterval: parseDurationEnv("HANZO_HA_RENEW_INTERVAL", DefaultRenewInterval),
		RetryInterval: parseDurationEnv("HANZO_HA_RETRY_INTERVAL", DefaultRetryInterval),
		TLSCertFile:   strings.TrimSpace(os.Getenv("HANZO_HA_TLS_CERT")),
		TLSKeyFile:    strings.TrimSpace(os.Getenv("HANZO_HA_TLS_KEY")),
		TLSCAFile:     strings.TrimSpace(os.Getenv("HANZO_HA_TLS_CA")),
		TLSServerName: strings.TrimSpace(os.Getenv("HANZO_HA_TLS_SERVER_NAME")),
		RequirePQ:     parseBoolEnv("HANZO_HA_REQUIRE_PQ"),
		PurePQ:        parseBoolEnv("HANZO_HA_PURE_PQ"),
	}
}

// BuildTLSConfig constructs and validates the kine client *tls.Config.
//
// Fail-closed guarantees:
//   - If PurePQ is true and no TLS material is configured, returns kine.ErrPQConfigRequired.
//   - If PurePQ is true, every configured client certificate and CA certificate
//     MUST be FIPS 204 ML-DSA (ML-DSA-44/65/87); P-256/ECDSA/RSA/Ed25519 certs
//     are rejected immediately with kine.ErrNonPQCertificate, and the returned
//     config is wrapped by kine.PurePQTLSConfig (TLS 1.3 + MLKEM1024 only +
//     ML-DSA peer verification).
//   - If RequirePQ is true without TLS material, returns kine.ErrPQConfigRequired.
//   - Otherwise, any supplied TLS material is wrapped by kine.PQTLSConfig.
func BuildTLSConfig(cfg Config) (*tls.Config, error) {
	hasCert := cfg.TLSCertFile != ""
	hasKey := cfg.TLSKeyFile != ""
	if hasCert != hasKey {
		return nil, errors.New("quasarha: both HANZO_HA_TLS_CERT and HANZO_HA_TLS_KEY must be set together")
	}

	var base *tls.Config
	if cfg.TLSConfig != nil {
		base = cfg.TLSConfig.Clone()
	}

	if hasCert && hasKey {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("quasarha: load TLS client keypair: %w", err)
		}
		if base == nil {
			base = &tls.Config{}
		}
		base.Certificates = append(base.Certificates, cert)
	}

	if cfg.TLSCAFile != "" {
		caPEM, err := os.ReadFile(cfg.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("quasarha: read TLS CA file: %w", err)
		}
		if cfg.PurePQ {
			if err := validatePEMCertsMLDSA(caPEM, "CA"); err != nil {
				return nil, err
			}
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("quasarha: TLS CA file contains no valid PEM certificates")
		}
		if base == nil {
			base = &tls.Config{}
		}
		base.RootCAs = pool
	}

	if cfg.TLSServerName != "" && base != nil {
		base.ServerName = cfg.TLSServerName
	}

	if base == nil {
		if cfg.PurePQ || cfg.RequirePQ {
			return nil, kine.ErrPQConfigRequired
		}
		return nil, nil
	}

	if cfg.PurePQ {
		for i, c := range base.Certificates {
			if err := validateTLSCertMLDSA(c, fmt.Sprintf("client[%d]", i)); err != nil {
				return nil, err
			}
		}
		return kine.PurePQTLSConfig(base), nil
	}

	return kine.PQTLSConfig(base), nil
}

// NewKineStore validates cfg and creates a hanzo.ai/ha/kine Store with PQ/Pure-PQ TLS enforcement.
func NewKineStore(cfg Config) (*kine.Store, error) {
	if len(cfg.Endpoints) == 0 {
		return nil, errors.New("quasarha: at least one Quasar/kine endpoint is required")
	}
	tlsCfg, err := BuildTLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	return kine.NewStore(kine.Config{
		Endpoints: cfg.Endpoints,
		TLSConfig: tlsCfg,
		RequirePQ: cfg.RequirePQ || cfg.PurePQ,
		PurePQ:    cfg.PurePQ,
	}), nil
}

func validateTLSCertMLDSA(c tls.Certificate, label string) error {
	if len(c.Certificate) == 0 {
		return fmt.Errorf("%w: %s certificate chain is empty", kine.ErrNonPQCertificate, label)
	}
	for idx, der := range c.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("quasarha: parse %s cert[%d]: %w", label, idx, err)
		}
		if err := verifyCertMLDSA(parsed, label); err != nil {
			return err
		}
	}
	return nil
}

func validatePEMCertsMLDSA(pemBytes []byte, label string) error {
	found := 0
	rest := pemBytes
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return fmt.Errorf("quasarha: parse %s PEM cert: %w", label, err)
		}
		if err := verifyCertMLDSA(parsed, label); err != nil {
			return err
		}
		found++
	}
	if found == 0 {
		return fmt.Errorf("quasarha: %s PEM contains no CERTIFICATE blocks", label)
	}
	return nil
}

func verifyCertMLDSA(cert *x509.Certificate, label string) error {
	if cert.PublicKeyAlgorithm != x509.MLDSA {
		return fmt.Errorf("%w: %s cert %q uses public key algorithm %v, want ML-DSA",
			kine.ErrNonPQCertificate, label, cert.Subject.CommonName, cert.PublicKeyAlgorithm)
	}
	switch cert.SignatureAlgorithm {
	case x509.MLDSA44, x509.MLDSA65, x509.MLDSA87:
		return nil
	default:
		return fmt.Errorf("%w: %s cert %q uses signature algorithm %v, want ML-DSA-44/65/87",
			kine.ErrNonPQCertificate, label, cert.Subject.CommonName, cert.SignatureAlgorithm)
	}
}

func splitCSV(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseDurationEnv(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

func parseBoolEnv(name string) bool {
	raw := strings.TrimSpace(strings.ToLower(os.Getenv(name)))
	if raw == "" {
		return false
	}
	if raw == "yes" || raw == "on" {
		return true
	}
	b, err := strconv.ParseBool(raw)
	return err == nil && b
}
