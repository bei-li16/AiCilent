package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"ai-proxy/internal/config"
	"ai-proxy/internal/middleware"
	"ai-proxy/internal/stats"
	"github.com/gin-gonic/gin"
)

var (
	perfBaseline = flag.String("perf-baseline", "", "router transcript path (relative to internal/router or absolute)")
	perfRecord   = flag.Bool("perf-record", false, "create a new transcript instead of comparing")
)

type perfReply struct {
	status int
	body   string
	hold   bool // wait for the proxy to close the upstream connection
}

type perfCall struct {
	Method, Host, URI string
	Header            http.Header
	Body              string
}

type perfExchange struct {
	Status   int
	Header   http.Header
	Body     string
	Flushes  []int
	Calls    []perfCall
	Log      []string
	FileOnly []string
	Stats    stats.Snapshot
	Usage    stats.UsageTotals
	Parked   []string
}

// Run with -count=1 -run ^TestPerfEquivalence$ -args -perf-baseline=<file>.
// Add -perf-record only on the original revision. Never update a golden in place.
func TestPerfEquivalence(t *testing.T) {
	if *perfBaseline == "" {
		if *perfRecord {
			t.Fatal("-perf-record requires -perf-baseline")
		}
		t.Skip("set -perf-baseline to compare against a captured transcript")
	}
	gin.SetMode(gin.TestMode)
	const (
		chat      = "/v1/chat/completions"
		messages  = "/v1/messages"
		responses = "/v1/responses"
		plain     = `{"model":"P1","messages":[{"role":"user","content":"ping"}]}`
		streaming = `{"model":"P1","stream":true,"messages":[]}`
		delta     = `data: {"id":"x","created":1700000000,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"pong"}}]}` + "\n\n"
		finish    = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
		usage     = `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2}}}` + "\n\n"
		done      = "data: [DONE]\n\n"
	)
	input := func(protocol string, stream bool) string {
		b, err := json.Marshal(matrixInput(protocol, "none", stream))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	success := perfReply{200, `{"id":"x","created":1700000000,"choices":[{"message":{"role":"assistant","content":"pong"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`, false}
	complete := perfReply{200, delta + finish + usage + done, false}
	busy := perfReply{429, `{"error":"rpm exhausted"}`, false}
	denied := perfReply{401, `{"error":"denied"}`, false}
	failure := perfReply{503, `{"error":"unavailable"}`, false}
	ok, bad := []int{200}, []int{400}
	transcript := make(map[string][]json.RawMessage)
	run := func(name, path, body string, codes []int, replies ...perfReply) {
		t.Helper()
		transcript[name] = perfScenario(t, name, path, body, codes, replies)
	}

	run("empty", chat, "", bad)
	run("trailing-json", chat, plain+"{}", bad)
	run("missing-model", chat, `{"messages":[]}`, bad)
	run("non-string-model", chat, `{"model":123}`, bad)
	run("read-error", chat, plain, bad)
	run("over-limit", chat, plain, []int{413})
	run("no-route", chat, `{"model":"P99"}`, []int{503})
	run("disabled", chat, plain, []int{503})
	run("large", chat, `{"model":"P1","messages":[{"role":"developer","content":"`+strings.Repeat("x", 1<<20)+`"}],"unknown":9007199254740993}`, ok, success)
	run("full", chat, `{"model":"alias","messages":[{"role":"\u0064eveloper","content":"a"},{"role":"user","content":[{"type":"image_url","url":"data:image/png;base64,`+strings.Repeat("A", 140)+`"}]}],"stream":"true","temperature":0,"other":9007199254740993}`, ok, success)
	run("duplicate-fields", chat, ` { "model":"P1", "model":"P2", "stream":false, "stream":true, "messages":[null,{"role":"developer","content":"\u4e2d"}] } `, ok, success)
	run("rotation", chat, input("chat", false), []int{200, 200, 200}, success, success, success)
	run("retry-switch", chat, plain, ok, busy, busy, success)
	run("quota-cooldown", chat, plain, []int{429, 429}, perfReply{429, "token plan entitlement exhausted", false}, busy)
	run("breaker-probe", chat, `{"model":"Medium"}`, []int{200, 200, 200}, failure, failure, denied, success, success, success)
	run("hard-alias", chat, `{"model":"alias"}`, []int{503}, denied)
	run("responses", responses, input("responses", false), ok, success)
	run("responses-invalid", responses, input("responses", false), ok, perfReply{200, "{", false}, success)
	run("responses-sse", responses, input("responses", true), ok, complete)
	tool := `data: {"created":1700000000,"choices":[{"delta":{"tool_calls":[{"index":0,"id":"id","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	run("responses-tool", responses, input("responses", true), ok, perfReply{200, tool + usage + done, false})
	run("responses-length", "/responses", input("responses", true), ok, perfReply{200, delta + strings.Replace(finish, "stop", "length", 1) + done, false})
	run("responses-truncated", responses, input("responses", true), ok, perfReply{200, delta, false})
	for _, stream := range []bool{false, true} {
		w := httptest.NewRecorder()
		matrixReply(w, "anthropic", "native", stream)
		run(fmt.Sprintf("messages-stream-%t", stream), messages, input("messages", stream), ok, perfReply{200, w.Body.String(), false})
	}
	run("marker", chat, `{"model":"P1","system":"test","messages":[]}`, ok, perfReply{200, `{"usage":{"input_tokens":9,"cache_read_input_tokens":3,"output_tokens":2}}`, false})
	anthropic := `data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":2}}}` + "\n\n" +
		`data: {"type":"content_block_delta","delta":{"text":"hi"}}` + "\n\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}` + "\n\n"
	run("messages-semantic-eof", messages, input("messages", true), ok, perfReply{200, anthropic, false})
	run("sse-burst", chat, streaming, ok, perfReply{200, strings.Repeat(delta, 128) + finish + done, false})
	run("sse-terminal", chat, streaming, ok, perfReply{200, complete.body + delta, true})
	run("sse-crlf", chat, streaming, ok, perfReply{200, ": ping\r\n\r\nid: 1\r\ndata:{\"choices\":\r\ndata:[]}\r\n\r\ndata:[DONE]\r\n\r\n", false})
	run("sse-semantic-eof", chat, streaming, ok, perfReply{200, delta + finish + usage, false})
	run("sse-precommit", chat, streaming, ok, perfReply{200, ": heartbeat\n\ndata: [DO", false}, denied, complete)
	run("sse-postcommit", chat, streaming, ok, perfReply{200, delta + "data: [DONE]\n", false})
	run("sse-error", chat, streaming, ok, perfReply{200, delta + "data: {\"error\":\"bad\"}\n\n" + done, false})
	run("sse-cancel", chat, streaming, ok, perfReply{200, delta, true})
	run("sse-idle", chat, streaming, ok, perfReply{200, delta + finish, true})
	run("sse-header-timeout", chat, streaming, ok, perfReply{200, "", true}, complete)
	if t.Failed() {
		return
	}
	data, err := json.MarshalIndent(transcript, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d scenarios, transcript SHA256 %x", len(transcript), sha256.Sum256(data))
	if *perfRecord {
		f, err := os.OpenFile(*perfBaseline, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			t.Error(err)
		}
		if err := f.Close(); err != nil {
			t.Error(err)
		}
		return
	}
	want, err := os.ReadFile(*perfBaseline)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want) {
		i := 0
		for i < min(len(want), len(data)) && data[i] == want[i] {
			i++
		}
		t.Fatalf("transcript differs at line %d:\nwant: %s\n got: %s", bytes.Count(want[:i], []byte("\n"))+1,
			want[max(0, i-75):min(len(want), i+120)], data[max(0, i-75):min(len(data), i+120)])
	}
}

type perfWriter struct {
	*httptest.ResponseRecorder
	flushes []int
	cancel  context.CancelFunc
}

func (w *perfWriter) Flush() {
	w.ResponseRecorder.Flush()
	w.flushes = append(w.flushes, w.Body.Len())
	if w.cancel != nil {
		w.cancel()
	}
}

func perfScenario(t *testing.T, name, path, body string, codes []int, replies []perfReply) []json.RawMessage {
	t.Helper()
	var mu sync.Mutex
	var calls []perfCall
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("%s: reading request: %v", name, err)
		}
		var payload string
		if len(b) > 4096 {
			payload = fmt.Sprintf("bytes=%d sha256=%x", len(b), sha256.Sum256(b))
		} else {
			payload = string(b)
		}
		mu.Lock()
		i := len(calls)
		calls = append(calls, perfCall{r.Method, r.Host, r.RequestURI, r.Header.Clone(), payload})
		mu.Unlock()
		if i >= len(replies) {
			http.Error(w, "unexpected attempt", http.StatusBadRequest)
			return
		}
		reply := replies[i]
		if reply.body != "" {
			w.WriteHeader(reply.status)
			io.WriteString(w, reply.body)
		}
		if reply.hold {
			if reply.body != "" {
				w.(http.Flusher).Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Errorf("%s: proxy did not close upstream", name)
			}
		}
	}))
	defer up.Close()

	cfg := schedulingConfig(up.URL, "first", "second", "native", "backup")
	cfg.Global = config.GlobalConfig{CBThreshold: 1, CBCooldown: 60, CBSkipRequests: 1, RateLimitCooldown: 30, ReasoningEffortOnNone: "high"}
	cfg.Providers[0].Retry.MaxRetries = 1
	cfg.Providers[0].Timeout = 1
	cfg.Providers[1].ModelID = "other"
	cfg.Providers[2].Format, cfg.Providers[2].ModelID = "anthropic", "native"
	cfg.Providers[3].Priority, cfg.Providers[3].ModelID = 2, "fallback"
	cfg.ModelRoutes = []config.ModelRoute{{Alias: "alias", Target: "P2"}}
	cfg.ModelRules = []config.ModelRule{{Model: "alias", Defaults: map[string]any{"temperature": 1, "max_tokens": 64, "timeout": 4}}}
	if name == "full" {
		cfg.Global.LogRequestBody = "full"
	}
	var log, fileOnly bytes.Buffer
	collector := stats.New("")
	if name == "disabled" {
		collector.SetRunning(false)
	}
	e := NewEngine(cfg, "", &log, &fileOnly, collector)
	defer e.CloseIdleConnections()
	r := gin.New()
	r.Use(middleware.Logger(&log), middleware.DetectFormat(), middleware.RequestTiming(&log, collector.RecordRequestTiming))
	r.POST(path, e.HandleRequest)

	var out []json.RawMessage
	var ids []string
	start := 0
	for i, code := range codes {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		req := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer client-fixture")
		req.Header.Set("X-Api-Key", "client-fixture")
		w := &perfWriter{ResponseRecorder: httptest.NewRecorder()}
		switch name {
		case "read-error":
			req.Body = io.NopCloser(io.MultiReader(req.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
			req.ContentLength = -1
		case "over-limit":
			req.ContentLength = (50 << 20) + 1
		case "large":
			req.ContentLength = -1
		case "sse-cancel":
			w.cancel = cancel
		}
		r.ServeHTTP(w, req)
		cancel()
		assertIdleAccounts(t, e.accounts)
		res := w.Result()
		res.Body.Close()
		header := res.Header
		id := header.Get("X-Request-ID")
		if w.Code != code || id == "" {
			t.Fatalf("%s request %d: status %d (want %d) headers=%v body=%.250s", name, i, w.Code, code, header, w.Body.String())
		}
		mu.Lock()
		attempts := append([]perfCall(nil), calls[start:]...)
		start = len(calls)
		mu.Unlock()
		for _, call := range attempts {
			if call.Header.Get("X-Request-ID") != id {
				t.Fatalf("%s: broken upstream request ID correlation", name)
			}
		}
		ids = append(ids, id, fmt.Sprintf("request-%d", i+1))
		replace := strings.NewReplacer(append(ids, up.Listener.Addr().String(), "loopback")...)
		snap := collector.Snapshot()
		snap.CB = e.CBSnapshot()
		normalizePerfStats(&snap)
		usage := collector.TokenUsageSnapshot(time.Now()).Total
		usage.FirstMs, usage.DecodeMs = 0, 0
		var parked []string
		for provider := range e.QuotaSnapshot() {
			parked = append(parked, provider)
		}
		sort.Strings(parked)
		x := perfExchange{w.Code, header, w.Body.String(), w.flushes, attempts, perfLogs(log.String()), perfLogs(fileOnly.String()), snap, usage, parked}
		// Apply the same ID substitution everywhere, preserving joins between
		// both HTTP hops, logs, retries, and cumulative recent request history.
		raw, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, json.RawMessage(replace.Replace(string(raw))))
		log.Reset()
		fileOnly.Reset()
	}
	if start != len(replies) {
		t.Fatalf("%s: got %d upstream calls, want %d", name, start, len(replies))
	}
	return out
}

var (
	perfTimestamp = regexp.MustCompile(`(?m)^\[\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}\]`)
	perfPrevious  = regexp.MustCompile(`previous_attempt=\d{4}-\S+`)
	perfElapsed   = regexp.MustCompile(`(\| (?:OK|FAIL|CANCELED|\d{3}) \| |(?:elapsed|retry_start_gap|total|upstream header)=)[\d.]+(?:ms|ns|\x{b5}s|s)\b`)
)

func perfLogs(s string) []string {
	if s == "" {
		return nil
	}
	s = perfTimestamp.ReplaceAllString(s, "[time]")
	s = perfPrevious.ReplaceAllString(s, "previous_attempt=<time>")
	s = perfElapsed.ReplaceAllString(s, "${1}<duration>")
	return strings.Split(s, "\n")
}

func normalizePerfStats(s *stats.Snapshot) {
	s.StartTime, s.Uptime = time.Time{}, ""
	// Providers originate in a map. Do not sort attempts, request history,
	// or trend samples; the association and order of those are significant.
	sort.Slice(s.Providers, func(i, j int) bool { return s.Providers[i].Name < s.Providers[j].Name })
	for i := range s.Providers {
		p := &s.Providers[i]
		p.LastActivity, p.LatencyAvgMs, p.LastLatencyMs = time.Time{}, 0, 0
	}
	for i := range s.RecentAttempts {
		a := &s.RecentAttempts[i]
		a.Timestamp, a.LatencyMs = time.Time{}, 0
	}
	for i := range s.RecentRequests {
		r := &s.RecentRequests[i]
		r.EndedAt, r.TotalMs = time.Time{}, 0
		if r.FirstResponseMs != nil {
			r.FirstResponseMs = new(float64)
		}
	}
	clear(s.LatencyCurve)
	for _, curve := range s.LatencyCurves {
		clear(curve.Points)
	}
	for _, curve := range s.ModelLatencyCurves {
		clear(curve.Points)
	}
}

func TestPerfBurstRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Stream bool }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", 400)
			return
		}
		writeSchedulingResponse(w, req.Stream, r.Header.Get("X-Request-ID"))
	}))
	defer up.Close()
	collector := stats.New("")
	e := NewEngine(schedulingConfig(up.URL, "a", "b"), "", io.Discard, io.Discard, collector)
	defer e.CloseIdleConnections()
	r := schedulingRouter(e)
	var total int64
	for _, clients := range []int{1, 2, 4, 8, 16, 32, 1} {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range clients {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for j := range 4 {
					stream := (i+j)%2 == 0
					w := scheduleRequest(r, stream)
					id := w.Header().Get("X-Request-ID")
					if w.Code != 200 || id == "" || !strings.Contains(w.Body.String(), id) || strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n") != stream {
						t.Errorf("%d clients: stream=%t id=%s status=%d body=%.200s", clients, stream, id, w.Code, w.Body.String())
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		assertIdleAccounts(t, e.accounts)
		total += int64(clients * 4)
		s := collector.Snapshot()
		if s.TotalReq != total || s.TotalSuccess != total || s.TotalClientReq != total || s.TotalClientCompleted != total || s.TotalClientSuccess != total {
			t.Fatalf("%d clients: want %d, attempts=%d successes=%d client req/completed/success=%d/%d/%d",
				clients, total, s.TotalReq, s.TotalSuccess, s.TotalClientReq, s.TotalClientCompleted, s.TotalClientSuccess)
		}
	}
}
