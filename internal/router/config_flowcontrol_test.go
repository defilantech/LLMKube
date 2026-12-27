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
	"errors"
	"strings"
	"testing"
	"time"
)

func flowControlTestConfig(fc *FlowControl) *Config {
	return &Config{
		Backends:     []Backend{{Name: "b", Tier: "local", Address: "http://127.0.0.1:1"}},
		DefaultRoute: "b",
		Policy:       Policy{FlowControl: fc},
	}
}

func validFlowControl() *FlowControl {
	return &FlowControl{
		MaxWait:  time.Second,
		Backends: []FlowBackend{{Name: "b", MaxConcurrent: 1, MaxQueueDepth: 2}},
	}
}

func TestFlowControlConfigValidate(t *testing.T) {
	if err := flowControlTestConfig(validFlowControl()).Validate(); err != nil {
		t.Fatalf("valid flow control config rejected: %v", err)
	}
	// A tier entry with no maxWait inherits the policy maxWait.
	inherit := validFlowControl()
	inherit.Tiers = []FlowTier{{Name: FlowPriorityBatch}}
	if err := flowControlTestConfig(inherit).Validate(); err != nil {
		t.Fatalf("tier without maxWait rejected: %v", err)
	}
	if got := inherit.waitFor(FlowPriorityBatch); got != inherit.MaxWait {
		t.Errorf("waitFor(batch) = %s, want inherited %s", got, inherit.MaxWait)
	}
	off := flowControlTestConfig(nil)
	if err := off.Validate(); err != nil {
		t.Fatalf("flow control off config rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(c *Config)
		want   string
		errIs  error
	}{
		{
			name: "rule priority without flowControl",
			mutate: func(c *Config) {
				c.Rules = []Rule{{Name: "r", Route: RuleRoute{Backends: []string{"b"}}, Priority: FlowPriorityBatch}}
			},
			want: "priority requires policy.flowControl",
		},
		{
			name: "invalid rule priority",
			mutate: func(c *Config) {
				c.Policy.FlowControl = validFlowControl()
				c.Rules = []Rule{{Name: "r", Route: RuleRoute{Backends: []string{"b"}}, Priority: "urgent"}}
			},
			want: "priority \"urgent\" must be one of",
		},
		{
			name: "invalid defaultPriority",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.DefaultPriority = "urgent"
				c.Policy.FlowControl = fc
			},
			want: "defaultPriority",
		},
		{
			name: "invalid priorityHeader token",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.PriorityHeader = "x priority"
				c.Policy.FlowControl = fc
			},
			want: "priorityHeader",
		},
		{
			name: "credential priorityHeader",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.PriorityHeader = "Authorization"
				c.Policy.FlowControl = fc
			},
			want: "carries a credential",
		},
		{
			name: "credential tenantHeader",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.TenantHeader = "Authorization"
				c.Policy.FlowControl = fc
			},
			want: "carries a credential",
		},
		{
			name: "missing maxWait",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.MaxWait = 0
				c.Policy.FlowControl = fc
			},
			want: "maxWait",
		},
		{
			name: "maxWait too short",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.MaxWait = 50 * time.Millisecond
				c.Policy.FlowControl = fc
			},
			want: "maxWait",
		},
		{
			name: "maxWait too long",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.MaxWait = 31 * time.Minute
				c.Policy.FlowControl = fc
			},
			want: "maxWait",
		},
		{
			name: "tier name invalid",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Tiers = []FlowTier{{Name: "urgent", MaxWait: time.Second}}
				c.Policy.FlowControl = fc
			},
			want: "tiers[0]",
		},
		{
			name: "tier duplicate",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Tiers = []FlowTier{
					{Name: FlowPriorityBatch, MaxWait: time.Second},
					{Name: FlowPriorityBatch, MaxWait: time.Second},
				}
				c.Policy.FlowControl = fc
			},
			want: "duplicate tier",
		},
		{
			name: "tier maxWait invalid",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Tiers = []FlowTier{{Name: FlowPriorityBatch, MaxWait: 50 * time.Millisecond}}
				c.Policy.FlowControl = fc
			},
			want: "tiers[0]",
		},
		{
			name: "no backends",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Backends = nil
				c.Policy.FlowControl = fc
			},
			want: "backends must be non-empty",
		},
		{
			name: "empty backend name",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Backends = []FlowBackend{{Name: "", MaxConcurrent: 1}}
				c.Policy.FlowControl = fc
			},
			want: "backends[0]: name is required",
		},
		{
			name: "duplicate backend bound",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Backends = []FlowBackend{
					{Name: "b", MaxConcurrent: 1},
					{Name: "b", MaxConcurrent: 2},
				}
				c.Policy.FlowControl = fc
			},
			want: "duplicate backend",
		},
		{
			name: "unknown backend",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Backends = []FlowBackend{{Name: "missing", MaxConcurrent: 1}}
				c.Policy.FlowControl = fc
			},
			want:  "does not name an existing backend",
			errIs: ErrUnknownBackend,
		},
		{
			name: "maxConcurrent zero",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Backends = []FlowBackend{{Name: "b", MaxConcurrent: 0}}
				c.Policy.FlowControl = fc
			},
			want: "maxConcurrent",
		},
		{
			name: "negative queue depth",
			mutate: func(c *Config) {
				fc := validFlowControl()
				fc.Backends = []FlowBackend{{Name: "b", MaxConcurrent: 1, MaxQueueDepth: -1}}
				c.Policy.FlowControl = fc
			},
			want: "maxQueueDepth",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := flowControlTestConfig(nil)
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate accepted invalid config, want error containing %q", tc.want)
			}
			if got := err.Error(); !strings.Contains(got, tc.want) {
				t.Fatalf("Validate error = %q, want substring %q", got, tc.want)
			}
			if tc.errIs != nil && !errors.Is(err, tc.errIs) {
				t.Fatalf("Validate error = %v, want errors.Is %v", err, tc.errIs)
			}
		})
	}
}
