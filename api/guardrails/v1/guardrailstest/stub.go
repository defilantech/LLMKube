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

// Package guardrailstest provides a stub gRPC server implementing the
// llmkube.guardrails.v1.Classifier contract for tests and local smoke checks.
package guardrailstest

import (
	"context"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"

	guardrailsv1 "github.com/defilantech/llmkube/api/guardrails/v1"
)

// Stub is a configurable ClassifierServer. Its fields may be set before or
// between requests; requests are recorded under a mutex.
type Stub struct {
	guardrailsv1.UnimplementedClassifierServer

	mu             sync.Mutex
	classification string
	confidence     float64
	delay          time.Duration
	err            error
	requests       []*guardrailsv1.ClassifyRequest
}

// NewStub returns a stub that answers with classification and confidence.
func NewStub(classification string, confidence float64) *Stub {
	return &Stub{classification: classification, confidence: confidence}
}

// SetError makes Classify return err.
func (s *Stub) SetError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// SetDelay makes Classify wait before answering, honoring context cancellation.
func (s *Stub) SetDelay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay = d
}

// SetResponse replaces the classification and confidence answer.
func (s *Stub) SetResponse(classification string, confidence float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.classification = classification
	s.confidence = confidence
}

// Requests returns a copy of the requests received so far.
func (s *Stub) Requests() []*guardrailsv1.ClassifyRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*guardrailsv1.ClassifyRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

// Classify implements guardrailsv1.ClassifierServer.
func (s *Stub) Classify(ctx context.Context, req *guardrailsv1.ClassifyRequest) (*guardrailsv1.ClassifyResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	delay := s.delay
	err := s.err
	classification := s.classification
	confidence := s.confidence
	s.mu.Unlock()

	if delay > 0 {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if err != nil {
		return nil, err
	}
	return &guardrailsv1.ClassifyResponse{
		Classification: classification,
		Confidence:     confidence,
	}, nil
}

// Start listens on 127.0.0.1:0, serves the stub, and returns its address and
// a stop function. The server accepts messages up to 64 MiB so tests can
// exercise the proxy request-body cap.
func (s *Stub) Start() (addr string, stop func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(64 << 20))
	guardrailsv1.RegisterClassifierServer(srv, s)
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() {
		srv.Stop()
		_ = ln.Close()
	}, nil
}
