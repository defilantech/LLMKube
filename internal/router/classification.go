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
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Classification source values reported in audit logs and metrics.
const (
	classificationSourceHeader     = "header"
	classificationSourceDetector   = "detector"
	classificationSourceGuardrails = "guardrails"
)

// Classifier error reasons; these are the bounded labels of
// llmkube_router_classifier_errors_total.
const (
	classifierReasonTimeout         = "timeout"
	classifierReasonUnavailable     = "unavailable"
	classifierReasonInvalidResponse = "invalid_response"
	classifierReasonInvalidRequest  = "invalid_request"
)

// classificationError reports why classification failed. Any non-nil error
// from classifyRequest rejects the request closed: no routing decision is
// made and no backend is contacted.
type classificationError struct {
	Reason string
	Err    error
}

func (e *classificationError) Error() string {
	if e != nil && e.Err != nil {
		return e.Err.Error()
	}
	if e != nil {
		return e.Reason
	}
	return "classification failed"
}

func (e *classificationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// classificationCandidate is one content-classification finding.
type classificationCandidate struct {
	Classification string
	Source         string
	Confidence     float64
	Scored         bool
}

func sourceRank(source string) int {
	switch source {
	case classificationSourceGuardrails:
		return 2
	case classificationSourceDetector:
		return 1
	default:
		return 0
	}
}

func candidatePreferred(a, b classificationCandidate, sensitive map[string]bool) bool {
	aSensitive, bSensitive := sensitive[a.Classification], sensitive[b.Classification]
	if aSensitive != bSensitive {
		return aSensitive
	}
	if a.Confidence != b.Confidence {
		return a.Confidence > b.Confidence
	}
	if ra, rb := sourceRank(a.Source), sourceRank(b.Source); ra != rb {
		return ra > rb
	}
	return a.Classification < b.Classification
}

func applyClassification(f *RequestFeatures, c classificationCandidate) {
	f.Classification = c.Classification
	f.ClassificationSource = c.Source
	f.ClassificationConfidence = c.Confidence
	f.ClassificationScored = c.Scored
}

func clearClassification(f *RequestFeatures) {
	f.Classification = ""
	f.ClassificationSource = ""
	f.ClassificationConfidence = 0
	f.ClassificationScored = false
}

// classifyRequest resolves the request classification in detector and hybrid
// modes. It returns nil in header-only mode, leaving extractFeatures' header
// value untouched. Any guardrails call failure returns a classificationError
// so no routing decision is made.
func (p *Proxy) classifyRequest(ctx context.Context, body []byte, r *http.Request, path string, f *RequestFeatures) *classificationError {
	mode := strings.ToLower(strings.TrimSpace(p.cfg.Policy.Classification.Mode))
	if mode == "" || mode == classificationModeHeaderOnly {
		return nil
	}

	header := f.Classification
	clearClassification(f)
	if mode != classificationModeDetector && mode != classificationModeHybrid {
		return &classificationError{Reason: classifierReasonInvalidRequest,
			Err: fmt.Errorf("unknown classification mode %q", mode)}
	}

	gcfg := p.cfg.Policy.Classification.Guardrails
	scanner := newDetectorScanner()
	var text strings.Builder
	collectText := gcfg != nil
	firstText := true
	err := WalkRequestText(body, r.Header.Get("Content-Type"), func(s string) {
		scanner.Scan(s)
		if collectText {
			if !firstText {
				text.WriteByte('\n')
			}
			text.WriteString(s)
			firstText = false
		}
	})
	if err != nil {
		return &classificationError{Reason: classifierReasonInvalidRequest, Err: err}
	}

	var candidates []classificationCandidate
	for _, d := range scanner.Results() {
		candidates = append(candidates, classificationCandidate{
			Classification: d.Classification,
			Source:         classificationSourceDetector,
			Confidence:     d.Confidence,
			Scored:         true,
		})
	}
	if gcfg != nil {
		if p.guardrailsErr != nil {
			return &classificationError{Reason: classifierReasonUnavailable, Err: p.guardrailsErr}
		}
		if p.guardrails == nil {
			return &classificationError{Reason: classifierReasonUnavailable,
				Err: errors.New("guardrails client is not initialized")}
		}
		d, err := p.guardrails.Classify(ctx, text.String(), f.Model, path)
		if err != nil {
			return err
		}
		if d.Classification != "" {
			candidates = append(candidates, classificationCandidate{
				Classification: d.Classification,
				Source:         classificationSourceGuardrails,
				Confidence:     d.Confidence,
				Scored:         true,
			})
		}
	}

	sensitive := p.cfg.SensitiveSet()
	var content *classificationCandidate
	for i := range candidates {
		c := &candidates[i]
		if content == nil || candidatePreferred(*c, *content, sensitive) {
			content = c
		}
	}

	if mode == classificationModeDetector {
		if content != nil {
			applyClassification(f, *content)
		}
		return nil
	}

	// Hybrid: a sensitive header wins. A non-sensitive header is elevated
	// by a sensitive content finding; without a header the content finding
	// is used.
	if header != "" {
		if sensitive[header] || content == nil || !sensitive[content.Classification] {
			f.Classification = header
			f.ClassificationSource = classificationSourceHeader
			return nil
		}
		applyClassification(f, *content)
		return nil
	}
	if content != nil {
		applyClassification(f, *content)
	}
	return nil
}
