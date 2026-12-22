package stats

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Retries wrap attempt history faster than client history. A provider
// replacement should prune only its chart dimensions, not recent outcomes.
func TestHistoryAcrossReconcileQA(t *testing.T) {
	const requests = 237
	path := filepath.Join(t.TempDir(), "history.json")
	c := New(path)
	old := ProviderIdentity{Name: "old", ModelID: "a", Priority: 1}
	keep := ProviderIdentity{Name: "keep", ModelID: "b", Priority: 2}
	newID := ProviderIdentity{Name: "new", ModelID: "c", Priority: 3}
	c.ReconcileProviders([]ProviderIdentity{old, keep})
	for i := range requests {
		id := strconv.Itoa(i)
		epoch := c.RecordClientRequest(id)
		c.Record(id, old.Name, old.ModelID, old.Priority, false, 503, "failed", time.Millisecond)
		c.Record(id, keep.Name, keep.ModelID, keep.Priority, true, 200, "", 2*time.Millisecond)
		c.RecordFirstResponse(id, keep.ModelID, keep.Priority, 3*time.Millisecond)
		c.RecordRequestTiming(RequestTiming{RequestID: id, StatusCode: 200, TotalMs: float64(i)})
		c.RecordClientOutcome(epoch, true)
	}
	c.Record("last", old.Name, old.ModelID, old.Priority, true, 200, "", time.Millisecond)
	c.RecordFirstResponse("last", old.ModelID, old.Priority, time.Millisecond)
	if len(c.Snapshot().ModelLatencyCurves) != 2 {
		t.Fatal("expected both models before replacement")
	}
	c.ReconcileProviders([]ProviderIdentity{keep, newID})
	s := c.Snapshot()
	if len(s.ModelLatencyCurves) != 1 || s.ModelLatencyCurves[0].Model != keep.ModelID ||
		len(s.Curves) != 2 || s.Curves[1].Priority != keep.Priority ||
		len(s.LatencyCurves) != 2 || s.LatencyCurves[1].Priority != keep.Priority {
		t.Fatal("removed or retained wrong chart dimensions")
	}
	if len(s.RecentAttempts) != 200 || len(s.RecentRequests) != 200 || s.RecentAttempts[199].RequestID != "last" {
		t.Fatal("recent history lost or resized")
	}
	for i, r := range s.RecentRequests {
		n := requests - 200 + i
		if r.RequestID != strconv.Itoa(n) || r.TotalMs != float64(n) {
			t.Fatalf("client history[%d] = %+v", i, r)
		}
	}
	for i, a := range s.RecentAttempts[:199] {
		n := 2*requests - 199 + i
		if a.RequestID != strconv.Itoa(n/2) || a.Success != (n%2 == 1) {
			t.Fatalf("attempt history[%d] = %+v", i, a)
		}
	}
	c.Save()
	c = New(path)
	c.ReconcileProviders([]ProviderIdentity{keep, newID, old})
	s = c.Snapshot()
	s.UseConfiguredProviders([]ConfiguredProvider{{ProviderIdentity: old}})
	p := s.Providers[0]
	if p.Total != requests+1 || p.Fail != requests || p.Success != 1 || s.TotalReq != 2*requests+1 || s.TotalClientSuccess != requests {
		t.Fatalf("restored provider=%+v attempts=%d successful clients=%d", p, s.TotalReq, s.TotalClientSuccess)
	}
}
