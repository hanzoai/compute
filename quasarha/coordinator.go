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
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/ha"
	"hanzo.ai/ha/lease"
)

var (
	// ErrStandby indicates this instance does not yet hold the active writer lease.
	ErrStandby = errors.New("quasarha: standby replica does not hold active writer lease")
	// ErrDemoted indicates this instance previously held the writer lease and was
	// demoted fail-closed due to lease expiration, takeover, or Quasar quorum loss.
	ErrDemoted = errors.New("quasarha: writer lease lost (demoted fail-closed)")
)

// Coordinator enforces fenced single-writer leadership over a Quasar/kine
// lease.Store using lease.Elector and a monotonic ha.EpochFence.
//
// Lifecycle invariants:
//   - Acquire blocks until this instance holds the unexpired lease at a
//     monotonically admitted fencing epoch (SQLite / REPLICA_STORE MUST NOT open
//     before Acquire returns nil).
//   - StartRenewal continuously renews the lease; ANY quorum loss, renewal
//     failure, epoch regression, or takeover by another node immediately marks
//     this instance non-leader (flipping /readyz to 503) and invokes onDemote
//     for fail-closed shutdown.
type Coordinator struct {
	key           string
	nodeID        string
	addr          string
	leaseTTL      time.Duration
	renewInterval time.Duration
	retryInterval time.Duration
	now           func() time.Time

	elector    *lease.Elector
	fence      *ha.EpochFence
	closeStore func()

	active atomic.Bool

	mu           sync.RWMutex
	currentLease lease.WriterLease
	epoch        uint64
	demoted      bool
	demoteReason error
}

// NewCoordinator creates a single-writer Coordinator backed by cfg.Store (if
// provided) or a kine.Store created from cfg.Endpoints + PQ TLS config.
func NewCoordinator(cfg Config) (*Coordinator, error) {
	if cfg.NodeID == "" {
		return nil, errors.New("quasarha: node ID is required")
	}
	key := cfg.LeaseKey
	if key == "" {
		key = DefaultLeaseKey
	}
	ttl := cfg.LeaseTTL
	if ttl <= 0 {
		ttl = DefaultLeaseTTL
	}
	renew := cfg.RenewInterval
	if renew <= 0 {
		renew = DefaultRenewInterval
	}
	if renew >= ttl {
		renew = ttl / 3
		if renew <= 0 {
			renew = time.Millisecond
		}
	}
	retry := cfg.RetryInterval
	if retry <= 0 {
		retry = DefaultRetryInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	st := cfg.Store
	var closeStore func()
	if st == nil {
		ks, err := NewKineStore(cfg)
		if err != nil {
			return nil, err
		}
		st = ks
		closeStore = ks.Close
	}

	elector, err := lease.NewElector(lease.ElectorConfig{
		Store:          st,
		Key:            key,
		Self:           ha.Member{ID: cfg.NodeID, Addr: cfg.Addr},
		Peers:          cfg.Peers,
		LeaseTTL:       ttl,
		RenewInterval:  renew,
		TakeoverJitter: 0,
		Now:            nowFn,
	})
	if err != nil {
		if closeStore != nil {
			closeStore()
		}
		return nil, fmt.Errorf("quasarha: create elector: %w", err)
	}

	return &Coordinator{
		key:           key,
		nodeID:        cfg.NodeID,
		addr:          cfg.Addr,
		leaseTTL:      ttl,
		renewInterval: renew,
		retryInterval: retry,
		now:           nowFn,
		elector:       elector,
		fence:         ha.NewEpochFence(),
		closeStore:    closeStore,
	}, nil
}

// Key returns the Quasar lease key (default /hanzo/ha/visor/writer).
func (c *Coordinator) Key() string { return c.key }

// NodeID returns this replica's writer identity.
func (c *Coordinator) NodeID() string { return c.nodeID }

// IsLeader reports whether this replica is currently the fenced active writer.
func (c *Coordinator) IsLeader() bool { return c.active.Load() }

// Epoch returns the highest monotonically admitted fencing epoch for this writer.
func (c *Coordinator) Epoch() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.epoch
}

// CurrentLease returns the active WriterLease iff this replica is currently leader.
func (c *Coordinator) CurrentLease() (lease.WriterLease, bool) {
	if !c.active.Load() {
		return lease.WriterLease{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.demoted || c.currentLease.Node != c.nodeID {
		return lease.WriterLease{}, false
	}
	return c.currentLease, true
}

// Ready returns nil iff this replica holds a valid, unexpired, monotonically
// fenced writer lease. Used by /readyz and /v1/health so k8s Service routes
// traffic ONLY to the active writer.
func (c *Coordinator) Ready() error {
	if !c.active.Load() {
		c.mu.RLock()
		demoted := c.demoted
		reason := c.demoteReason
		c.mu.RUnlock()
		if demoted {
			if reason != nil {
				return fmt.Errorf("%w: %v", ErrDemoted, reason)
			}
			return ErrDemoted
		}
		return ErrStandby
	}
	return c.ValidateWrite()
}

// ValidateWrite verifies fail-closed that this replica is still the active
// writer and its current lease passes the monotonic ha.EpochFence and TTL check.
func (c *Coordinator) ValidateWrite() error {
	if !c.active.Load() {
		return ErrStandby
	}
	c.mu.RLock()
	wl := c.currentLease
	demoted := c.demoted
	c.mu.RUnlock()
	if demoted {
		return ErrDemoted
	}
	if wl.Node != c.nodeID || wl.Epoch == 0 {
		return ErrStandby
	}
	if !c.now().UTC().Before(wl.ExpiresAt) {
		return fmt.Errorf("%w: lease expired at %s", ErrDemoted, wl.ExpiresAt.Format(time.RFC3339Nano))
	}
	return c.fence.Validate(wl.ToHaLease())
}

// TryAcquireOnce executes one atomic reconciliation step to acquire leadership.
func (c *Coordinator) TryAcquireOnce(ctx context.Context) (lease.Decision, error) {
	dec, err := c.elector.Reconcile(ctx)
	if err != nil {
		c.active.Store(false)
		return dec, err
	}
	if !dec.WriteAuthorized || dec.Lease.Node != c.nodeID {
		c.active.Store(false)
		return dec, nil
	}
	if err := c.fence.Admit(dec.Lease.ToHaLease()); err != nil {
		c.active.Store(false)
		return dec, err
	}

	c.mu.Lock()
	c.currentLease = dec.Lease
	c.epoch = dec.Lease.Epoch
	c.demoted = false
	c.demoteReason = nil
	c.mu.Unlock()
	c.active.Store(true)
	return dec, nil
}

// Acquire blocks in standby until this instance acquires the single-writer
// lease at a valid monotonic fencing epoch, or ctx is canceled.
func (c *Coordinator) Acquire(ctx context.Context) (lease.WriterLease, error) {
	for {
		dec, err := c.TryAcquireOnce(ctx)
		if err == nil && dec.WriteAuthorized && c.active.Load() {
			return dec.Lease, nil
		}
		if ctx.Err() != nil {
			c.active.Store(false)
			return lease.WriterLease{}, ctx.Err()
		}

		timer := time.NewTimer(c.retryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			c.active.Store(false)
			return lease.WriterLease{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// RenewOnce performs one active-leader renewal step. On ANY quorum loss,
// expiration, epoch conflict, or takeover by another replica, it demotes
// fail-closed immediately and returns a non-nil error.
func (c *Coordinator) RenewOnce(ctx context.Context) error {
	c.mu.RLock()
	prev := c.currentLease
	c.mu.RUnlock()

	if prev.Node == c.nodeID && !prev.ExpiresAt.IsZero() && !c.now().UTC().Before(prev.ExpiresAt) {
		reason := fmt.Errorf("%w: local writer lease expired at %s", ErrDemoted, prev.ExpiresAt.Format(time.RFC3339Nano))
		c.demote(reason)
		return reason
	}

	dec, err := c.elector.Reconcile(ctx)
	if err != nil {
		reason := fmt.Errorf("renew failed: %w", err)
		c.demote(reason)
		return reason
	}
	if !dec.WriteAuthorized || dec.Lease.Node != c.nodeID {
		reason := fmt.Errorf("lease held by %q at epoch %d (source=%s)", dec.Lease.Node, dec.Lease.Epoch, dec.Source)
		c.demote(reason)
		return reason
	}
	if err := c.fence.Admit(dec.Lease.ToHaLease()); err != nil {
		reason := fmt.Errorf("epoch fence rejected renewal: %w", err)
		c.demote(reason)
		return reason
	}

	c.mu.Lock()
	c.currentLease = dec.Lease
	c.epoch = dec.Lease.Epoch
	c.mu.Unlock()
	c.active.Store(true)
	return nil
}

// StartRenewal continuously renews the active writer lease in a background
// goroutine. If the lease or Quasar quorum is lost, it marks this replica
// non-leader immediately, invokes onDemote once, and exits.
//
// The returned channel closes when the renewal goroutine terminates.
func (c *Coordinator) StartRenewal(ctx context.Context, onDemote func(reason error)) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(c.renewInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				c.active.Store(false)
				return
			case <-ticker.C:
				if err := c.RenewOnce(ctx); err != nil {
					if onDemote != nil {
						onDemote(err)
					}
					return
				}
			}
		}
	}()
	return done
}

func (c *Coordinator) demote(reason error) {
	c.active.Store(false)
	c.mu.Lock()
	c.demoted = true
	c.demoteReason = reason
	c.mu.Unlock()
}

// Close revokes local leadership readiness and closes the underlying store if owned.
func (c *Coordinator) Close() error {
	c.active.Store(false)
	if c.closeStore != nil {
		c.closeStore()
	}
	return nil
}

// Membership returns a ha.Membership backed by this Coordinator's fenced writer
// lease so object.IsBillingOwner fails closed immediately on standby or demotion.
func (c *Coordinator) Membership() ha.Membership {
	return leaderMembership{coord: c}
}

type leaderMembership struct {
	coord *Coordinator
}

func (m leaderMembership) Self() string { return m.coord.NodeID() }

func (m leaderMembership) Members(context.Context) ([]ha.Member, error) {
	wl, ok := m.coord.CurrentLease()
	if !ok {
		return nil, ErrStandby
	}
	if err := m.coord.ValidateWrite(); err != nil {
		return nil, err
	}
	return []ha.Member{{ID: wl.Node, Addr: wl.Addr}}, nil
}
