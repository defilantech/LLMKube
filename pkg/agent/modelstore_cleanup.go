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
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/defilantech/llmkube/api/v1alpha1"
)

// Values of MetalAgentConfig.ModelStoreCleanup (--model-store-cleanup).
const (
	// ModelStoreCleanupOff never deletes a model from the store.
	ModelStoreCleanupOff = "off"
	// ModelStoreCleanupDryRun logs what ModelStoreCleanupDelete would delete.
	ModelStoreCleanupDryRun = "dry-run"
	// ModelStoreCleanupDelete deletes downloads no Model references.
	ModelStoreCleanupDelete = "delete"
)

// DefaultModelStoreCleanupGrace is the default of --model-store-cleanup-grace.
const DefaultModelStoreCleanupGrace = 24 * time.Hour

// modelStoreCleanupInterval is how often the cleanup looks for downloads no
// Model references.
const modelStoreCleanupInterval = 10 * time.Minute

// downloadRecordSuffix ends the name of every download record in the store.
const downloadRecordSuffix = ".modelref"

// downloadRecord is a sidecar beside a file the agent downloaded, naming one
// Model it was downloaded for. The store layout (<store>/<model>/<file>) has
// no namespace, so without it nothing tells which Model a file belongs to, or
// a download from a file its owner placed by hand. Each Model has a record of
// its own, so agents sharing a store never rewrite each other's (#2409).
type downloadRecord struct {
	// APIServer keeps agents of different clusters that share a store apart:
	// a Model absent from this cluster says nothing about another's.
	APIServer string `json:"apiServer"`
	Namespace string `json:"namespace"`
	Model     string `json:"model"`
	File      string `json:"file"`
	// Size and ModTime identify the bytes the agent published. Zero until a
	// download completes. A file that differs is not the agent's to delete.
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	// ClaimedAt is when a start last used the file for this Model.
	ClaimedAt time.Time `json:"claimedAt"`
}

func (r *downloadRecord) describes(fi os.FileInfo) bool {
	return fi != nil && fi.Mode().IsRegular() && r.Size > 0 &&
		r.Size == fi.Size() && r.ModTime.Equal(fi.ModTime())
}

// storedRecord is a downloadRecord and the path it was read from.
type storedRecord struct {
	downloadRecord
	path string
}

// slot is the downloaded file the record is about. It comes from where the
// record sits, never from a path inside it.
func (r *storedRecord) slot() string {
	return filepath.Join(filepath.Dir(r.path), r.File)
}

// downloadRecords reads and writes the download records of one model store.
// mu makes a start's claim and the cleanup's delete exclude each other.
type downloadRecords struct {
	mu        sync.Mutex
	store     string
	apiServer string
	logger    *zap.SugaredLogger
	now       func() time.Time
	lstat     func(string) (os.FileInfo, error) // os.Lstat; a seam for tests
}

func newDownloadRecords(store, apiServer string, logger *zap.SugaredLogger) *downloadRecords {
	return &downloadRecords{store: store, apiServer: apiServer, logger: logger, now: time.Now, lstat: os.Lstat}
}

// WithDownloadRecords makes the executor record which Model each download is
// for, which the model store cleanup needs.
func WithDownloadRecords(r *downloadRecords) Option {
	return func(e *MetalExecutor) {
		e.downloadRecords = r
	}
}

func (s *downloadRecords) recordPath(slot, namespace, model string) string {
	sum := sha256.Sum256([]byte(s.apiServer + "\x00" + namespace + "\x00" + model))
	name := "." + filepath.Base(slot) + "." + hex.EncodeToString(sum[:])[:12] + downloadRecordSuffix
	return filepath.Join(filepath.Dir(slot), name)
}

// claim records, before a start uses the slot, that the Model needs it. A file
// already there that no record describes was placed by hand or downloaded by an
// agent that kept no records; it stays unrecorded, so it is never deleted. The
// returned FileInfo (nil when the slot is empty) is what published compares
// against; ok is false when the slot could not be examined, and then nothing
// may be recorded: the file there might be its owner's.
func (s *downloadRecords) claim(slot, namespace, model string) (before os.FileInfo, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.newRecord(slot, namespace, model)
	fi, err := s.lstat(slot)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// About to be downloaded: recorded now so that the partial of a
		// download that never completes can be cleaned up too.
		if err := os.MkdirAll(filepath.Dir(slot), 0o700); err != nil {
			s.warn(slot, err)
			return nil, true
		}
	case err != nil:
		s.warn(slot, err)
		return nil, false
	default:
		if !s.recorded(slot, fi) {
			return fi, true
		}
		rec.Size, rec.ModTime = fi.Size(), fi.ModTime()
	}
	if err := s.write(s.recordPath(slot, namespace, model), rec); err != nil {
		s.warn(slot, err)
	}
	return fi, true
}

// published records the bytes a start left in the slot when they are not the
// ones claim saw there, meaning the agent just downloaded them. Other Models'
// records of the slot are brought up to date with them.
func (s *downloadRecords) published(slot, namespace, model string, before os.FileInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fi, err := os.Lstat(slot)
	if err != nil || !fi.Mode().IsRegular() {
		return
	}
	if before != nil && before.Size() == fi.Size() && before.ModTime().Equal(fi.ModTime()) {
		return
	}
	own := storedRecord{
		downloadRecord: s.newRecord(slot, namespace, model),
		path:           s.recordPath(slot, namespace, model),
	}
	recs := []storedRecord{own}
	for _, rec := range s.forSlot(slot) {
		if rec.path != own.path {
			recs = append(recs, rec)
		}
	}
	for _, rec := range recs {
		rec.Size, rec.ModTime = fi.Size(), fi.ModTime()
		if err := s.write(rec.path, rec.downloadRecord); err != nil {
			s.warn(slot, err)
		}
	}
}

func (s *downloadRecords) newRecord(slot, namespace, model string) downloadRecord {
	return downloadRecord{
		APIServer: s.apiServer, Namespace: namespace, Model: model,
		File: filepath.Base(slot), ClaimedAt: s.now(),
	}
}

// warn reports a record that could not be written. The start goes on: the only
// loss is that the cleanup will leave the file alone.
func (s *downloadRecords) warn(slot string, err error) {
	s.logger.Warnw("could not record a model download; the model store cleanup will not remove it",
		"path", slot, "error", err)
}

// samePath compares paths the way macOS's default filesystem does, without
// regard to case. Where case does matter it only keeps a file too many.
func samePath(a, b string) bool {
	return strings.EqualFold(a, b)
}

// recorded reports whether some record describes the file in the slot.
func (s *downloadRecords) recorded(slot string, fi os.FileInfo) bool {
	for _, rec := range s.forSlot(slot) {
		if rec.describes(fi) {
			return true
		}
	}
	return false
}

func (s *downloadRecords) forSlot(slot string) []storedRecord {
	var out []storedRecord
	for _, rec := range s.inDir(filepath.Dir(slot)) {
		if samePath(rec.File, filepath.Base(slot)) {
			out = append(out, rec)
		}
	}
	return out
}

// list returns every record in the store. A model directory that is a symlink
// is skipped: what it names lives elsewhere.
func (s *downloadRecords) list() ([]storedRecord, error) {
	entries, err := os.ReadDir(s.store)
	if err != nil {
		return nil, err
	}
	var out []storedRecord
	for _, ent := range entries {
		if ent.IsDir() {
			out = append(out, s.inDir(filepath.Join(s.store, ent.Name()))...)
		}
	}
	return out, nil
}

func (s *downloadRecords) inDir(dir string) []storedRecord {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []storedRecord
	for _, ent := range entries {
		if !ent.Type().IsRegular() || !strings.HasSuffix(ent.Name(), downloadRecordSuffix) {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		rec, err := readDownloadRecord(path)
		if err != nil {
			s.logger.Warnw("ignoring an unreadable model download record", "path", path, "error", err)
			continue
		}
		out = append(out, storedRecord{downloadRecord: rec, path: path})
	}
	return out
}

func readDownloadRecord(path string) (downloadRecord, error) {
	var rec downloadRecord
	data, err := os.ReadFile(path) //nolint:gosec // G304: a regular file listed in the model store
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, err
	}
	// The cleanup deletes <dir>/<File>, so File must be a plain name.
	if rec.File != filepath.Base(rec.File) || rec.File == "." || rec.File == ".." ||
		rec.File == string(filepath.Separator) {
		return rec, fmt.Errorf("file %q is not a file name", rec.File)
	}
	if rec.Model != filepath.Base(filepath.Dir(path)) {
		return rec, fmt.Errorf("model %q is not the directory the record is in", rec.Model)
	}
	return rec, nil
}

func (s *downloadRecords) write(path string, rec downloadRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".modelref-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// drop removes the record at path, and with the slot's last record the
// download itself. It does nothing when a start claimed the slot for the same
// Model after asOf, the time the caller began checking references. It returns
// the bytes of the model file it deleted.
func (s *downloadRecords) drop(target storedRecord, asOf time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := target.slot()
	found, shared := false, false
	var current storedRecord
	for _, rec := range s.forSlot(slot) {
		if rec.path == target.path {
			current, found = rec, true
		} else {
			shared = true
		}
	}
	if !found || !current.ClaimedAt.Before(asOf) {
		return 0, nil
	}
	if shared {
		return 0, os.Remove(target.path)
	}

	var freed int64
	fi, err := os.Lstat(slot)
	switch {
	case err == nil && current.describes(fi):
		if err := os.Remove(slot); err != nil {
			return 0, err
		}
		freed = fi.Size()
		_ = os.Remove(sha256StampPath(slot))
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return 0, err
	}
	sweepStalePartials(slot, "")
	_ = os.Remove(slot + ".partial") // the s3 path's partial has no key
	if err := os.Remove(target.path); err != nil {
		return freed, err
	}
	// Fails, as it should, while the directory holds anything else.
	_ = os.Remove(filepath.Dir(slot))
	return freed, nil
}

// modelStoreCleaner deletes the downloads no Model references any more.
type modelStoreCleaner struct {
	agent   *MetalAgent
	records *downloadRecords
	dryRun  bool
	grace   time.Duration
	logger  *zap.SugaredLogger
	// unreferencedSince is when each record (by path) was first seen without
	// its Model. In memory only: an agent restart restarts the grace period.
	unreferencedSince map[string]time.Time
	// reported holds the records a dry run already logged.
	reported map[string]bool
}

func (a *MetalAgent) newModelStoreCleaner() *modelStoreCleaner {
	return &modelStoreCleaner{
		agent:             a,
		records:           a.downloadRecords,
		dryRun:            a.config.ModelStoreCleanup != ModelStoreCleanupDelete,
		grace:             a.config.ModelStoreCleanupGrace,
		logger:            a.logger.With("subsystem", "model-store-cleanup"),
		unreferencedSince: make(map[string]time.Time),
		reported:          make(map[string]bool),
	}
}

// runModelStoreCleanup runs the opt-in cleanup until ctx ends.
func (a *MetalAgent) runModelStoreCleanup(ctx context.Context) {
	mode := a.config.ModelStoreCleanup
	if a.config.ModelStorePath == "" || (mode != ModelStoreCleanupDelete && mode != ModelStoreCleanupDryRun) {
		return
	}
	c := a.newModelStoreCleaner()
	c.logger.Infow("model store cleanup enabled", "mode", mode, "grace", c.grace)
	ticker := time.NewTicker(modelStoreCleanupInterval)
	defer ticker.Stop()
	for {
		if err := c.run(ctx); err != nil && ctx.Err() == nil {
			c.logger.Warnw("model store cleanup skipped; nothing was deleted", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// run makes one pass. Every doubt keeps the file: a record of another cluster
// or of a namespace this agent does not serve is left alone, a Model lookup
// that fails with anything but NotFound counts as a reference, and a pass that
// cannot establish what the InferenceServices load deletes nothing.
func (c *modelStoreCleaner) run(ctx context.Context) error {
	start := c.records.now()
	recs, err := c.records.list()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // nothing was downloaded yet
		}
		return fmt.Errorf("read the model store: %w", err)
	}
	inUse, err := c.collectUse(ctx)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(recs))
	for _, rec := range recs {
		if c.ownsRecord(&rec) && !inUse.covers(&rec) && !c.referenced(ctx, &rec) {
			seen[rec.path] = true
			c.handleUnreferenced(rec, start)
		}
	}
	for path := range c.unreferencedSince {
		if !seen[path] {
			delete(c.unreferencedSince, path)
			delete(c.reported, path)
		}
	}
	return nil
}

func (c *modelStoreCleaner) ownsRecord(rec *storedRecord) bool {
	ns := c.agent.config.Namespace
	return rec.APIServer == c.records.apiServer && (ns == "" || ns == rec.Namespace)
}

// referenced reports whether the record's Model still downloads to its slot.
// A Model whose source changed no longer does.
func (c *modelStoreCleaner) referenced(ctx context.Context, rec *storedRecord) bool {
	model := &inferencev1alpha1.Model{}
	err := c.agent.config.K8sClient.Get(ctx, types.NamespacedName{Namespace: rec.Namespace, Name: rec.Model}, model)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			c.logger.Debugw("keeping a download whose Model could not be read", "path", rec.slot(), "error", err)
			return true
		}
		return false
	}
	return !isLocalModelSource(model.Spec.Source) &&
		samePath(modelCacheSlot(c.records.store, model.Name, model.Spec.Source), rec.slot())
}

func (c *modelStoreCleaner) handleUnreferenced(rec storedRecord, now time.Time) {
	since, known := c.unreferencedSince[rec.path]
	if !known {
		since = now
		c.unreferencedSince[rec.path] = now
	}
	if now.Sub(since) < c.grace {
		return
	}
	log := c.logger.With("path", rec.slot(), "model", rec.Namespace+"/"+rec.Model, "unreferencedSince", since)
	if c.dryRun {
		if !c.reported[rec.path] {
			c.reported[rec.path] = true
			log.Infow("dry run: would remove a model download no Model references", "bytes", rec.Size)
		}
		return
	}
	freed, err := c.records.drop(rec, now)
	if err != nil {
		log.Warnw("could not remove a model download no Model references; retrying on the next pass", "error", err)
		return
	}
	log.Infow("removed the reference of a Model that no longer uses a download", "freedBytes", freed)
}

// storeUse is what the InferenceServices and running engines load from the
// store by other means than their Model's own download.
type storeUse struct {
	store string
	home  string
	paths []string
	args  []string
	// missingModels are Models an InferenceService names but that do not
	// exist: deleting and re-creating a Model must not cost its download.
	missingModels map[types.NamespacedName]bool
}

func (u *storeUse) covers(rec *storedRecord) bool {
	if u.missingModels[types.NamespacedName{Namespace: rec.Namespace, Name: rec.Model}] {
		return true
	}
	// The slot itself or a directory above it, whatever the case.
	for _, p := range u.paths {
		for dir := rec.slot(); ; dir = filepath.Dir(dir) {
			if samePath(p, dir) {
				return true
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	// Paths also sit inside composite values (a comma-separated list,
	// FILE:SCALE), so any mention of <model>/<file> counts.
	mention := strings.ToLower(rec.Model + "/" + rec.File)
	for _, arg := range u.args {
		if strings.Contains(strings.ToLower(arg), mention) {
			return true
		}
	}
	return false
}

// addPath records a path an engine may load; a relative one resolves inside
// the store, the engines' working directory, and a leading "~" is the home
// directory, as in the extraArgs path policy.
func (u *storeUse) addPath(path string) {
	if path == "" {
		return
	}
	if u.home != "" && (path == "~" || strings.HasPrefix(path, "~/")) {
		path = filepath.Join(u.home, path[1:])
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(u.store, path)
	}
	u.paths = append(u.paths, filepath.Clean(path))
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		u.paths = append(u.paths, resolved)
	}
}

func (c *modelStoreCleaner) collectUse(ctx context.Context) (*storeUse, error) {
	a := c.agent
	use := &storeUse{store: c.records.store, home: a.home, missingModels: make(map[types.NamespacedName]bool)}

	a.mu.RLock()
	for _, p := range a.processes {
		use.addPath(p.ModelPath)
	}
	a.mu.RUnlock()

	var opts []client.ListOption
	if a.config.Namespace != "" {
		opts = append(opts, client.InNamespace(a.config.Namespace))
	}
	list := &inferencev1alpha1.InferenceServiceList{}
	if err := a.config.K8sClient.List(ctx, list, opts...); err != nil {
		return nil, fmt.Errorf("list InferenceServices: %w", err)
	}
	for i := range list.Items {
		if err := c.addServiceUse(ctx, use, &list.Items[i]); err != nil {
			return nil, err
		}
	}
	return use, nil
}

func (c *modelStoreCleaner) addServiceUse(
	ctx context.Context, use *storeUse, isvc *inferencev1alpha1.InferenceService,
) error {
	for _, arg := range isvc.Spec.ExtraArgs {
		use.args = append(use.args, arg)
		if _, value, ok := strings.Cut(arg, "="); ok {
			arg = value
		}
		use.addPath(arg)
	}
	names := []string{isvc.Spec.ModelRef}
	if isvc.Spec.SpeculativeDecoding != nil {
		names = append(names, isvc.Spec.SpeculativeDecoding.DraftModelRef)
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		key := types.NamespacedName{Namespace: isvc.Namespace, Name: name}
		model := &inferencev1alpha1.Model{}
		if err := c.agent.config.K8sClient.Get(ctx, key, model); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("get Model %s: %w", key, err)
			}
			use.missingModels[key] = true
			continue
		}
		// A source without a scheme is a path the engine loads in place: on
		// this host, or relative to the store for the directory runtimes,
		// which read <store>/<model> when it is empty.
		switch source := model.Spec.Source; {
		case isLocalModelSource(source):
			use.addPath(localSourcePath(source))
		case source == "":
			use.addPath(model.Name)
		case !strings.Contains(source, "://"):
			use.addPath(source)
		}
	}
	return nil
}
