package stats

import (
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
)

func TestRecentHistoryRotation(t *testing.T) {
	c := New("")
	check := func(n int) {
		t.Helper()
		got := c.Snapshot()
		want := min(n, recentAttemptsCap)
		if len(got.RecentRequests) != want || len(got.RecentAttempts) != want {
			t.Fatalf("n=%d lengths %d %d", n, len(got.RecentRequests), len(got.RecentAttempts))
		}
		for i := 0; i < want; i++ {
			id := strconv.Itoa(n - want + i)
			if got.RecentRequests[i].RequestID != id || got.RecentAttempts[i].RequestID != id {
				t.Fatalf("n=%d index %d expected %s", n, i, id)
			}
			got.RecentRequests[i].RequestID = "detached"
			got.RecentAttempts[i].RequestID = "detached"
		}
	}
	for i := 0; i < 3*recentAttemptsCap+7; i++ {
		id := strconv.Itoa(i)
		c.Record(id, "p", "model", 1, true, 200, "", 0)
		c.RecordRequestTiming(RequestTiming{RequestID: id})
		if i%recentAttemptsCap == 0 || i%recentAttemptsCap == recentAttemptsCap-1 {
			check(i + 1)
		}
	}
	check(3*recentAttemptsCap + 7)
	c.Reset()
	if s := c.Snapshot(); s.RecentAttempts != nil || s.RecentRequests != nil {
		t.Error("reset must restore null histories")
	}
	c.Record("0", "p", "model", 1, true, 200, "", 0)
	c.RecordRequestTiming(RequestTiming{RequestID: "0"})
	check(1)
}

func BenchmarkRecentHistory(b *testing.B) {
	c := New("")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Record("req", "p", "model", 1, true, 200, "", 0)
		c.RecordRequestTiming(RequestTiming{RequestID: "req"})
	}
}

func BenchmarkReconcileNoArchive(b *testing.B) {
	c := New(filepath.Join(b.TempDir(), "stats.json"))
	ids := make([]ProviderIdentity, 90)
	for i := range ids {
		ids[i] = ProviderIdentity{fmt.Sprintf("provider-%d", i), "mock", 1 + i%3}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.ReconcileProviders(ids)
	}
}

func TestReconcileProbesArchiveAgainAfterRemoval(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "stats.json"))
	ids := []ProviderIdentity{{"a", "a", 1}, {"b", "b", 2}, {"c", "c", 3}}
	c.ReconcileProviders(ids)
	for _, id := range ids {
		c.Record(id.Name, id.Name, id.ModelID, id.Priority, true, 200, "", 0)
	}
	c.ReconcileProviders(ids[2:])
	c.ReconcileProviders(ids)
	for _, id := range ids {
		if p := c.providers[id]; p == nil || p.Total != 1 {
			t.Fatalf("missing or changed %s: %+v", id.Name, p)
		}
	}
}
