package webhook

import (
	"sync"
	"time"
)

// refreshTracker remembers when each copied image was last checked for a
// newer version in its source registry, so the check runs at most once per
// interval for every image. A nil tracker never asks for a check.
type refreshTracker struct {
	interval time.Duration
	now      func() time.Time

	mu      sync.Mutex
	checked map[string]time.Time
}

// newRefreshTracker returns a tracker for interval, or nil when interval
// turns the refresh off.
func newRefreshTracker(interval time.Duration) *refreshTracker {
	if interval <= 0 {
		return nil
	}
	return &refreshTracker{
		interval: interval,
		now:      time.Now,
		checked:  map[string]time.Time{},
	}
}

// due reports whether image should be checked now: when it has not been
// checked yet, or not within the interval. A call that returns true starts
// the next interval, so concurrent admissions of the same image check it once.
func (r *refreshTracker) due(image string) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if last, seen := r.checked[image]; seen && now.Sub(last) < r.interval {
		return false
	}
	r.checked[image] = now

	// Drop images that have not been seen for a while, so images that are
	// no longer used don't pile up.
	for k, t := range r.checked {
		if now.Sub(t) > 10*r.interval {
			delete(r.checked, k)
		}
	}

	return true
}
