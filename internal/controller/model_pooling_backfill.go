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

package controller

import (
	"context"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// poolingBackfillRetryAfter is how long backfillGGUFPoolingType waits before
// reading a header again after a failed read. A var so tests can shorten it.
var poolingBackfillRetryAfter = 10 * time.Minute

// poolingBackfillAttempt is what backfillGGUFPoolingType remembers about one
// Model and source: done once a read succeeded (whatever it learned), or the
// time of the last failed read.
type poolingBackfillAttempt struct {
	done     bool
	failedAt time.Time
}

// backfillGGUFPoolingType records status.gguf.poolingType on a Ready Model
// whose GGUF metadata was written by a controller older than the field
// (#2608). The controller parses a GGUF header only while status.gguf is nil,
// so a Model that went Ready before the upgrade would otherwise never get it,
// and an embedding InferenceService on it would get no --pooling at all: on a
// GGUF with no pooling_type, llama.cpp then uses pooling none and
// /v1/embeddings fails.
//
// read returns the metadata parsed from the Model's GGUF header. A Ready Model
// is reconciled on every event and resync, and a remote read is a network
// request, so per Model and source per controller process:
//   - a read that succeeds is never repeated, even when it learned nothing
//     (an unrecognized pooling value reads as ""), and
//   - a read that fails is repeated, but not within
//     poolingBackfillRetryAfter of the last failure, so a transient failure
//     recovers without a controller restart and an unreachable host is not
//     asked on every reconcile.
//
// The status is written only when the read learned a pooling type. A failed
// status write forgets the read and returns the error, so the reconcile is
// retried.
func (r *ModelReconciler) backfillGGUFPoolingType(
	ctx context.Context, model *inferencev1alpha1.Model, read func() (*inferencev1alpha1.GGUFMetadata, error),
) error {
	if model.Status.GGUF == nil || model.Status.GGUF.PoolingType != "" {
		return nil
	}
	key := string(model.UID) + "/" + model.Status.CacheKey
	if v, seen := r.poolingBackfillTried.Load(key); seen {
		last := v.(poolingBackfillAttempt)
		if last.done || time.Since(last.failedAt) < poolingBackfillRetryAfter {
			return nil
		}
	}

	logger := log.FromContext(ctx)
	meta, err := read()
	if err != nil {
		r.poolingBackfillTried.Store(key, poolingBackfillAttempt{failedAt: time.Now()})
		logger.Info("Could not re-read GGUF metadata to record its pooling type; will retry (non-fatal)",
			"retryAfter", poolingBackfillRetryAfter, "error", err)
		return nil
	}
	r.poolingBackfillTried.Store(key, poolingBackfillAttempt{done: true})
	if meta == nil || meta.PoolingType == "" {
		return nil
	}
	model.Status.GGUF.PoolingType = meta.PoolingType
	if err := r.Status().Update(ctx, model); err != nil {
		r.poolingBackfillTried.Delete(key)
		return err
	}
	logger.Info("Recorded the GGUF pooling type of a Model parsed before the field existed", "poolingType", meta.PoolingType)
	return nil
}

// readRemoteGGUFMetadata reads the header of an http(s) or s3 source, the two
// remote sources whose metadata the controller reads when the Model first
// goes Ready.
func (r *ModelReconciler) readRemoteGGUFMetadata(ctx context.Context, model *inferencev1alpha1.Model) (*inferencev1alpha1.GGUFMetadata, error) {
	if isS3Source(model.Spec.Source) {
		meta, _, err := r.parseS3GGUFMetadata(ctx, model)
		return meta, err
	}
	meta, _, err := r.parseRemoteGGUFMetadata(ctx, model)
	return meta, err
}
