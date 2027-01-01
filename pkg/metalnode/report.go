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

// Package metalnode is the wire contract between the metal-agent and the
// MetalNode controller. The agent never writes its MetalNode: it renews a
// coordination.k8s.io Lease and carries what it knows in one JSON annotation
// on that Lease. The controller reads the annotation, treats every field as a
// claim, copies the facts into MetalNode status and verifies the addresses
// with a dial-back. Both sides import this package so the JSON keys cannot
// drift apart.
package metalnode

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/netip"
	"unicode"
	"unicode/utf8"
)

// ReportAnnotation is the Lease annotation that carries the agent's Report.
const ReportAnnotation = "llmkube.ai/metal-node-report"

// Candidate sources, in the vocabulary the agent's address selection uses.
const (
	SourceOverride   = "override"
	SourceTailnet    = "tailnet"
	SourceLAN        = "lan"
	SourceDockerHost = "docker-host"
)

// Keep-awake modes, the agent's --keep-awake values: when the agent holds the
// macOS power assertion that keeps the Mac out of system sleep.
const (
	// KeepAwakeServing holds it while an engine runs, starts or is owed a
	// restart.
	KeepAwakeServing = "serving"
	// KeepAwakeAlways holds it while the agent runs.
	KeepAwakeAlways = "always"
	// KeepAwakeNever never holds it.
	KeepAwakeNever = "never"
)

const (
	// MaxAnnotationBytes bounds the annotation the controller will decode.
	// A full report with MaxCandidates addresses and an ingress certificate
	// is about 3 KiB.
	MaxAnnotationBytes = 8 * 1024
	// MaxCandidates bounds the addresses one report may carry, which also
	// bounds the verifier pod's run time (one short probe per address).
	MaxCandidates = 16

	// MinIngressPort is the lowest ingress port a report may carry. The
	// controller dials the reported port from inside the cluster, so a
	// privileged port (22, 443, ...) is refused outright.
	MinIngressPort = 1024

	// MaxIngressCertLength bounds the report's ingressCert (base64). The
	// agent's P-256 certificate is under 800 characters.
	MaxIngressCertLength = 3072

	// IngressHostnameSuffix follows the MetalNode UID in the DNS name the
	// agent's ingress certificate carries (see IngressHostname). .invalid is
	// reserved (RFC 6761), so no public CA issues a name under it and the
	// name never resolves: the verifier pins it to each candidate address.
	IngressHostnameSuffix = ".metal-node.llmkube.invalid"

	maxShortString = 128
	maxSource      = 32
)

// IngressHostname is the DNS name that binds the agent's ingress certificate
// to one MetalNode: the MetalNode's UID under IngressHostnameSuffix. The
// dial-back verifier completes TLS only with a server whose certificate names
// it, so a server other than this Mac's ingress cannot pass for it even when
// the agent reports that server's address and key.
func IngressHostname(metalNodeUID string) string {
	return metalNodeUID + IngressHostnameSuffix
}

// Report is what the agent tells the cluster about itself. Every field is a
// claim made by the Mac.
type Report struct {
	Version      string      `json:"version,omitempty"`
	Chip         string      `json:"chip,omitempty"`
	MemoryBytes  int64       `json:"memoryBytes,omitempty"`
	GPUCores     int32       `json:"gpuCores,omitempty"`
	MetalVersion string      `json:"metalVersion,omitempty"`
	IngressPort  int32       `json:"ingressPort,omitempty"`
	IngressSPKI  string      `json:"ingressSPKI,omitempty"`
	Candidates   []Candidate `json:"candidates,omitempty"`
	// IngressCert is the certificate the ingress serves, DER in standard
	// base64. Its public key is the one IngressSPKI pins, and it names
	// IngressHostname of the MetalNode the agent reports to. Agents before
	// this field reported only the pin.
	IngressCert string `json:"ingressCert,omitempty"`
	// KeepAwake is the agent's --keep-awake mode, one of the KeepAwake*
	// constants; empty on a host without power assertions.
	KeepAwake string `json:"keepAwake,omitempty"`
	// SleepPrevented is true while the agent holds the power assertion.
	SleepPrevented bool `json:"sleepPrevented,omitempty"`
}

// Candidate is one address the agent believes the cluster can reach it at,
// in the agent's order of preference.
type Candidate struct {
	Address string `json:"address"`
	Source  string `json:"source"`
}

// Encode renders r as the annotation value.
func Encode(r Report) (string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("encode metal node report: %w", err)
	}
	return string(raw), nil
}

// Decode parses and validates an annotation value. Its errors never quote
// the agent's values, so a caller can put them in status as they are. Unknown fields are
// ignored, so an older controller still reads a newer agent's report.
// Candidate addresses come back in canonical form (IPv4 never as 4-in-6).
// The SPKI pin's format is the consumer's to check, against the same rule
// the relay applies, and so is the ingress certificate's content.
func Decode(raw string) (Report, error) {
	if len(raw) > MaxAnnotationBytes {
		return Report{}, fmt.Errorf("report is %d bytes, over the %d bytes allowed", len(raw), MaxAnnotationBytes)
	}
	var r Report
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return Report{}, fmt.Errorf("decode metal node report: %w", err)
	}
	if err := r.validate(); err != nil {
		return Report{}, err
	}
	return r, nil
}

func (r *Report) validate() error {
	if r.IngressPort != 0 && (r.IngressPort < MinIngressPort || r.IngressPort > 65535) {
		return fmt.Errorf("ingressPort %d must be 0 (no ingress) or %d-65535", r.IngressPort, MinIngressPort)
	}
	if r.MemoryBytes < 0 {
		return fmt.Errorf("memoryBytes %d is negative", r.MemoryBytes)
	}
	if r.GPUCores < 0 {
		return fmt.Errorf("gpuCores %d is negative", r.GPUCores)
	}
	for _, f := range []struct {
		name, value string
	}{
		{"version", r.Version},
		{"chip", r.Chip},
		{"metalVersion", r.MetalVersion},
		{"ingressSPKI", r.IngressSPKI},
	} {
		if err := checkPrintable(f.name, f.value, maxShortString); err != nil {
			return err
		}
	}
	if len(r.IngressCert) > MaxIngressCertLength {
		return fmt.Errorf("ingressCert is %d characters, over the %d allowed", len(r.IngressCert), MaxIngressCertLength)
	}
	if _, err := base64.StdEncoding.Strict().DecodeString(r.IngressCert); err != nil {
		return fmt.Errorf("ingressCert is not standard base64")
	}
	switch r.KeepAwake {
	case "", KeepAwakeServing, KeepAwakeAlways, KeepAwakeNever:
	default:
		return fmt.Errorf("keepAwake must be %s, %s or %s", KeepAwakeServing, KeepAwakeAlways, KeepAwakeNever)
	}
	if len(r.Candidates) > MaxCandidates {
		return fmt.Errorf("candidates has %d entries, over the %d allowed", len(r.Candidates), MaxCandidates)
	}
	for i := range r.Candidates {
		c := &r.Candidates[i]
		addr, err := netip.ParseAddr(c.Address)
		if err != nil || addr.Zone() != "" {
			return fmt.Errorf("candidates[%d].address is not an IP address", i)
		}
		c.Address = addr.Unmap().String()
		if !validSource(c.Source) {
			return fmt.Errorf("candidates[%d].source must be 1-%d lowercase letters, digits or '-'", i, maxSource)
		}
	}
	return nil
}

// checkPrintable bounds a free-text claim before it reaches MetalNode status
// and the kubectl printer columns. Only printable characters are allowed
// (unicode.IsPrint): control characters, C1 controls, and format characters
// such as bidi overrides and zero-width spaces are rejected, since they could
// make `kubectl get mn` show something other than what is stored.
func checkPrintable(name, value string, limit int) error {
	if len(value) > limit {
		return fmt.Errorf("%s is %d bytes, over the %d allowed", name, len(value), limit)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s is not valid UTF-8", name)
	}
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("%s contains a non-printable character", name)
		}
	}
	return nil
}

// Printable reports whether r may appear in a report's free-text fields; the
// agent strips anything else before it reports.
func Printable(r rune) bool { return unicode.IsPrint(r) }

func validSource(s string) bool {
	if s == "" || len(s) > maxSource {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}
