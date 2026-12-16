/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package router

import (
	"context"
	"net"
	"testing"
	"time"

	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestIssue2701ReviveBackendHoldsAddressUntilStart reproduces the flake's port
// theft deterministically: a rival listener takes any address the drained
// member released. On the base code the rival binds the member's address and
// the member's start fails with "address already in use"; with the member's
// listener held from construction the rival cannot take it and the requests
// are served.
func TestIssue2701ReviveBackendHoldsAddressUntilStart(t *testing.T) {
	rb := newReviveBackend(t)
	route := issue2647RouteOn("coder-svc", 2, rb)
	c := issue2647Cluster(t, func(ctx context.Context, cl client.WithWatch, svc string, n int) error {
		if svc == "coder-svc" && n == 2 {
			if thief, err := net.Listen("tcp", rb.addr); err == nil {
				defer func() { _ = thief.Close() }()
			}
		}
		return route(ctx, cl, svc, n)
	},
		memberISVC("coder", ptr.To(int32(0)), "Stopped"),
		memberISVC("judge", ptr.To(int32(1)), modelReadyPhase),
		memberSlice("judge-slice", "judge-svc", ptr.To(true)),
	)
	cfg := issue2579Config(false, rb.url(), newFakeBackend(t).URL(), 10*time.Second)
	for i := range cfg.Backends {
		cfg.Backends[i].Pool.Services = map[string]string{"coder": "coder-svc", "judge": "judge-svc"}
	}
	r := newIssue2647Router(t, NewKubeMemberController(c, time.Millisecond), cfg, rb, nil)

	chans := make([]<-chan issue2647Result, 3)
	for i := range chans {
		chans[i] = r.send(t.Context(), "work", "")
	}
	results := make([]issue2647Result, 3)
	for i, ch := range chans {
		results[i] = <-ch
	}
	r.assertServed(results, "coder", rb)
	if got := r.dials.count(); got != 3 {
		t.Errorf("coder dialed %d times, want 3", got)
	}
}
