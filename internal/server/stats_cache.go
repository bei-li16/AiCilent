package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"ai-proxy/internal/router"
	"ai-proxy/internal/stats"
	"github.com/gin-gonic/gin"
)

// Keep the detached, ordered snapshots as cache keys instead of serializing
// them on every poll. The second key keeps uptime and CB countdown current.
func serveStats(collector *stats.Collector, engine *router.Engine) gin.HandlerFunc {
	build := dashboardBuildID()
	var mu sync.Mutex
	var payload []byte
	var lastRevision uint64
	var lastSecond int64
	var lastProviders []stats.ConfiguredProvider
	var lastCB []stats.CBState
	return func(c *gin.Context) {
		configured, cb := engine.ConfiguredProviders(), engine.CBSnapshot()
		revision, second := collector.Revision(), time.Now().Unix()
		mu.Lock()
		if payload == nil || revision != lastRevision || second != lastSecond ||
			!slices.Equal(configured, lastProviders) || !slices.Equal(cb, lastCB) {
			snap := collector.Snapshot()
			snap.UseConfiguredProviders(configured)
			snap.CB = cb
			snap.ConfiguredPriorities = make([]int, 0, len(cb))
			for _, group := range cb {
				snap.ConfiguredPriorities = append(snap.ConfiguredPriorities, group.Priority)
			}
			// Parked accounts get their countdown annotated; the cache key
			// already rotates every second, so the payload stays current.
			quota := engine.QuotaSnapshot()
			for i := range snap.Providers {
				if until, parked := quota[snap.Providers[i].Name]; parked {
					t := until
					snap.Providers[i].QuotaUntil = &t
				}
			}
			payload, _ = json.Marshal(snap)
			lastRevision, lastSecond = revision, second
			lastProviders, lastCB = configured, cb
		}
		data := payload
		mu.Unlock()
		c.Header("Cache-Control", "no-store")
		c.Header("X-Dashboard-Build", build)
		c.Data(http.StatusOK, "application/json; charset=utf-8", data)
	}
}
