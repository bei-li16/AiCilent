package stats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// StatusClientAbort is the historical log/UI code. Cancellation recording uses
// RecordCanceled so a real upstream HTTP 499 cannot be confused with it.
const StatusClientAbort = 499

type ProviderStats struct {
	Name            string    `json:"name"`
	ModelID         string    `json:"model_id"`
	Priority        int       `json:"priority"`
	Format          string    `json:"format,omitempty"` // Annotated from the running config for the dashboard.
	Total           int64     `json:"total"`
	Success         int64     `json:"success"`
	Fail            int64     `json:"fail"`
	ClientAbort     int64     `json:"client_abort"`     // 下游客户端中途断开次数；不算 provider 失败
	Rate            float64   `json:"rate"`             // 成功率 = Success / (Total - ClientAbort)
	ConsecutiveFail int64     `json:"consecutive_fail"` // 当前连续失败数，成功后归零
	LastErrType     string    `json:"last_err_type"`    // 最近错误类型，如 tpm_limit/rpm_exhausted/not_found/upstream_error
	LastErr         string    `json:"last_err"`         // 最近错误简述（截断）
	LatencySumMs    float64   `json:"-"`                // 累计延迟(ms)，用于算平均
	LatencyCount    int64     `json:"latency_count"`
	LatencyAvgMs    float64   `json:"latency_avg_ms"` // 平均延迟(ms)
	LastLatencyMs   float64   `json:"last_latency_ms"`
	LastActivity    time.Time `json:"last_activity"` // 最近一次尝试时间，用于面板内排序
	// QuotaUntil is annotated by the engine at snapshot time when the
	// account's token plan entitlement is exhausted and parked. It is
	// runtime state, deliberately not persisted in .stats.json.
	QuotaUntil *time.Time `json:"quota_until,omitempty"`
}

type ProviderIdentity struct {
	Name     string
	ModelID  string
	Priority int
}

type ConfiguredProvider struct {
	ProviderIdentity
	Format string
}

func (p ProviderStats) identity() ProviderIdentity {
	return ProviderIdentity{Name: p.Name, ModelID: p.ModelID, Priority: p.Priority}
}

// CBState is a read-only snapshot of one priority's circuit-breaker state.
type CBState struct {
	Priority       int  `json:"priority"`
	Open           bool `json:"open"`
	Failures       int  `json:"failures"`
	CooldownSec    int  `json:"cooldown_sec"`     // 配置的冷却秒数
	CooldownRemSec int  `json:"cooldown_rem_sec"` // 剩余冷却秒数（未熔断或已过冷却为 0）
	SkipRemaining  int  `json:"skip_remaining"`
}

// HitRateCurve is one line of the hit-rate chart. Priority 0 = overall;
// otherwise it is the per-priority rolling success rate.
type HitRateCurve struct {
	Priority  int       `json:"priority"`            // 0 = 全部请求
	Points    []float64 `json:"points"`              // 每个=最近 hitWindowSize 次尝试的成功率(%)
	Requests  []uint64  `json:"requests"`            // corresponding client request sequence, 0 = unknown
	Successes []bool    `json:"successes,omitempty"` // raw outcomes for request-window success rates
	History   []bool    `json:"history,omitempty"`   // outcomes immediately preceding the first displayed sample
}

type ModelLatencyCurve struct {
	Model    string    `json:"model"`
	Points   []float64 `json:"points"`
	Requests []uint64  `json:"requests"`
}

const (
	hitWindowSize    = 50                     // 滚动窗口大小：每个点取最近 50 次尝试
	hitSeriesCap     = 240                    // 曲线保留的最近点数
	hitRateSeriesCap = hitSeriesCap + 100 - 1 // Prehistory for any supported rolling window, at most 100.
)

// rollingHit is a fixed-size ring of the last N attempt outcomes (success
// booleans) with an O(1) running success count.
type rollingHit struct {
	buf  []bool
	pos  int
	full bool
	sum  int // buf 中 true 的个数
}

func (r *rollingHit) push(success bool) {
	if success {
		r.sum++
	}
	if !r.full && len(r.buf) < hitWindowSize {
		r.buf = append(r.buf, success)
		r.pos = len(r.buf) % hitWindowSize
		if len(r.buf) == hitWindowSize {
			r.full = true
			r.pos = 0
		}
		return
	}
	// Overwrite oldest.
	if r.buf[r.pos] {
		r.sum-- // remove the outgoing true
	}
	r.buf[r.pos] = success
	r.pos = (r.pos + 1) % hitWindowSize
}

func (r *rollingHit) rate() float64 {
	n := len(r.buf)
	if n == 0 {
		return 0
	}
	return float64(r.sum) / float64(n) * 100
}

type trendPoint struct {
	value   float64
	request uint64
	success bool
}

type trendSeries []trendPoint

func (s trendSeries) push(v trendPoint) trendSeries {
	return s.pushBounded(v, hitSeriesCap)
}

func (s trendSeries) pushBounded(v trendPoint, limit int) trendSeries {
	if len(s) < limit {
		return append(s, v)
	}
	copy(s, s[1:])
	s[len(s)-1] = v
	return s
}

func (s trendSeries) rateSnapshot(priority int) HitRateCurve {
	start := max(0, len(s)-hitSeriesCap)
	curve := s[start:].snapshot(priority)
	curve.History = make([]bool, start)
	for i, point := range s[:start] {
		curve.History[i] = point.success
	}
	curve.Successes = make([]bool, len(s)-start)
	for i, point := range s[start:] {
		curve.Successes[i] = point.success
	}
	return curve
}

func (s trendSeries) snapshot(priority int) HitRateCurve {
	curve := HitRateCurve{Priority: priority, Points: make([]float64, len(s)), Requests: make([]uint64, len(s))}
	for i, point := range s {
		curve.Points[i], curve.Requests[i] = point.value, point.request
	}
	return curve
}

type Snapshot struct {
	Providers            []ProviderStats     `json:"providers"`
	TotalReq             int64               `json:"total_req"`        // 上游尝试次数（含重试/降级）
	TotalClientReq       int64               `json:"total_client_req"` // 客户端请求数
	TotalClientCompleted int64               `json:"total_client_completed"`
	TotalClientSuccess   int64               `json:"total_client_success"`
	TotalSuccess         int64               `json:"total_success"`
	TotalFail            int64               `json:"total_fail"`
	TotalCanceled        int64               `json:"total_canceled"`
	TotalRate            float64             `json:"total_rate"`
	Running              bool                `json:"running"`
	StartTime            time.Time           `json:"start_time"`
	ResetEpoch           uint64              `json:"reset_epoch"`
	Uptime               string              `json:"uptime"`
	CB                   []CBState           `json:"cb"`
	Curves               []HitRateCurve      `json:"curves"`
	LatencyCurve         []float64           `json:"latency_curve"`  // 端到端首响序列（秒）：客户端请求进入代理→成功尝试收到上游 200 响应头，含排队/429 重试/退避/换号
	LatencyCurves        []HitRateCurve      `json:"latency_curves"` // 同一端到端首响口径，0=汇总，其余按优先级独立采样
	ModelLatencyCurves   []ModelLatencyCurve `json:"model_latency_curves"`
	TrendRequestSeq      uint64              `json:"trend_request_seq"`
	ConfiguredPriorities []int               `json:"configured_priorities"` // 由运行中的 YAML 配置填充，历史记录不参与
	RecentAttempts       []AttemptStats      `json:"recent_attempts"`
	RecentRequests       []RequestTiming     `json:"recent_requests"`
}

// UseConfiguredProviders exposes only the running YAML entries, with empty
// counters for accounts whose current model and priority have no samples yet.
func (s *Snapshot) UseConfiguredProviders(configured []ConfiguredProvider) {
	recorded := make(map[ProviderIdentity]ProviderStats, len(s.Providers))
	for _, p := range s.Providers {
		recorded[p.identity()] = p
	}
	s.Providers = make([]ProviderStats, 0, len(configured))
	for _, provider := range configured {
		id := provider.ProviderIdentity
		p, ok := recorded[id]
		if !ok {
			p = ProviderStats{Name: id.Name, ModelID: id.ModelID, Priority: id.Priority}
		}
		p.Format = provider.Format
		s.Providers = append(s.Providers, p)
	}
}

type RequestTiming struct {
	RequestID       string    `json:"request_id"`
	Model           string    `json:"model"`
	EndedAt         time.Time `json:"ended_at"`
	StatusCode      int       `json:"status_code"`
	FirstResponseMs *float64  `json:"first_response_ms"`
	TotalMs         float64   `json:"total_ms"`
}

type AttemptStats struct {
	RequestID  string    `json:"request_id"`
	Provider   string    `json:"provider"`
	ModelID    string    `json:"model_id"`
	Priority   int       `json:"priority"`
	Success    bool      `json:"success"`
	Outcome    string    `json:"outcome"`
	StatusCode int       `json:"status_code"`
	LatencyMs  float64   `json:"latency_ms"`
	Timestamp  time.Time `json:"timestamp"`
}

const recentAttemptsCap = 200
const trendRequestCap = 100

// Keep writes under the collector lock O(1). Only readers need chronological order.
type recentHistory[T any] struct {
	items  []T
	oldest int
}

func (h *recentHistory[T]) add(v T) {
	if len(h.items) < recentAttemptsCap {
		h.items = append(h.items, v)
		return
	}
	h.items[h.oldest] = v
	h.oldest = (h.oldest + 1) % recentAttemptsCap
}

func (h *recentHistory[T]) snapshot() []T {
	if len(h.items) == 0 {
		return nil
	}
	out := make([]T, len(h.items))
	n := copy(out, h.items[h.oldest:])
	copy(out[n:], h.items[:h.oldest])
	return out
}

type Collector struct {
	revision        atomic.Uint64
	mu              sync.Mutex
	providers       map[ProviderIdentity]*ProviderStats
	totalReq        atomic.Int64 // 上游尝试次数
	totalClient     atomic.Int64 // 客户端请求数
	clientCompleted int64
	clientSuccess   int64
	clientEpoch     uint64
	usageEpoch      uint64
	totalSuccess    atomic.Int64
	totalFail       atomic.Int64
	totalCanceled   atomic.Int64
	startTime       time.Time
	running         atomic.Bool
	statsPath       string
	fileMu          sync.Mutex
	lastSaved       uint64
	hasSaved        bool
	configured      map[ProviderIdentity]bool
	archiveEpoch    string
	// Hit-rate rolling windows (last hitWindowSize outcomes) + time series of
	// rolling success rates. priority 0 = overall.
	overallWin     rollingHit
	prioWin        map[int]*rollingHit
	overallSeries  trendSeries
	prioSeries     map[int]trendSeries
	latencySeries  trendSeries // 成功命中耗时序列（秒，≤240）
	prioLatency    map[int]trendSeries
	modelLatency   map[string]trendSeries
	trendSeq       uint64
	trendRecent    [trendRequestCap]string
	trendIDs       map[string]uint64
	recentAttempts recentHistory[AttemptStats]
	recentRequests recentHistory[RequestTiming]
	usage          usageHistory
}

func New(statsPath string) *Collector {
	c := &Collector{
		providers:    make(map[ProviderIdentity]*ProviderStats),
		startTime:    time.Now(),
		statsPath:    statsPath,
		prioWin:      make(map[int]*rollingHit),
		prioSeries:   make(map[int]trendSeries),
		prioLatency:  make(map[int]trendSeries),
		modelLatency: make(map[string]trendSeries),
		trendIDs:     make(map[string]uint64),
	}
	c.running.Store(true)
	c.load()
	return c
}

// ClassifyError maps an upstream status code + message to a short error type.
func ClassifyError(statusCode int, msg string) string {
	switch {
	case statusCode == 429:
		switch {
		// Checked first: an exhausted token plan is terminal, and it shares the
		// generic `code: "8"` shape with ordinary throttling. Matching on
		// "token plan limit" never fired because the real payload reads
		// "token plan entitlement exhausted".
		case strings.Contains(msg, "entitlement exhausted"), strings.Contains(msg, "token plan limit"):
			return "plan_exhausted"
		case strings.Contains(msg, "rpm exhausted"):
			return "rpm_exhausted"
		case strings.Contains(msg, "TPM limit"), strings.Contains(msg, "tpm limit"):
			return "tpm_limit"
		}
		return "rate_limited"
	case statusCode == 404:
		return "not_found"
	case statusCode == 401 || statusCode == 403:
		return "auth_error"
	case statusCode == 408 || statusCode == 504:
		return "timeout"
	case statusCode >= 500:
		return "upstream_error"
	case statusCode == 0:
		return "network_error"
	}
	return "http_" + strconv.Itoa(statusCode)
}

// Record records one upstream attempt outcome (success or failure).
// statusCode is the upstream HTTP status (0 for network errors); errMsg is the
// raw error message (used to classify the failure type); latency is the attempt duration.
func (c *Collector) Record(requestID, name, modelID string, priority int, success bool, statusCode int, errMsg string, latency time.Duration) {
	c.record(requestID, name, modelID, priority, success, statusCode, errMsg, latency, false)
}

// RecordCanceled is explicit: an actual upstream HTTP 499 remains a failure.
func (c *Collector) RecordCanceled(requestID, name, modelID string, priority int, errMsg string, latency time.Duration) {
	c.record(requestID, name, modelID, priority, false, 0, errMsg, latency, true)
}

func (c *Collector) record(requestID, name, modelID string, priority int, success bool, statusCode int, errMsg string, latency time.Duration, canceled bool) {
	defer c.revision.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	key := ProviderIdentity{Name: name, ModelID: modelID, Priority: priority}
	ps, ok := c.providers[key]
	if !ok {
		ps = &ProviderStats{Name: name, ModelID: modelID, Priority: priority}
		if archived := c.loadArchived(key); archived != nil {
			ps = archived
		}
		c.providers[key] = ps
	}
	ps.Total++
	ps.LastActivity = time.Now()
	latMs := float64(latency.Microseconds()) / 1000.0
	ps.LastLatencyMs = latMs
	ps.LatencySumMs += latMs
	ps.LatencyCount++
	if ps.Total > 0 {
		ps.LatencyAvgMs = ps.LatencySumMs / float64(ps.LatencyCount)
	}
	if success {
		ps.Success++
		ps.ConsecutiveFail = 0
		ps.LastErrType = ""
		ps.LastErr = ""
	} else if canceled {
		// The downstream client walked away. Not the provider's fault:
		// excluded from the fail counter, the consecutive-fail streak, and
		// every success-rate denominator.
		ps.ClientAbort++
		ps.LastErrType = "client_abort"
		// Truncate to keep the stored message short.
		if len(errMsg) > 120 {
			errMsg = errMsg[:120] + "..."
		}
		ps.LastErr = errMsg
	} else {
		ps.Fail++
		ps.ConsecutiveFail++
		ps.LastErrType = ClassifyError(statusCode, errMsg)
		// Truncate to keep the stored message short.
		if len(errMsg) > 120 {
			errMsg = errMsg[:120] + "..."
		}
		ps.LastErr = errMsg
	}
	if ps.Total > 0 {
		if denom := ps.Total - ps.ClientAbort; denom > 0 {
			ps.Rate = float64(ps.Success) / float64(denom) * 100
		}
	}
	outcome := "failed"
	if success {
		outcome = "success"
	}
	recordedStatus := statusCode
	if canceled {
		outcome, recordedStatus = "canceled", 0
	}
	c.recentAttempts.add(AttemptStats{
		RequestID: requestID, Provider: name, ModelID: modelID, Priority: priority,
		Success: success, Outcome: outcome, StatusCode: recordedStatus, LatencyMs: latMs, Timestamp: time.Now(),
	})
	c.totalReq.Add(1)
	// All attempts are counted; cancellations are excluded only from failures
	// and health-rate windows, consistently with the per-provider counters.
	if canceled {
		c.totalCanceled.Add(1)
	} else {
		if success {
			c.totalSuccess.Add(1)
		} else {
			c.totalFail.Add(1)
		}

		// Update health-rate windows under the same lock as counters.
		requestSeq := c.trendIDs[requestID]
		c.overallWin.push(success)
		c.overallSeries = c.overallSeries.pushBounded(trendPoint{value: c.overallWin.rate(), request: requestSeq, success: success}, hitRateSeriesCap)
		pw, ok := c.prioWin[priority]
		if !ok {
			pw = &rollingHit{}
			c.prioWin[priority] = pw
		}
		pw.push(success)
		c.prioSeries[priority] = c.prioSeries[priority].pushBounded(trendPoint{value: pw.rate(), request: requestSeq, success: success}, hitRateSeriesCap)
	}
}

// RecordFirstResponse pushes one end-to-end first-response sample: from the
// proxy receiving the agent's request to the first upstream 200 response
// header, including queueing, failed attempts (429s), retry backoff and
// account/priority switches in between. Called once per successful client
// request; the per-attempt record() path never feeds the latency curves.
func (c *Collector) RecordFirstResponse(requestID, modelID string, priority int, d time.Duration) {
	defer c.revision.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	requestSeq := c.trendIDs[requestID]
	point := trendPoint{value: d.Seconds(), request: requestSeq}
	c.latencySeries = c.latencySeries.push(point)
	c.prioLatency[priority] = c.prioLatency[priority].push(point)
	if modelID != "" {
		c.modelLatency[modelID] = c.modelLatency[modelID].push(point)
	}
}

// RequestEpoch identifies the counting periods when a request was accepted.
type RequestEpoch struct {
	client, usage uint64
}

// RecordClientRequest increments the client-side request counter once per
// inbound client request (distinct from upstream attempts, which include
// retries and degradation).
func (c *Collector) RecordClientRequest(requestID string) RequestEpoch {
	defer c.revision.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.totalClient.Add(1)
	c.trendSeq++
	slot := (c.trendSeq - 1) % trendRequestCap
	delete(c.trendIDs, c.trendRecent[slot])
	c.trendRecent[slot] = requestID
	if requestID != "" {
		c.trendIDs[requestID] = c.trendSeq
	}
	return RequestEpoch{client: c.clientEpoch, usage: c.usageEpoch}
}

// RecordClientOutcome counts the result once per accepted request.
// Requests in flight during reset belong to the previous counting period.
func (c *Collector) RecordClientOutcome(epoch RequestEpoch, success bool) {
	defer c.revision.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch.client != c.clientEpoch {
		return
	}
	c.clientCompleted++
	if success {
		c.clientSuccess++
	}
}

func (c *Collector) Snapshot() Snapshot {
	c.mu.Lock()
	providers := make([]ProviderStats, 0, len(c.providers))
	for _, ps := range c.providers {
		providers = append(providers, *ps)
	}
	overallSeries := append(trendSeries(nil), c.overallSeries...)
	prioSeries := cloneSeries(c.prioSeries)
	latencySeries := append(trendSeries(nil), c.latencySeries...)
	prioLatency := cloneSeries(c.prioLatency)
	modelLatency := cloneSeries(c.modelLatency)
	trendSeq := c.trendSeq
	recentAttempts := c.recentAttempts.snapshot()
	recentRequests := c.recentRequests.snapshot()
	totalReq, totalClient := c.totalReq.Load(), c.totalClient.Load()
	clientCompleted, clientSuccess := c.clientCompleted, c.clientSuccess
	resetEpoch := c.clientEpoch
	totalSuccess, totalFail, totalCanceled := c.totalSuccess.Load(), c.totalFail.Load(), c.totalCanceled.Load()
	c.mu.Unlock()
	// Build hit-rate curves: overall first (priority 0), then per-priority sorted.
	// Done under the lock because Record mutates these slices concurrently.
	curves := make([]HitRateCurve, 0, 1+len(prioSeries))
	curves = append(curves, overallSeries.rateSnapshot(0))
	prios := make([]int, 0, len(prioSeries))
	for p := range prioSeries {
		prios = append(prios, p)
	}
	for i := 1; i < len(prios); i++ {
		for j := i; j > 0 && prios[j-1] > prios[j]; j-- {
			prios[j-1], prios[j] = prios[j], prios[j-1]
		}
	}
	for _, p := range prios {
		curves = append(curves, prioSeries[p].rateSnapshot(p))
	}
	latencyCurves := []HitRateCurve{latencySeries.snapshot(0)}
	for _, p := range prios {
		latencyCurves = append(latencyCurves, prioLatency[p].snapshot(p))
	}
	models := make([]ModelLatencyCurve, 0, len(modelLatency))
	for model, series := range modelLatency {
		sample := series.snapshot(0)
		models = append(models, ModelLatencyCurve{Model: model, Points: sample.Points, Requests: sample.Requests})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Model < models[j].Model })
	totalRate := 0.0
	if eligible := totalSuccess + totalFail; eligible > 0 {
		totalRate = float64(totalSuccess) / float64(eligible) * 100
	}
	running := c.running.Load()
	uptime := time.Since(c.startTime).Round(time.Second).String()

	return Snapshot{
		Providers:            providers,
		TotalReq:             totalReq,
		TotalClientReq:       totalClient,
		TotalClientCompleted: clientCompleted,
		TotalClientSuccess:   clientSuccess,
		TotalSuccess:         totalSuccess,
		TotalFail:            totalFail,
		TotalCanceled:        totalCanceled,
		TotalRate:            totalRate,
		Running:              running,
		StartTime:            c.startTime,
		ResetEpoch:           resetEpoch,
		Uptime:               uptime,
		Curves:               curves,
		LatencyCurve:         latencyCurves[0].Points,
		LatencyCurves:        latencyCurves,
		ModelLatencyCurves:   models,
		TrendRequestSeq:      trendSeq,
		RecentAttempts:       recentAttempts,
		RecentRequests:       recentRequests,
	}
}

// RecordRequestTiming retains bounded request-level samples in memory.
func (c *Collector) RecordRequestTiming(sample RequestTiming) {
	defer c.revision.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recentRequests.add(sample)
}

func (c *Collector) SetRunning(v bool) {
	c.running.Store(v)
	c.revision.Add(1)
}

// Reset zeroes request statistics in place: provider counters, totals,
// hit-rate windows/curves, latency curve and recent attempts. Provider entries
// are kept (zeroed) so the dashboard table keeps listing configured providers.
// The cleared state is persisted immediately so a restart stays cleared.
func (c *Collector) Reset() {
	c.fileMu.Lock()
	c.clearArchives()
	c.mu.Lock()
	c.archiveEpoch = time.Now().UTC().Format(time.RFC3339Nano)
	for _, ps := range c.providers {
		ps.Total = 0
		ps.Success = 0
		ps.Fail = 0
		ps.ClientAbort = 0
		ps.Rate = 0
		ps.ConsecutiveFail = 0
		ps.LastErrType = ""
		ps.LastErr = ""
		ps.LatencySumMs = 0
		ps.LatencyCount = 0
		ps.LatencyAvgMs = 0
		ps.LastLatencyMs = 0
		ps.LastActivity = time.Time{}
	}
	c.overallWin = rollingHit{}
	c.prioWin = make(map[int]*rollingHit)
	c.overallSeries = nil
	c.prioSeries = make(map[int]trendSeries)
	c.latencySeries = nil
	c.prioLatency = make(map[int]trendSeries)
	c.modelLatency = make(map[string]trendSeries)
	c.trendSeq = 0
	c.trendRecent = [trendRequestCap]string{}
	clear(c.trendIDs)
	c.recentAttempts = recentHistory[AttemptStats]{}
	c.recentRequests = recentHistory[RequestTiming]{}
	c.totalReq.Store(0)
	c.totalClient.Store(0)
	c.clientCompleted, c.clientSuccess = 0, 0
	c.clientEpoch++
	c.totalSuccess.Store(0)
	c.totalFail.Store(0)
	c.totalCanceled.Store(0)
	c.mu.Unlock()
	c.fileMu.Unlock()
	c.revision.Add(1)

	c.Save()
}

func (c *Collector) IsRunning() bool {
	return c.running.Load()
}

// ─────────────────────────────────────────────────────────────
//  Persistence
// ─────────────────────────────────────────────────────────────

type persistedProvider struct {
	Name            string    `json:"name"`
	ModelID         string    `json:"model_id"`
	Priority        int       `json:"priority"`
	Total           int64     `json:"total"`
	Success         int64     `json:"success"`
	Fail            int64     `json:"fail"`
	ClientAbort     int64     `json:"client_abort"`
	LatencySumMs    float64   `json:"latency_sum_ms"`
	LatencyCount    int64     `json:"latency_count"`
	ConsecutiveFail int64     `json:"consecutive_fail"`
	LastErrType     string    `json:"last_err_type"`
	LastErr         string    `json:"last_err"`
	LastLatencyMs   float64   `json:"last_latency_ms"`
	LastActivity    time.Time `json:"last_activity"`
}

type persistedState struct {
	ArchiveEpoch    string              `json:"archive_epoch,omitempty"`
	Usage           *usageHistory       `json:"token_usage,omitempty"`
	Providers       []persistedProvider `json:"providers"`
	TotalReq        int64               `json:"total_req"`
	TotalClient     int64               `json:"total_client_req"`
	ClientCompleted int64               `json:"total_client_completed"`
	ClientSuccess   int64               `json:"total_client_success"`
	TotalSuccess    int64               `json:"total_success"`
	TotalFail       int64               `json:"total_fail"`
	TotalCanceled   int64               `json:"total_canceled"`
}

func (c *Collector) Save() {
	_ = c.save(time.Now())
}

func (c *Collector) save(now time.Time) error {
	if c.statsPath == "" {
		return nil
	}
	c.fileMu.Lock()
	defer c.fileMu.Unlock()
	c.mu.Lock()
	c.pruneUsageHoursLocked(now.In(time.Local).Format(usageDateLayout))
	revision := c.revision.Load()
	if c.hasSaved && revision == c.lastSaved {
		c.mu.Unlock()
		return nil
	}
	c.archiveInactiveLocked()
	state := persistedState{
		ArchiveEpoch:    c.archiveEpoch,
		Usage:           c.usage.snapshotForSave(),
		TotalReq:        c.totalReq.Load(),
		TotalClient:     c.totalClient.Load(),
		ClientCompleted: c.clientCompleted,
		ClientSuccess:   c.clientSuccess,
		TotalSuccess:    c.totalSuccess.Load(),
		TotalFail:       c.totalFail.Load(),
		TotalCanceled:   c.totalCanceled.Load(),
		Providers:       make([]persistedProvider, 0, len(c.providers)),
	}
	for _, ps := range c.providers {
		state.Providers = append(state.Providers, persistedProvider{
			Name:            ps.Name,
			ModelID:         ps.ModelID,
			Priority:        ps.Priority,
			Total:           ps.Total,
			Success:         ps.Success,
			Fail:            ps.Fail,
			ClientAbort:     ps.ClientAbort,
			LatencySumMs:    ps.LatencySumMs,
			LatencyCount:    ps.LatencyCount,
			ConsecutiveFail: ps.ConsecutiveFail,
			LastErrType:     ps.LastErrType,
			LastErr:         ps.LastErr,
			LastLatencyMs:   ps.LastLatencyMs,
			LastActivity:    ps.LastActivity,
		})
	}
	c.mu.Unlock()

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := c.statsPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, c.statsPath); err != nil {
		return err
	}
	c.lastSaved, c.hasSaved = revision, true
	return nil
}

func (c *Collector) load() {
	if c.statsPath == "" {
		return
	}
	data, err := os.ReadFile(c.statsPath)
	if err != nil {
		return // no state file yet
	}
	var state persistedState
	if err := json.Unmarshal(data, &state); err != nil {
		return
	}
	c.mu.Lock()
	c.archiveEpoch = state.ArchiveEpoch
	if state.Usage != nil {
		c.usage = *state.Usage
	}
	var canceled int64
	for _, p := range state.Providers {
		canceled += p.ClientAbort
		ps := &ProviderStats{
			Name:            p.Name,
			ModelID:         p.ModelID,
			Priority:        p.Priority,
			Total:           p.Total,
			Success:         p.Success,
			Fail:            p.Fail,
			ClientAbort:     p.ClientAbort,
			LatencySumMs:    p.LatencySumMs,
			LatencyCount:    p.LatencyCount,
			ConsecutiveFail: p.ConsecutiveFail,
			LastErrType:     p.LastErrType,
			LastErr:         p.LastErr,
			LastLatencyMs:   p.LastLatencyMs,
			LastActivity:    p.LastActivity,
		}
		if denom := ps.Total - ps.ClientAbort; denom > 0 {
			ps.Rate = float64(ps.Success) / float64(denom) * 100
		}
		if ps.LatencyCount > 0 {
			ps.LatencyAvgMs = ps.LatencySumMs / float64(ps.LatencyCount)
		}
		c.providers[ps.identity()] = ps
	}
	c.clientCompleted = state.ClientCompleted
	c.clientSuccess = state.ClientSuccess
	c.mu.Unlock()
	// Older drafts excluded cancellations from the global attempt count.
	if state.TotalCanceled < canceled {
		state.TotalCanceled = canceled
	}
	if eligible := state.TotalSuccess + state.TotalFail + state.TotalCanceled; state.TotalReq < eligible {
		state.TotalReq = eligible
	}
	c.totalCanceled.Store(state.TotalCanceled)
	c.totalReq.Store(state.TotalReq)
	c.totalClient.Store(state.TotalClient)
	c.totalSuccess.Store(state.TotalSuccess)
	c.totalFail.Store(state.TotalFail)
}

// StartAutoSave launches a goroutine that persists stats every interval until
// stop is closed. Call Save() once more on shutdown.
func (c *Collector) StartAutoSave(stop <-chan struct{}, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				c.Save()
			case <-stop:
				c.Save()
				return
			}
		}
	}()
	return done
}

// StatsPath returns the on-disk path (for the control API to surface if needed).
func (c *Collector) StatsPath() string { return filepath.ToSlash(c.statsPath) }
