// Package usage collects, caches, and evaluates ZFS disk usage across branches,
// history lines, bases, and access timestamps without querying ZFS on API reads.
package usage

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

// DefaultCollectInterval is how often each node refreshes its cached ZFS usage.
const DefaultCollectInterval = 60 * time.Second

// Reader reads per-child ZFS usage under a parent dataset.
type Reader interface {
	DetailedUsage(ctx context.Context, parent string) (map[string]domain.Usage, error)
}

type warnedState struct {
	status domain.QuotaStatus
	at     time.Time
}

// Collector periodically collects ZFS usage into an in-memory cache and tracks
// branch access timestamps and quota warning cooldowns.
type Collector struct {
	Pool   string
	Reader Reader
	Clock  func() time.Time

	mu          sync.RWMutex
	branches    map[string]domain.Usage
	bases       map[string]domain.Usage
	access      map[string]time.Time
	collectedAt time.Time
	warned      map[string]warnedState
}

func (c *Collector) now() time.Time {
	if c.Clock != nil {
		return c.Clock().UTC()
	}
	return time.Now().UTC()
}

// Collect reads branches, history, bases, and replicas from Reader and updates the cache.
func (c *Collector) Collect(ctx context.Context) error {
	if c.Reader == nil || c.Pool == "" {
		return nil
	}
	root := c.Pool + "/db-branch"
	branches, err := c.Reader.DetailedUsage(ctx, root+"/branches")
	if err != nil {
		return err
	}
	if history, err := c.Reader.DetailedUsage(ctx, root+"/history"); err == nil {
		for name, h := range history {
			if u, ok := branches[name]; ok {
				u.Used += h.Used
				u.Snapshots += h.Used
				branches[name] = u
			}
		}
	}
	bases := map[string]domain.Usage{}
	for _, sub := range []string{"/bases", "/replicas"} {
		if m, err := c.Reader.DetailedUsage(ctx, root+sub); err == nil {
			for name, u := range m {
				if _, exists := bases[name]; !exists {
					bases[name] = u
				}
			}
		}
	}
	ts := c.now()
	c.mu.Lock()
	c.branches = branches
	c.bases = bases
	c.collectedAt = ts
	c.mu.Unlock()
	return nil
}

// Snapshot returns copies of the cached branch usage, base usage, access map, and collection time.
func (c *Collector) Snapshot() (branches map[string]domain.Usage, bases map[string]domain.Usage, access map[string]time.Time, collectedAt time.Time) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return maps.Clone(c.branches), maps.Clone(c.bases), maps.Clone(c.access), c.collectedAt
}

// BranchUsage returns the cached usage for a single branch on this node.
func (c *Collector) BranchUsage(name string) (domain.Usage, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	u, ok := c.branches[name]
	return u, ok
}

// TouchAccess records a branch access timestamp if it is newer than the current one.
func (c *Collector) TouchAccess(branch string, at time.Time) {
	if branch == "" || at.IsZero() {
		return
	}
	at = at.UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.access == nil {
		c.access = map[string]time.Time{}
	}
	if cur, ok := c.access[branch]; !ok || at.After(cur) {
		c.access[branch] = at
	}
}

// PruneAccess removes access timestamps for branches no longer in live.
func (c *Collector) PruneAccess(live map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name := range c.access {
		if !live[name] {
			delete(c.access, name)
		}
	}
}

// EvaluateNewWarnings returns warnings that are newly triggered, escalated (warning -> exceeded),
// or past cooldown, clearing subjects that returned to OK.
func (c *Collector) EvaluateNewWarnings(rep domain.UsageReport, now time.Time, cooldown time.Duration) []domain.QuotaWarning {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.warned == nil {
		c.warned = map[string]warnedState{}
	}
	active := make(map[string]domain.QuotaWarning, len(rep.Warnings))
	for _, w := range rep.Warnings {
		active[w.Scope+":"+w.Subject] = w
	}
	for k := range c.warned {
		if _, ok := active[k]; !ok {
			delete(c.warned, k)
		}
	}
	var emit []domain.QuotaWarning
	for k, w := range active {
		prev, seen := c.warned[k]
		escalated := seen && prev.status == domain.QuotaStatusWarning && w.Status == domain.QuotaStatusExceeded
		due := !seen || escalated || (cooldown > 0 && !now.Before(prev.at.Add(cooldown)))
		if due {
			c.warned[k] = warnedState{status: w.Status, at: now}
			emit = append(emit, w)
		}
	}
	return emit
}
