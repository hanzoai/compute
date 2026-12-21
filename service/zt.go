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
	"fmt"
	"net"
	"strings"
	"sync"

	"github.com/hanzozt/sdk-golang/zt"
	"golang.org/x/oauth2"
	"hanzo.ai/fabric"
)

// DefaultZTController is the controller a deployment that says nothing uses.
// It is a NAME, not a credential: the identity comes from IAM at request time.
const DefaultZTController = fabric.DefaultControllerURL

// ZTDialer is the one seam the computer tunnel needs from the Zero Trust
// fabric: dial a named service and hand back a plain connection. hanzod is
// published as `hanzod.<org>.zt` by `hanzo link host` — host mode cannot
// intercept DNS, so a consumer dials the name through a fabric client instead
// of resolving it. Nothing here publishes a port or touches DNS.
type ZTDialer interface {
	Dial(service string) (net.Conn, error)
}

var (
	ztMu     sync.RWMutex
	ztDialer ZTDialer
)

// RegisterZTDialer installs the process-wide fabric dialer. nil unregisters,
// which is how a deployment without an IAM identity fails CLOSED: the computer
// handler answers 503 rather than dialling a public address that happens to
// share the service's name.
func RegisterZTDialer(d ZTDialer) {
	ztMu.Lock()
	ztDialer = d
	ztMu.Unlock()
}

// CurrentZTDialer returns the installed dialer, or nil when this deployment
// has no fabric identity. Callers must fail closed on nil.
func CurrentZTDialer() ZTDialer {
	ztMu.RLock()
	defer ztMu.RUnlock()
	return ztDialer
}

// NewLazyZTDialer builds a dialer that opens its fabric context on first use.
// Opening at boot would reach the controller and read its CAs before this
// process is serving; a controller that is briefly down then takes the whole
// service with it. A failed open is NOT cached, so the next dial tries again.
func NewLazyZTDialer(base string, src oauth2.TokenSource) ZTDialer {
	return &lazyZT{base: strings.TrimRight(strings.TrimSpace(base), "/"), src: src}
}

type lazyZT struct {
	base string
	src  oauth2.TokenSource

	mu  sync.Mutex
	ctx zt.Context
}

func (d *lazyZT) Dial(service string) (net.Conn, error) {
	ctx, err := d.context()
	if err != nil {
		return nil, err
	}
	conn, err := ctx.Dial(service)
	if err == nil || !fabric.IsInvalidSessionErr(err) {
		return conn, err
	}
	d.reset(ctx)
	ctx, err = d.context()
	if err != nil {
		return nil, err
	}
	return ctx.Dial(service)
}

func (d *lazyZT) reset(failed zt.Context) {
	d.mu.Lock()
	var stale zt.Context
	if d.ctx == failed {
		stale = d.ctx
		d.ctx = nil
	}
	d.mu.Unlock()
	if stale != nil {
		stale.Close()
	}
}

func (d *lazyZT) context() (zt.Context, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx != nil {
		return d.ctx, nil
	}
	if d.base == "" {
		return nil, fmt.Errorf("ZT controller is not configured")
	}
	if d.src == nil {
		return nil, fmt.Errorf("dialing a .zt service requires an IAM identity")
	}
	ctx, err := fabric.Open(d.base, d.src, nil)
	if err != nil {
		return nil, err
	}
	if err := ctx.Authenticate(); err != nil {
		ctx.Close()
		return nil, fmt.Errorf("authenticate with fabric controller: %w", err)
	}
	d.ctx = ctx
	return ctx, nil
}

// iamTokenSource adapts visor's ONE IAM identity to the oauth2.TokenSource the
// fabric SDK takes. It holds no second credential: the clientId/clientSecret
// are the same ones egress uses, with no audience so the controller's ext-jwt
// verifier sees the plain machine token it expects.
type iamTokenSource struct{ identity *Identity }

func (s iamTokenSource) Token() (*oauth2.Token, error) {
	t, err := s.identity.Token()
	if err != nil {
		return nil, err
	}
	return &oauth2.Token{AccessToken: t, TokenType: "Bearer"}, nil
}
