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

package modelfetch

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	mebibyte = 1 << 20

	// progressPoll is the sample period, one second because that is what the
	// generated shell's heartbeat waits between polls.
	progressPoll = time.Second

	// defaultProgressInterval is the reporting period when PROGRESS_INTERVAL is
	// absent, matching the shell's ${PROGRESS_INTERVAL:-10}.
	defaultProgressInterval = 10 * time.Second
)

// lineWriter serializes whole lines onto one stream. The progress reporter and
// the staging engine both write, and a torn line would break the parser that
// reads the downloader's log.
type lineWriter struct {
	mu sync.Mutex
	w  interface{ Write([]byte) (int, error) }
}

// line writes one newline-terminated line.
func (l *lineWriter) line(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = fmt.Fprintf(l.w, format+"\n", args...)
}

// write puts bytes that are already newline-terminated on the stream, so a
// worker's buffered diagnostics stay whole lines when they are replayed.
func (l *lineWriter) write(p []byte) {
	if len(p) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.w.Write(p)
}

// formatProgressLine renders one heartbeat. Its text is the contract that
// pkg/downloadprogress parses and pkg/cli's deploy watcher displays, so it must
// not change without them.
func formatProgressLine(have, total int64) string {
	if total > 0 {
		return fmt.Sprintf("Downloaded %d MiB of %d MiB (%d%%)", have/mebibyte, total/mebibyte, have*100/total)
	}
	return fmt.Sprintf("Downloaded %d MiB", have/mebibyte)
}

// progressInterval reads PROGRESS_INTERVAL as a positive whole number of
// seconds. Anything else falls back to the default: the generated shell errors
// on a non-numeric value on every tick, which is not worth reproducing.
func progressInterval(getenv func(string) string) time.Duration {
	raw := strings.TrimSpace(getenv("PROGRESS_INTERVAL"))
	if raw == "" {
		return defaultProgressInterval
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return defaultProgressInterval
	}
	return time.Duration(secs) * time.Second
}

// startProgress samples path's size once a second and prints a heartbeat every
// interval. It returns a func that stops the sampling; the caller must call it
// before returning, so a transfer that finishes in milliseconds costs
// milliseconds rather than a full interval.
func startProgress(w *lineWriter, path string, total int64, interval time.Duration) func() {
	return startProgressEvery(w, path, interval, func(have int64) string {
		return formatProgressLine(have, total)
	})
}

// startProgressLabeled is startProgress for a pooled worker: each line names the
// file it belongs to and the workers in flight when it printed, the shape
// pkg/downloadprogress parses for concurrent staging.
func startProgressLabeled(
	w *lineWriter, path string, total int64, interval time.Duration, rel string, inFlight func() int,
) func() {
	return startProgressEvery(w, path, interval, func(have int64) string {
		return formatLabeledProgressLine(have, total, rel, inFlight())
	})
}

// startProgressEvery runs the sampler, rendering each heartbeat with render.
func startProgressEvery(
	w *lineWriter, path string, interval time.Duration, render func(have int64) string,
) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	every := int(interval / progressPoll)
	if every < 1 {
		every = 1
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(progressPoll)
		defer ticker.Stop()
		ticks := 0
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				ticks++
				if ticks%every != 0 {
					continue
				}
				var have int64
				if fi, err := os.Stat(path); err == nil {
					have = fi.Size()
				}
				w.line("%s", render(have))
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// formatLabeledProgressLine renders one pooled heartbeat. Its text is the
// contract that pkg/downloadprogress parses, so it must stay in the
// "Downloaded ... of <rel> (<pct>%) (concurrency: <n>)" shape: the file name
// comes before the percentage.
func formatLabeledProgressLine(have, total int64, rel string, inFlight int) string {
	if total > 0 {
		return fmt.Sprintf("Downloaded %d MiB of %d MiB of %s (%d%%) (concurrency: %d)",
			have/mebibyte, total/mebibyte, rel, have*100/total, inFlight)
	}
	return fmt.Sprintf("Downloaded %d MiB of %s (concurrency: %d)",
		have/mebibyte, rel, inFlight)
}
