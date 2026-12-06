// Package gc reclaims store space without ever removing content that is in use.
//
// The failure this exists to prevent is the one stock registries hit: a
// collector decides a blob is unreferenced, deletes it, and a pull that had
// already resolved the manifest for that blob fails with "manifest blob
// unknown" on an image that demonstrably exists.
//
// Four things close that hole:
//
//   - Reference marking. Only manifests we hold count as references, and only
//     blobs no manifest names are candidates.
//   - In-flight refcounts. A blob being streamed right now is never a
//     candidate, no matter how old or how unreferenced it looks.
//   - An age floor. A blob must have been unreferenced for a minimum time
//     before it can be collected, so a second collection pass during one pull
//     cannot create a race with the first.
//   - A last re-check. Immediately before each delete, the in-flight state is
//     re-examined, because that is exactly the window where a concurrent pull
//     would otherwise begin reading a file about to vanish.
package gc

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/digest"
	"github.com/arkan/regproxy/internal/metrics"
	"github.com/arkan/regproxy/internal/store"
)

// Collector reclaims unreferenced blobs.
type Collector struct {
	store   *store.Store
	cfg     config.Config
	log     *slog.Logger
	metrics *metrics.Metrics

	// runMu serializes passes. Collection touches shared state (the access
	// table) and a manual trigger overlapping the scheduled pass would be a
	// bug, so passes are queued rather than run concurrently.
	runMu sync.Mutex

	// accessMu guards lastAccess.
	accessMu sync.Mutex
	// lastAccess is the collector's own view of when each digest was last seen
	// referenced, used for the age floor.
	lastAccess map[digest.Digest]time.Time
}

// New builds a Collector.
func New(st *store.Store, cfg config.Config, log *slog.Logger, m ...*metrics.Metrics) *Collector {
	if log == nil {
		log = slog.Default()
	}
	var collectorMetrics *metrics.Metrics
	if len(m) > 0 {
		collectorMetrics = m[0]
	}
	return &Collector{
		store:      st,
		cfg:        cfg,
		log:        log,
		metrics:    collectorMetrics,
		lastAccess: make(map[digest.Digest]time.Time),
	}
}

// unreferencedTTL is how long a blob must have been unreferenced before it may
// be collected. It is the window in which a pull could plausibly still be
// resolving a manifest that references it.
func (c *Collector) unreferencedTTL() time.Duration {
	if d := c.cfg.Store.UnreferencedTTL; d > 0 {
		return d
	}
	return 7 * 24 * time.Hour
}

// Result summarizes one collection pass.
type Result struct {
	// Scanned is the number of blobs examined.
	Scanned int
	// Referenced is how many distinct blobs are named by a stored manifest.
	Referenced int
	// BlobsRemoved and BytesReclaimed describe what was deleted.
	BlobsRemoved   int
	BytesReclaimed int64
	// Skipped counts blobs deliberately kept: in use, or not yet aged out.
	Skipped int
	// OverSizeBefore and OverSizeAfter report store size around the pass, and
	// SizeCap is the configured limit (0 for unlimited). Together they show
	// whether the cache is actually fitting.
	OverSizeBefore int64
	OverSizeAfter  int64
	SizeCap        int64
}

// String renders a pass for logging.
func (r Result) String() string {
	return "removed=" + itoa(r.BlobsRemoved) +
		" bytes_reclaimed=" + itoa64(r.BytesReclaimed) +
		" scanned=" + itoa(r.Scanned) +
		" referenced=" + itoa(r.Referenced) +
		" skipped_in_use=" + itoa(r.Skipped) +
		" size=" + itoa64(r.OverSizeAfter) + "/" + itoa64(r.SizeCap)
}

// Collect runs one pass and deletes what is safe to delete.
//
// It runs in two stages. First, unreferenced blobs past the age floor are
// swept. Then, if the store is still over its size cap, least-recently-used
// unreferenced blobs are evicted until it fits. Splitting them this way keeps
// the age floor meaningful during normal operation, while still guaranteeing
// the size cap is honoured when the disk fills.
//
// It is conservative by construction: anything it is not certain about is kept.
func (c *Collector) Collect(ctx context.Context) (Result, error) {
	c.runMu.Lock()
	defer c.runMu.Unlock()

	var res Result
	now := time.Now()
	cap := int64(c.cfg.Store.MaxSize)
	res.SizeCap = cap

	usageBefore, err := c.store.DiskUsage()
	if err != nil {
		return res, err
	}
	res.OverSizeBefore = usageBefore

	// Mark pass: everything reachable from a manifest we hold is live.
	live, err := c.mark()
	if err != nil {
		return res, err
	}
	res.Referenced = len(live)

	inflight := c.store.ReferencedDigests()
	access := c.store.AccessSnapshot()

	var candidates []candidate
	var totalReclaimable int64

	err = c.store.WalkBlobs(func(d digest.Digest, size int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		res.Scanned++

		cand := candidate{digest: d, size: size, lastSeen: access[d]}

		if live[d] {
			c.touch(d, now)
			return nil
		}
		if inflight[d] {
			// Being streamed right now. Never a candidate.
			res.Skipped++
			c.touch(d, now)
			return nil
		}
		if !c.agedOut(d, now) {
			// Became unreferenced recently. Give the age floor a chance to
			// catch any manifest that referenced it but is not stored yet.
			res.Skipped++
			return nil
		}
		candidates = append(candidates, cand)
		totalReclaimable += size
		return nil
	})
	if err != nil {
		return res, err
	}

	// Sweep 1: everything already past the age floor.
	// Sweep 2, below, may need to go further than that.
	sortLRU(candidates)

	toRemove := make([]digest.Digest, 0, len(candidates))
	sizes := make(map[digest.Digest]int64, len(candidates))
	removed := int64(0)

	for _, cand := range candidates {
		if c.store.Referenced(cand.digest) {
			// A pull started between marking and now.
			res.Skipped++
			continue
		}
		if err := c.store.DeleteBlob(cand.digest); err != nil {
			c.log.Error("could not delete blob", "digest", cand.digest, "err", err)
			continue
		}
		c.store.ForgetAccess(cand.digest)
		c.forget(cand.digest)

		toRemove = append(toRemove, cand.digest)
		sizes[cand.digest] = cand.size
		removed += cand.size
		res.BlobsRemoved++
		res.BytesReclaimed += cand.size
	}

	// Sweep 2: enforce the size cap.
	//
	// The age floor is deliberately overridden here. On a disk that is full,
	// "wait seven days" is not a recovery strategy; the operator set a limit
	// and the cache has to honour it. Only unreferenced blobs are still
	// eligible, so nothing in use or referenced is at risk.
	if cap > 0 && usageBefore-removed > cap {
		res.BytesReclaimed += c.enforceCap(ctx, cap, usageBefore-removed, live, inflight, &res)
	}

	final, err := c.store.DiskUsage()
	if err == nil {
		res.OverSizeAfter = final
	} else {
		res.OverSizeAfter = usageBefore - res.BytesReclaimed
	}

	c.log.Info("garbage collection complete", "result", res.String())
	if c.metrics != nil {
		c.metrics.RecordGC(res.BlobsRemoved, res.BytesReclaimed)
	}
	return res, nil
}

// enforceCap evicts least-recently-used unreferenced blobs until the store fits
// within cap.
func (c *Collector) enforceCap(ctx context.Context, cap, usage int64, live, inflight map[digest.Digest]bool, res *Result) int64 {
	type victim struct {
		digest digest.Digest
		size   int64
		seen   time.Time
	}
	var victims []victim

	err := c.store.WalkBlobs(func(d digest.Digest, size int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// The cap only ever reclaims content no manifest names and nobody is
		// reading. Everything else is untouchable regardless of pressure.
		if live[d] || inflight[d] {
			return nil
		}
		seen, _ := c.store.LastAccess(d)
		victims = append(victims, victim{digest: d, size: size, seen: seen})
		return nil
	})
	if err != nil {
		c.log.Error("could not enumerate blobs for size enforcement", "err", err)
		return 0
	}

	// Least recently used first. A blob never served sorts oldest, which is the
	// right answer: it is the one nobody has asked for.
	sort.Slice(victims, func(i, j int) bool {
		if victims[i].seen.Equal(victims[j].seen) {
			return victims[i].digest < victims[j].digest
		}
		return victims[i].seen.Before(victims[j].seen)
	})

	var reclaimed int64
	for _, v := range victims {
		if usage-reclaimed <= cap {
			break
		}
		if c.store.Referenced(v.digest) {
			continue
		}
		if err := c.store.DeleteBlob(v.digest); err != nil {
			c.log.Error("could not evict blob", "digest", v.digest, "err", err)
			continue
		}
		c.store.ForgetAccess(v.digest)
		c.forget(v.digest)
		reclaimed += v.size
		res.BlobsRemoved++
		res.BytesReclaimed += v.size
	}

	if reclaimed == 0 && usage > cap {
		// Everything left is referenced or in use. Say so loudly: silently
		// staying over the cap looks like a bug, but evicting live content
		// would break pulls.
		c.log.Warn("store is over its size cap but nothing is collectable",
			"usage", usage, "cap", cap,
			"hint", "every remaining blob is referenced by a manifest or in flight; raise the cap, delete manifests, or lower the floor")
	}
	return reclaimed
}

// candidate is a blob that no manifest references and nobody is reading.
type candidate struct {
	digest digest.Digest
	size   int64
	// lastSeen is when the blob was last served. The zero time means it has
	// never been served in this process's lifetime, which sorts oldest.
	lastSeen time.Time
}

// sortLRU orders candidates oldest-accessed first.
func sortLRU(c []candidate) {
	sort.Slice(c, func(i, j int) bool {
		if c[i].lastSeen.Equal(c[j].lastSeen) {
			return c[i].digest < c[j].digest
		}
		return c[i].lastSeen.Before(c[j].lastSeen)
	})
}

// mark returns every digest referenced by a manifest in the store.
func (c *Collector) mark() (map[digest.Digest]bool, error) {
	live := make(map[digest.Digest]bool)

	walkErr := c.store.WalkManifests(func(md digest.Digest) error {
		body, _, err := c.store.ReadManifest(md)
		if err != nil {
			// A manifest we cannot parse cannot be walked for references.
			// Treat it as protecting nothing and let its own age decide.
			c.log.Debug("could not read manifest during mark", "digest", md, "err", err)
			return nil
		}
		for _, d := range referencedDigests(body) {
			live[d] = true
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	return live, nil
}

// touch records that a digest was seen referenced during this pass, restarting
// its age clock.
func (c *Collector) touch(d digest.Digest, now time.Time) {
	c.accessMu.Lock()
	c.lastAccess[d] = now
	c.accessMu.Unlock()
}

// forget drops tracking for a deleted digest.
func (c *Collector) forget(d digest.Digest) {
	c.accessMu.Lock()
	delete(c.lastAccess, d)
	c.accessMu.Unlock()
}

// agedOut reports whether a digest has been unreferenced for long enough to
// collect.
func (c *Collector) agedOut(d digest.Digest, now time.Time) bool {
	c.accessMu.Lock()
	defer c.accessMu.Unlock()

	last, seen := c.lastAccess[d]
	if !seen {
		// Never seen before. A digest we have not observed as referenced is
		// either freshly fetched or orphaned before we started. Give it a full
		// TTL from now rather than collecting it blind.
		c.lastAccess[d] = now
		return false
	}
	return now.Sub(last) >= c.unreferencedTTL()
}

// Backdate ages a digest's tracking entry, for tests and for an operator who
// needs to force a collection without waiting out the floor.
func (c *Collector) Backdate(d digest.Digest, age time.Duration) {
	c.accessMu.Lock()
	c.lastAccess[d] = time.Now().Add(-age)
	c.accessMu.Unlock()
}

// CollectForever runs Collect on the configured interval until the context is
// cancelled. Intended to be run in a goroutine by the server.
func (c *Collector) CollectForever(ctx context.Context) {
	interval := c.cfg.GCInterval
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := c.Collect(ctx); err != nil && ctx.Err() == nil {
				c.log.Error("garbage collection failed", "err", err)
			}
		}
	}
}

func itoa(n int) string     { return formatInt(int64(n)) }
func itoa64(n int64) string { return formatInt(n) }
