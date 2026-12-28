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
	"math"
	"regexp"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	guardrailsv1 "github.com/defilantech/llmkube/api/guardrails/v1"
)

var guardrailsClassificationPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// guardrailsClient is the proxy's gRPC callout client. One lazy connection
// is created per Proxy; requests share it safely.
type guardrailsClient struct {
	conn    *grpc.ClientConn
	client  guardrailsv1.ClassifierClient
	timeout time.Duration
}

func newGuardrailsClient(cfg *Guardrails) (*guardrailsClient, error) {
	if cfg == nil {
		return nil, nil
	}
	if err := ValidateGuardrailsAddress(cfg.Address); err != nil {
		return nil, err
	}
	if err := ValidateGuardrailsTimeout(cfg.Timeout); err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(cfg.Address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("guardrails client: %w", err)
	}
	return &guardrailsClient{
		conn:    conn,
		client:  guardrailsv1.NewClassifierClient(conn),
		timeout: cfg.TimeoutOrDefault(),
	}, nil
}

// Classify sends the request text, model, and path to the guardrails service.
// Any transport error, timeout, or invalid response fails closed.
func (g *guardrailsClient) Classify(ctx context.Context, text, model, path string) (detection, *classificationError) {
	timeout := g.timeout
	if timeout <= 0 {
		timeout = DefaultGuardrailsTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := g.client.Classify(callCtx, &guardrailsv1.ClassifyRequest{
		Text:  text,
		Model: model,
		Path:  path,
	})
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return detection{}, &classificationError{Reason: "cancelled", Err: ctx.Err()}
		}
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
			return detection{}, &classificationError{Reason: classifierReasonTimeout, Err: err}
		}
		return detection{}, &classificationError{Reason: classifierReasonUnavailable, Err: err}
	}
	classification := resp.GetClassification()
	confidence := resp.GetConfidence()
	if math.IsNaN(confidence) || math.IsInf(confidence, 0) || confidence < 0 || confidence > 1 {
		return detection{}, &classificationError{Reason: classifierReasonInvalidResponse,
			Err: fmt.Errorf("guardrails confidence %v is outside [0,1]", confidence)}
	}
	if classification != "" && !guardrailsClassificationPattern.MatchString(classification) {
		return detection{}, &classificationError{Reason: classifierReasonInvalidResponse,
			Err: fmt.Errorf("guardrails classification %q is invalid", classification)}
	}
	if classification == "" {
		return detection{}, nil
	}
	return detection{Classification: classification, Confidence: confidence, Rule: "guardrails"}, nil
}

func (g *guardrailsClient) Close() error {
	if g == nil || g.conn == nil {
		return nil
	}
	return g.conn.Close()
}
