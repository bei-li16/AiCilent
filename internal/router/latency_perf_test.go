package router

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-proxy/internal/config"
	"ai-proxy/internal/tracer"

	"github.com/gin-gonic/gin"
)

// The commit gate recognizes fewer delimiters than the protocol framer.
// Preserve when the gate opens as well as the exact bytes it replays.
func TestLatencyCommitBoundaries(t *testing.T) {
	const data = "data: {}\n\n"
	for _, tc := range []struct {
		name, prefix, last, want string
	}{
		{"heartbeat", ": ping\n\n" + data[:len(data)-1], "\n", data},
		{"crlf", "event: x\r\n\ufeffdata\r\n\r", "\n", "event: x\r\n\ufeffdata\r\n\r\n"},
		{"bareCR", "data: {}\r\r", data, "data: {}\r\r" + data},
		{"notData", "datax: {}\n\n data: {}\n\n", data, data},
		{"combined", "", ": ping\n\n" + data + ": next\n\n", data + ": next\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := httptest.NewRecorder()
			gate := newSSECommitWriter(out)
			if n, err := gate.Write([]byte(tc.prefix)); n != len(tc.prefix) || err != nil || gate.Committed() || out.Flushed || out.Body.Len() != 0 {
				t.Fatalf("premature commit: n=%d err=%v body=%q", n, err, out.Body)
			}
			if n, err := gate.Write([]byte(tc.last)); n != len(tc.last) || err != nil || !gate.Committed() || !out.Flushed || out.Body.String() != tc.want {
				t.Fatalf("commit: n=%d err=%v body=%q, want %q", n, err, out.Body, tc.want)
			}
		})
	}
}

func latencyEngine(provider *config.Provider, body func() io.ReadCloser) *Engine {
	e := &Engine{cfg: &config.Config{}, transport: &http.Transport{}, streamTransports: make(map[time.Duration]*http.Transport)}
	e.streamTransport(provider.Timeout).RegisterProtocol("fixture", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		r.Body.Close()
		return &http.Response{StatusCode: http.StatusOK, Body: body()}, nil
	}))
	return e
}

type latencyBody struct {
	read   func([]byte) (int, error)
	closes int
}

func (b *latencyBody) Read(p []byte) (int, error) { return b.read(p) }
func (b *latencyBody) Close() error {
	b.closes++
	return nil
}

func TestLatencyPassthroughReads(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const first = `data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\n"
	const done = "data: [DONE]\r\n\r\n"
	provider := &config.Provider{Name: "p", BaseURL: "fixture://local", ModelID: "m", Format: "openai", Timeout: 5}
	var zero [32 << 10]byte
	for i := 0; i < 3; i++ {
		out := httptest.NewRecorder()
		reads := 0
		body := &latencyBody{read: func(p []byte) (int, error) {
			reads++
			if len(p) != len(zero) {
				t.Fatalf("upstream read size = %d, want %d", len(p), len(zero))
			}
			switch reads {
			case 1:
				if !bytes.Equal(p, zero[:]) {
					t.Fatal("new stream read buffer contains stale data")
				}
				// A Reader may use all of p as scratch even for a short read.
				p[len(p)-1] = 1
				return copy(p, ": ping\n\n"+first[:len(first)-1]), nil
			case 2:
				if out.Flushed || out.Body.Len() != 0 {
					t.Fatal("partial event was committed")
				}
				return copy(p, "\n"+done[:9]), nil
			case 3:
				if !out.Flushed || out.Body.String() != first {
					t.Fatalf("first event not flushed before next read: %q", out.Body)
				}
				return copy(p, done[9:]+first), io.ErrUnexpectedEOF
			default:
				return 0, io.EOF
			}
		}}
		e := latencyEngine(provider, func() io.ReadCloser { return body })
		c, _ := gin.CreateTestContext(out)
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		tr := tracer.New("m", "openai", "req", io.Discard, io.Discard)
		err := e.forwardRequestStream(c, []byte(`{"model":"m","stream":true}`), "openai", provider, provider.Timeout, tr, "", &headerProbe{})
		if err != nil || reads != 3 || body.closes != 1 || out.Body.String() != first+done {
			t.Fatalf("forward: err=%v reads=%d closes=%d body=%q", err, reads, body.closes, out.Body)
		}
	}
}

type latencySink struct {
	header        http.Header
	start         time.Time
	first         time.Duration
	size, flushes int
}

func (s *latencySink) Header() http.Header { return s.header }
func (s *latencySink) WriteHeader(int)     {}
func (s *latencySink) Write(p []byte) (int, error) {
	s.size += len(p)
	return len(p), nil
}
func (s *latencySink) Flush() {
	if s.flushes == 0 {
		s.first = time.Since(s.start)
	}
	s.flushes++
}

// Each fixture starts with generated text, not a role, header or heartbeat.
// No network or upstream pacing is included in the time to first flush.
func BenchmarkLatencyForward(b *testing.B) {
	gin.SetMode(gin.TestMode)
	g := gin.New()
	body := []byte(`{"model":"m","stream":true}`)
	const delta = `data: {"choices":[{"index":0,"delta":{"content":"x"}}]}` + "\n\n"
	const done = "data: [DONE]\n\n"
	const anthropic = "event: content_block_delta\n" + `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"x"}}` + "\n\n"
	const stop = "event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	large := strings.Replace(delta, `"x"`, `"`+strings.Repeat("x", 64<<10)+`"`, 1)
	for _, tc := range []struct {
		name, format, payload string
		events                int
	}{
		{"OpenAIShort", "openai", delta + done, 2},
		{"OpenAIBurst", "openai", strings.Repeat(delta, 64) + done, 65},
		{"OpenAILargeFirst", "openai", large + done, 2},
		{"AnthropicShort", "anthropic", anthropic + stop, 2},
		{"AnthropicBurst", "anthropic", strings.Repeat(anthropic, 64) + stop, 65},
	} {
		b.Run(tc.name, func(b *testing.B) {
			provider := &config.Provider{Name: "p", BaseURL: "fixture://local", ModelID: "m", Format: tc.format, Timeout: 5}
			e := latencyEngine(provider, func() io.ReadCloser { return io.NopCloser(strings.NewReader(tc.payload)) })
			var firstNS atomic.Int64
			b.SetBytes(int64(len(tc.payload)))
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				req := httptest.NewRequest(http.MethodPost, "/", nil)
				var total time.Duration
				for pb.Next() {
					out := &latencySink{header: make(http.Header)}
					c := gin.CreateTestContextOnly(out, g)
					c.Request = req
					tr := tracer.New("m", tc.format, "req", io.Discard, io.Discard)
					probe := &headerProbe{}
					out.start = time.Now()
					err := e.forwardRequestStream(c, body, tc.format, provider, provider.Timeout, tr, "", probe)
					if err != nil || out.size != len(tc.payload) || out.flushes != tc.events || probe.usage.FirstOutput.IsZero() {
						b.Errorf("forward: err=%v bytes=%d flushes=%d first=%v", err, out.size, out.flushes, probe.usage.FirstOutput)
						return
					}
					total += out.first
				}
				firstNS.Add(int64(total))
			})
			b.ReportMetric(float64(firstNS.Load())/float64(b.N), "ns/first-content")
		})
	}
}
