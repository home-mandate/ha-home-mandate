// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

// recorder is the test a check runs in, so that a check that fails does not fail the test
// that expects it to.
type recorder struct {
	testing.TB // nil: a method the recorder lacks panics

	mu       sync.Mutex
	failures []string
	skipped  string
	took     time.Duration // the check with its cleanups
	cleanups []func()
}

func (r *recorder) Helper()             {}
func (r *recorder) Logf(string, ...any) {}

func (r *recorder) Failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.failures) > 0
}

func (r *recorder) Cleanup(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanups = append(r.cleanups, f)
}

func (r *recorder) fail(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, text)
}

func (r *recorder) Error(args ...any)                 { r.fail(fmt.Sprint(args...)) }
func (r *recorder) Errorf(format string, args ...any) { r.fail(fmt.Sprintf(format, args...)) }
func (r *recorder) Fatal(args ...any)                 { r.Error(args...); runtime.Goexit() }
func (r *recorder) Fatalf(format string, args ...any) { r.Errorf(format, args...); runtime.Goexit() }
func (r *recorder) Skip(args ...any)                  { r.skip(fmt.Sprint(args...)) }
func (r *recorder) Skipf(format string, args ...any)  { r.skip(fmt.Sprintf(format, args...)) }

func (r *recorder) skip(text string) {
	r.mu.Lock()
	r.skipped = text
	r.mu.Unlock()
	runtime.Goexit()
}

// run runs k with c as Run does, and returns what it reported. It must be called in a
// bubble of testing/synctest, and returns when whatever a fault left there has ended.
func run(k check, c Config) *recorder {
	r := &recorder{}
	done, begun := make(chan struct{}), time.Now()
	go func() {
		defer close(done)
		defer func() {
			for _, f := range slices.Backward(r.cleanups) {
				f()
			}
		}()
		k.run(newEnv(r, c))
	}()
	<-done
	r.took = time.Since(begun)
	time.Sleep(2 * forever)
	return r
}
