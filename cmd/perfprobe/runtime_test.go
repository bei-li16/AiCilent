package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ai-proxy/internal/config"
	"ai-proxy/internal/server"
	"github.com/tidwall/gjson"
)

// Opt-in. Keep the mock and the client outside the measured server process.
type counters struct {
	Heap, Alloc, Mallocs, PauseNS uint64
	GCs                           uint32
	Goroutines, Connections       int
}

func serveChild(t *testing.T, port int) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mock.json")
	cfgText := fmt.Sprintf(`{"global":{"log_file":"proxy.log","log_request_body":"snippet"},"providers":[{"name":"local","api_key":"fake","model_id":"mock","base_url":"http://127.0.0.1:%d/v1","priority":1,"format":"openai","timeout":60}]}`, port)
	must(os.WriteFile(path, []byte(cfgText), 0600))
	cfg, err := config.Load(path)
	must(err)
	app := server.New(cfg, path)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	must(err)
	var active atomic.Int32
	s := &http.Server{Handler: app, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second,
		ConnState: func(_ net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				active.Add(1)
			case http.StateHijacked, http.StateClosed:
				active.Add(-1)
			}
		}}
	go s.Serve(ln)
	fmt.Println(ln.Addr())
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		must(json.NewEncoder(os.Stdout).Encode(counters{m.HeapAlloc, m.TotalAlloc, m.Mallocs, m.PauseTotalNs, m.NumGC, runtime.NumGoroutine(), int(active.Load())}))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	must(app.Shutdown(ctx, s))
}

type timings struct {
	first, content, end float64
	lag, jitter         []float64
}

type scene struct {
	name                          string
	parallel, count, size, events int
	pause                         time.Duration
}

// Mock and client share a monotonic clock; the server runs separately.
var origin = time.Now()
var matrixSample = sample
var matrixHz int

const roleLine = `data: {"choices":[{"delta":{"role":"assistant"}}]}`

func (s scene) mock(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	f := w.(http.Flusher)
	fmt.Fprint(w, roleLine+"\n\n")
	f.Flush()
	for i := 0; i < s.events; i++ {
		time.Sleep(s.pause)
		if _, err := fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"%d:%d\"}}]}\n\n", i, time.Since(origin)); err != nil {
			return
		}
		f.Flush()
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (s scene) request(c *http.Client, url string, body []byte) (timings, error) {
	var d timings
	req, err := http.NewRequest("POST", url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return d, err
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	var first atomic.Int64
	trace := &httptrace.ClientTrace{GotFirstResponseByte: func() { first.CompareAndSwap(0, time.Since(start).Nanoseconds()) }}
	res, err := c.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err != nil {
		return d, err
	}
	defer res.Body.Close()
	scan := bufio.NewScanner(res.Body)
	role, done := false, false
	var prev int64
	for scan.Scan() {
		line := scan.Text()
		if done || !scan.Scan() || len(scan.Bytes()) != 0 {
			return d, fmt.Errorf("invalid SSE framing or event after terminal")
		}
		now := time.Now()
		if !role && line == roleLine {
			role = true
			continue
		}
		if line == "data: [DONE]" {
			done = true
			continue
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || !role || !gjson.Valid(data) || gjson.Get(data, "error").Exists() {
			return d, fmt.Errorf("unexpected SSE line %.100s", line)
		}
		seq, stamp, _ := strings.Cut(gjson.Get(data, "choices.0.delta.content").String(), ":")
		sent, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil || seq != strconv.Itoa(len(d.lag)) {
			return d, fmt.Errorf("missing or out-of-order content: %.100s", line)
		}
		lag := now.Sub(origin).Nanoseconds() - sent
		if len(d.lag) == 0 {
			d.content = float64(now.Sub(start)) / 1e6
		} else {
			// Change in transit time = output interval minus actual upstream interval.
			diff := lag - prev
			if diff < 0 {
				diff = -diff
			}
			d.jitter = append(d.jitter, float64(diff)/1e6)
		}
		prev = lag
		d.lag = append(d.lag, float64(lag)/1e6)
	}
	d.first = float64(first.Load()) / 1e6
	d.end = float64(time.Since(start)) / 1e6
	if res.StatusCode != 200 || !done || len(d.lag) != s.events || scan.Err() != nil {
		return d, fmt.Errorf("status=%d received=%d done=%v err=%v", res.StatusCode, len(d.lag), done, scan.Err())
	}
	return d, nil
}

func percentiles(v []float64) []float64 {
	if len(v) == 0 {
		return nil
	}
	sort.Float64s(v)
	return []float64{v[(len(v)-1)*50/100], v[(len(v)-1)*95/100], v[(len(v)-1)*99/100], v[len(v)-1]}
}

func TestRuntimeMatrix(t *testing.T) {
	if port, _ := strconv.Atoi(os.Getenv("PERF_CHILD_PORT")); port > 0 {
		serveChild(t, port)
		return
	}
	if os.Getenv("PERF_MATRIX") != "1" {
		t.Skip("opt in with PERF_MATRIX=1")
	}
	exe, err := os.Executable()
	must(err)
	var current atomic.Pointer[scene]
	var calls, received atomic.Int64
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			t.Errorf("mock body: %v", err)
			return
		}
		received.Add(n)
		current.Load().mock(w)
	}))
	defer mock.Close()
	cmd := exec.Command(exe, "-test.run=^TestRuntimeMatrix$", "-test.timeout=8m")
	cmd.Env = append(os.Environ(), fmt.Sprintf("PERF_CHILD_PORT=%d", mock.Listener.Addr().(*net.TCPAddr).Port))
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	must(err)
	out, err := cmd.StdoutPipe()
	must(err)
	start := time.Now()
	must(cmd.Start())
	defer func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	scan := bufio.NewScanner(out)
	if !scan.Scan() {
		t.Fatal("child failed to start")
	}
	base := "http://" + scan.Text()
	t.Logf("startup_ms=%.2f %s/%s", float64(time.Since(start))/1e6, runtime.GOOS, runtime.GOARCH)
	snapshot := func() counters {
		_, err := fmt.Fprintln(in)
		must(err)
		if !scan.Scan() {
			t.Fatal("child exited")
		}
		var m counters
		must(json.Unmarshal(scan.Bytes(), &m))
		return m
	}
	hz := matrixHz
	if runtime.GOOS == "linux" {
		data, err := exec.Command("getconf", "CLK_TCK").Output()
		must(err)
		hz, err = strconv.Atoi(strings.TrimSpace(string(data)))
		must(err)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	defer client.CloseIdleConnections()
	const burst = 512
	scenes := []scene{{name: "idle", pause: 2 * time.Second}, {"direct", 4, burst, 128 << 10, 32, 0}}
	for _, n := range []int{1, 2, 4, 8, 16, 32, 64} {
		scenes = append(scenes, scene{fmt.Sprintf("c%d", n), n, burst, 128 << 10, 32, 0})
	}
	scenes = append(scenes, scene{"paced", 4, 64, 1024, 64, 2 * time.Millisecond},
		scene{"large", 2, 8, 4 << 20, 8, 0},
		scene{"edge10", 1, 1, 10 << 20, 128, 3 * time.Millisecond},
		scene{"edge20", 1, 1, 20 << 20, 128, 3 * time.Millisecond},
		scene{"edge40", 1, 1, 40 << 20, 128, 3 * time.Millisecond},
		scene{"nearLimit", 1, 1, 50<<20 - 512, 128, 3 * time.Millisecond},
		scene{"long", 1, 1, 1024, 1024, 2 * time.Millisecond})
	if os.Getenv("PERF_STEADY") == "1" {
		scenes = append(scenes, scene{"steady", 4, 512, 4096, 64, 4 * time.Millisecond})
	}
	scenes = append(scenes, scene{name: "recovery", pause: 5 * time.Second})
	if os.Getenv("PERF_RECOVERY") == "1" {
		// Let idle connections and the runtime expire resources naturally.
		scenes = append(scenes, scene{name: "idle60", pause: 55 * time.Second},
			scene{name: "idle150", pause: 90 * time.Second})
	}
	for _, s := range scenes {
		current.Store(&s)
		calls.Store(0)
		received.Store(0)
		url := base
		if s.name == "direct" {
			url = mock.URL
		}
		body := []byte(`{"model":"P1","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("x", s.size) + `"}]}`)
		before := snapshot()
		u := matrixSample(cmd.Process.Pid)
		start := time.Now()
		ch := make(chan timings, s.count)
		var wg sync.WaitGroup
		for i := 0; i < s.parallel; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < s.count/s.parallel; j++ {
					d, err := s.request(client, url, body)
					if err != nil {
						t.Error(s.name, err)
						continue
					}
					ch <- d
				}
			}()
		}
		done := make(chan struct{})
		go func() {
			if s.parallel == 0 {
				time.Sleep(s.pause)
			}
			wg.Wait()
			close(ch)
			close(done)
		}()
		var rss, peak, peakThreads int64
		var samples int64
		var peakPct float64
		last, at := u, start
		measure := func(a usage, now time.Time) {
			rss += a.RSSKiB
			peak = max(peak, a.RSSKiB)
			peakThreads = max(peakThreads, a.Threads)
			samples++
			peakPct = max(peakPct, float64(a.Ticks-last.Ticks)*100/float64(hz)/now.Sub(at).Seconds())
			at, last = now, a
		}
		ticker := time.NewTicker(100 * time.Millisecond)
	loop:
		for {
			select {
			case <-done:
				break loop
			case <-ticker.C:
				if hz == 0 {
					continue
				}
				a := matrixSample(cmd.Process.Pid)
				now := time.Now()
				measure(a, now)
			}
		}
		ticker.Stop()
		elapsed := time.Since(start).Seconds()
		v := matrixSample(cmd.Process.Pid)
		stop := time.Now()
		after := snapshot()
		expected := len(body)
		if s.name != "direct" {
			expected += len("mock") - len("P1")
		}
		if calls.Load() != int64(s.count) || received.Load() != int64(s.count)*int64(expected) {
			t.Errorf("%s: received %d calls/%d bytes; want %d calls of %d bytes", s.name, calls.Load(), received.Load(), s.count, expected)
		}
		var first, content, end, lag, jitter []float64
		for d := range ch {
			first = append(first, d.first)
			content = append(content, d.content)
			end = append(end, d.end)
			lag = append(lag, d.lag...)
			jitter = append(jitter, d.jitter...)
		}
		m := map[string]any{"case": s.name, "seconds": elapsed, "n": len(end), "errors": s.count - len(end), "rps": float64(len(end)) / elapsed,
			"ttfb": percentiles(first), "content": percentiles(content), "total": percentiles(end), "lag": percentiles(lag), "jitter": percentiles(jitter),
			"gc": after.GCs - before.GCs, "pause_ns": after.PauseNS - before.PauseNS, "bytes": after.Alloc - before.Alloc, "mallocs": after.Mallocs - before.Mallocs, "end": after}
		m["upstream_calls"], m["upstream_bytes"] = calls.Load(), received.Load()
		if hz > 0 {
			if v.Ticks < u.Ticks {
				t.Fatal("non-monotonic process CPU time")
			}
			if stop.Sub(at) >= 50*time.Millisecond {
				measure(v, stop)
			}
			m["cpu_ms"] = float64(v.Ticks-u.Ticks) * 1000 / float64(hz)
			m["sample_count"] = samples
			if samples > 0 {
				m["cpu_peak_pct"] = peakPct
			}
		}
		if runtime.GOOS == "linux" {
			if v.RSSKiB == 0 || u.RSSKiB == 0 {
				t.Fatal("invalid /proc sampling")
			}
			if samples > 0 {
				m["rss_mean_kib"] = rss / samples
			}
			m["threads_peak"] = max(peakThreads, v.Threads)
			m["rss_peak_kib"] = max(peak, v.RSSKiB)
			m["rss_end_kib"] = v.RSSKiB
			fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", cmd.Process.Pid))
			must(err)
			m["fd_end"] = len(fds)
			m["write_bytes"] = v.WriteBytes - u.WriteBytes
			m["write_calls"] = v.WriteCalls - u.WriteCalls
		}
		row, err := json.Marshal(m)
		must(err)
		fmt.Println(string(row))
	}
}
