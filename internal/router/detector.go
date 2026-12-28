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
	"regexp"
	"strconv"
	"strings"
)

// detection is one classifier finding: the classification label, its
// confidence score in [0,1], and the rule that produced it.
type detection struct {
	Classification string
	Confidence     float64
	Rule           string
}

const (
	detectorConfidenceSSN     = 0.98
	detectorConfidenceCard    = 0.97
	detectorConfidenceSecret  = 0.95
	detectorConfidencePHI     = 0.70
	detectorClassificationPII = "pii"
	detectorClassificationPHI = "phi"
)

var (
	ssnPattern        = regexp.MustCompile(`\b(?:[0-9]{3}-[0-9]{2}-[0-9]{4}|[0-9]{3} [0-9]{2} [0-9]{4}|[0-9]{9})\b`)
	cardPattern       = regexp.MustCompile(`\b[0-9](?:[0-9 -]{11,25})[0-9]\b`)
	openAIPattern     = regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{20,}\b`)
	awsKeyPattern     = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	githubToken       = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`)
	slackToken        = regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`)
	googleAPIKey      = regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)
	privateKeyPattern = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`)
	phiPattern        = regexp.MustCompile(`(?i)\b(?:mrn|medical record(?: number)?|patient(?: id)?|date of birth|dob|icd-?10|diagnosis|prescription|hipaa|protected health information)\b`)
)

// detectorScanner accumulates the best built-in detector finding for each
// classification label across the decoded request text values it is fed.
type detectorScanner struct {
	best map[string]detection
}

func newDetectorScanner() *detectorScanner {
	return &detectorScanner{best: make(map[string]detection)}
}

// Scan checks one decoded request text value. Values are scanned
// independently; the detector is a heuristic, not a complete PII guarantee.
func (s *detectorScanner) Scan(text string) {
	if text == "" {
		return
	}
	if hasValidSSN(text) {
		s.consider(detection{Classification: detectorClassificationPII, Confidence: detectorConfidenceSSN, Rule: "ssn"})
	}
	if hasValidCard(text) {
		s.consider(detection{Classification: detectorClassificationPII, Confidence: detectorConfidenceCard, Rule: "payment-card"})
	}
	for _, m := range []struct {
		re   *regexp.Regexp
		rule string
	}{
		{openAIPattern, "openai-secret"},
		{awsKeyPattern, "aws-access-key"},
		{githubToken, "github-token"},
		{slackToken, "slack-token"},
		{googleAPIKey, "google-api-key"},
		{privateKeyPattern, "private-key"},
	} {
		if m.re.MatchString(text) {
			s.consider(detection{Classification: detectorClassificationPII, Confidence: detectorConfidenceSecret, Rule: m.rule})
		}
	}
	if phiPattern.MatchString(text) {
		s.consider(detection{Classification: detectorClassificationPHI, Confidence: detectorConfidencePHI, Rule: "phi-keyword"})
	}
}

func (s *detectorScanner) consider(d detection) {
	if s.best == nil {
		s.best = make(map[string]detection)
	}
	current, ok := s.best[d.Classification]
	if !ok || betterDetection(d, current) {
		s.best[d.Classification] = d
	}
}

// Results returns the best finding per label, at most one pii and one phi, in
// deterministic order.
func (s *detectorScanner) Results() []detection {
	out := make([]detection, 0, len(s.best))
	for _, label := range []string{detectorClassificationPII, detectorClassificationPHI} {
		if d, ok := s.best[label]; ok {
			out = append(out, d)
		}
	}
	return out
}

func betterDetection(a, b detection) bool {
	if a.Confidence != b.Confidence {
		return a.Confidence > b.Confidence
	}
	if a.Classification != b.Classification {
		return a.Classification == detectorClassificationPHI
	}
	return false
}

func hasValidSSN(text string) bool {
	for _, match := range ssnPattern.FindAllStringIndex(text, -1) {
		start, end := match[0], match[1]
		candidate := text[start:end]
		contiguous := !strings.ContainsAny(candidate, "- ")
		if contiguous && ((start > 0 && text[start-1] == '.') || (end < len(text) && text[end] == '.')) {
			continue
		}
		digits := strings.NewReplacer("-", "", " ", "").Replace(candidate)
		if len(digits) != 9 {
			continue
		}
		area, errA := strconv.Atoi(digits[:3])
		group, errB := strconv.Atoi(digits[3:5])
		serial, errC := strconv.Atoi(digits[5:])
		if errA != nil || errB != nil || errC != nil {
			continue
		}
		if area == 0 || area == 666 || area >= 900 {
			continue
		}
		if group == 0 || serial == 0 {
			continue
		}
		return true
	}
	return false
}

func hasValidCard(text string) bool {
	for _, candidate := range cardPattern.FindAllString(text, -1) {
		digits := strings.NewReplacer(" ", "", "-", "").Replace(candidate)
		if len(digits) < 13 || len(digits) > 19 {
			continue
		}
		if luhnValid(digits) {
			return true
		}
	}
	return false
}

func luhnValid(digits string) bool {
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		c := digits[i]
		if c < '0' || c > '9' {
			return false
		}
		d := int(c - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
