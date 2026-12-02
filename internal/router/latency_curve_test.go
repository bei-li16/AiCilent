package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-proxy/internal/middleware"
	"ai-proxy/internal/stats"

	"github.com/gin-gonic/gin"
)

// The latency curve must be end-to-end: from the agent's request arriving at
// the proxy until the first upstream 200 response header. A request whose
// first attempt 429s and succeeds on retry must therefore contribute a
// sample covering the 429 attempt plus the backoff wait, not just the
// winning attempt's own round trip.
func TestLatencyCurveMeasuresEndToEndFirstResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			// Make the 429 attempt's own cost visible so the assertion can
			// separate "includes the prelude" from "attempt TTFB only".
			time.Sleep(120 * time.Millisecond)
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		io.WriteString(w, `{"id":"ok"}`)
	}))
	defer up.Close()
	// retry_interval: 1 -> the prelude is at least 120ms (429) + 1s (backoff).
	cfg := loadRateLimitRetryConfig(t, up.URL, "      max_retries: 1\n      retry_interval: 1\n      backoff_factor: 1", 0, "")
	collector := stats.New("")
	e := NewEngine(cfg, "", io.Discard, io.Discard, collector)
	t.Cleanup(e.transport.CloseIdleConnections)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.CtxFormatKey, "openai")
	c.Request = httptest.NewRequest(http.MethodPost, "/chat/completions", strings.NewReader(`{"model":"m"}`))
	requestArrival := time.Now()
	e.HandleRequest(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2 (one 429 + one success)", calls.Load())
	}
	curves := collector.Snapshot().LatencyCurves
	if len(curves[0].Points) != 1 {
		t.Fatalf("overall latency samples = %d, want exactly 1", len(curves[0].Points))
	}
	sample := time.Duration(curves[0].Points[0] * float64(time.Second))
	if sample < 900*time.Millisecond {
		t.Fatalf("first-response sample = %v, must include the 429 attempt and the 1s backoff (want >= 900ms)", sample)
	}
	if total := time.Since(requestArrival); sample > total {
		t.Fatalf("sample = %v exceeds the whole request duration %v", sample, total)
	}
	// The attempt-scoped TTFB of the winning attempt stays out of the curve:
	// it only feeds the provider statistics via Record.
	if p := collector.Snapshot().Providers[0]; p.LatencyAvgMs >= 900 {
		t.Fatalf("provider latency must stay attempt-scoped, got %v ms", p.LatencyAvgMs)
	}
}
