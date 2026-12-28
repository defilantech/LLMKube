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
	"strings"
	"testing"
	"time"
)

func detectOne(text string) (detection, bool) {
	s := newDetectorScanner()
	s.Scan(text)
	results := s.Results()
	if len(results) == 0 {
		return detection{}, false
	}
	best := results[0]
	for _, d := range results[1:] {
		if betterDetection(d, best) {
			best = d
		}
	}
	return best, true
}

func TestDetectorSSN(t *testing.T) {
	valid := []string{
		"my ssn is 123-45-6789",
		"SSN: 001-01-0001",
		"857-80-1234",
		"my ssn is 123456789",
		"my ssn is 123 45 6789",
	}
	for _, text := range valid {
		d, ok := detectOne(text)
		if !ok || d.Classification != "pii" || d.Rule != "ssn" || d.Confidence != detectorConfidenceSSN {
			t.Errorf("detect(%q) = %+v ok=%v, want pii ssn confidence %v", text, d, ok, detectorConfidenceSSN)
		}
	}
	invalid := []string{
		"000-12-3456",
		"666-12-3456",
		"900-12-3456",
		"123-00-6789",
		"123-45-0000",
		"000123456",
		"666123456",
		"900123456",
		"123006789",
		"123450000",
		"1234567890",
		"123 45 67890",
		"0.123456789",
		"123456789.5",
		"not an ssn",
	}
	for _, text := range invalid {
		if d, ok := detectOne(text); ok {
			t.Errorf("detect(%q) = %+v, want no detection", text, d)
		}
	}
}

func TestDetectorPaymentCardLuhn(t *testing.T) {
	valid := []string{
		"card 4111 1111 1111 1111",
		"4111-1111-1111-1111",
		"4242424242424242",
		"amex 378282246310005",
	}
	for _, text := range valid {
		d, ok := detectOne(text)
		if !ok || d.Classification != "pii" || d.Rule != "payment-card" || d.Confidence != detectorConfidenceCard {
			t.Errorf("detect(%q) = %+v ok=%v, want pii payment-card confidence %v", text, d, ok, detectorConfidenceCard)
		}
	}
	for _, text := range []string{"4111 1111 1111 1112", "1234 5678 9012 3456", "order 1234567890"} {
		if d, ok := detectOne(text); ok {
			t.Errorf("detect(%q) = %+v, want no detection", text, d)
		}
	}
}

func TestDetectorAPISecrets(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"openai", "key sk-abcdefghijklmnopqrstuvwx"},
		{"aws", "AKIAIOSFODNN7EXAMPLE"},
		{"github", "ghp_abcdefghijklmnopqrstuvwx"},
		{"slack", "xoxb-1234567890-abc"},
		{"google", "AIzaSyA12345678901234567890123456789012"},
		{"private key", "-----BEGIN RSA PRIVATE KEY-----"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, ok := detectOne(tc.text)
			if !ok || d.Classification != "pii" || d.Confidence != detectorConfidenceSecret {
				t.Errorf("detect(%q) = %+v ok=%v, want pii secret confidence %v", tc.text, d, ok, detectorConfidenceSecret)
			}
		})
	}
	if _, ok := detectOne("sk-short"); ok {
		t.Error("short sk- string should not match an API secret")
	}
}

func TestDetectorPHIMarkers(t *testing.T) {
	for _, text := range []string{
		"patient MRN 123456",
		"medical record number 42",
		"date of birth 1980-01-02",
		"diagnosis: ICD-10 code",
		"prescription refill",
		"protected health information",
	} {
		d, ok := detectOne(text)
		if !ok || d.Classification != "phi" || d.Confidence != detectorConfidencePHI {
			t.Errorf("detect(%q) = %+v ok=%v, want phi confidence %v", text, d, ok, detectorConfidencePHI)
		}
	}
	if d, ok := detectOne("hello world"); ok {
		t.Errorf("plain text detected as %+v", d)
	}
}

func TestDetectorBestMatch(t *testing.T) {
	d, ok := detectOne("patient 123-45-6789")
	if !ok {
		t.Fatal("expected detection")
	}
	if d.Classification != "pii" || d.Rule != "ssn" {
		t.Errorf("detect combined = %+v, want pii ssn", d)
	}
	if !betterDetection(detection{Classification: "phi", Confidence: 0.7}, detection{Classification: "pii", Confidence: 0.7}) {
		t.Error("equal confidence should prefer phi")
	}
}

func TestDetectorRetainsPerLabelFindings(t *testing.T) {
	s := newDetectorScanner()
	s.Scan("patient 123-45-6789")
	results := s.Results()
	if len(results) != 2 {
		t.Fatalf("Results() = %+v, want two findings (pii and phi)", results)
	}
	got := map[string]detection{}
	for _, d := range results {
		got[d.Classification] = d
	}
	if d := got["pii"]; d.Rule != "ssn" || d.Confidence != detectorConfidenceSSN {
		t.Errorf("pii finding = %+v, want ssn confidence %v", d, detectorConfidenceSSN)
	}
	if d := got["phi"]; d.Rule != "phi-keyword" || d.Confidence != detectorConfidencePHI {
		t.Errorf("phi finding = %+v, want phi-keyword confidence %v", d, detectorConfidencePHI)
	}
}

func TestDetectorScanLargePayloadBudget(t *testing.T) {
	text := strings.Repeat("hello world ", 80_000) + " 123-45-6789"
	start := time.Now()
	d, ok := detectOne(text)
	elapsed := time.Since(start)
	if !ok || d.Classification != "pii" {
		t.Fatalf("large payload detection = %+v ok=%v, want pii", d, ok)
	}
	if elapsed > 2*time.Second {
		t.Errorf("detector scan of %d bytes took %s, want <= 2s", len(text), elapsed)
	}
}

func BenchmarkDetectorScan(b *testing.B) {
	text := strings.Repeat("The customer wrote: please summarize this ticket. ", 100) + " SSN 123-45-6789"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s := newDetectorScanner()
		s.Scan(text)
		if len(s.Results()) == 0 {
			b.Fatal("expected detection")
		}
	}
}
