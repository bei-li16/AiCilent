package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"ai-proxy/internal/adapter"
	"ai-proxy/internal/config"
	"ai-proxy/internal/middleware"
	"ai-proxy/internal/ratelimit"
	"ai-proxy/internal/retry"
	"ai-proxy/internal/stats"
	"ai-proxy/internal/stream"
	"ai-proxy/internal/tracer"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// maxRequestBodySize limits the request body to prevent OOM from malicious
// payloads. 50MB leaves room for multimodal requests: a single base64 image
// attachment alone can reach ~5MB, and coding agents attach them on top of
// large conversation history.
const maxRequestBodySize = middleware.MaxRequestBodySize

type Engine struct {
	cfg        *config.Config
	configPath string
	matcher    *Matcher

	// Circuit breaker state (cbMu protects)
	cbMu             sync.Mutex
	failureCount     map[int]int
	circuitOpenSince map[int]*time.Time
	skipRemaining    map[int]int
	probeInFlight    map[int]bool
	probeLease       map[int]uint64
	nextProbeLease   uint64

	// Rate limiters (rlMu protects)
	rlMu         sync.Mutex
	rateLimiters map[string]*ratelimit.TokenBucket
	// coolUntil holds per-provider cooldown deadlines set after exhausting
	// the configured retry budget on 429 responses. Subsequent requests skip
	// the provider until its cooldown expires.
	coolUntil map[string]time.Time
	// quotaUntil holds accounts whose token plan quota is exhausted. It uses a
	// far longer horizon than coolUntil: a rate window slides, a plan quota does
	// not, so re-probing it on the rate-limit timescale only wastes attempts.
	quotaUntil map[string]time.Time

	accounts *accountScheduler

	// Config reload guard
	reloadMu sync.RWMutex

	// Shared HTTP transport for connection reuse
	transport        *http.Transport
	streamMu         sync.Mutex
	streamTransports map[time.Duration]*http.Transport

	// File write mutex for CB state persistence (prevents concurrent write corruption)
	fileMu sync.Mutex

	logWriter  io.Writer
	fileWriter io.Writer
	stats      *stats.Collector
}

func NewEngine(cfg *config.Config, configPath string, logWriter, fileWriter io.Writer, stats *stats.Collector) *Engine {
	if logWriter == nil {
		logWriter = os.Stdout
	}
	if fileWriter == nil {
		fileWriter = logWriter
	}

	rl := make(map[string]*ratelimit.TokenBucket, len(cfg.Providers))
	for _, p := range cfg.Providers {
		if p.RateLimit.Enabled {
			rps := p.RateLimit.RPM / 60.0
			rl[p.Name] = ratelimit.New(rps, p.RateLimit.Burst)
		}
	}

	e := &Engine{
		cfg:              cfg,
		configPath:       configPath,
		matcher:          NewMatcher(cfg.ModelRoutes),
		failureCount:     make(map[int]int),
		circuitOpenSince: make(map[int]*time.Time),
		skipRemaining:    make(map[int]int),
		probeInFlight:    make(map[int]bool),
		probeLease:       make(map[int]uint64),
		accounts:         newAccountScheduler(cfg),
		rateLimiters:     rl,
		coolUntil:        make(map[string]time.Time),
		quotaUntil:       make(map[string]time.Time),
		transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		},
		streamTransports: make(map[time.Duration]*http.Transport),
		logWriter:        logWriter,
		fileWriter:       fileWriter,
		stats:            stats,
	}
	e.loadCBState()
	e.reconcileProviderStats(cfg)
	e.logCBConfig()
	return e
}

// logCBConfig prints the circuit-breaker configuration once per load/reload.
// It used to be emitted on every request, which buried the real CB events.
func (e *Engine) logCBConfig() {
	e.reloadMu.RLock()
	g := e.cfg.Global
	e.reloadMu.RUnlock()
	fmt.Fprintf(e.logWriter,
		"[%s] [-] CB       | [CFG] | config | cb_threshold=%d cb_cooldown=%ds cb_skip_requests=%d rate_limit_cooldown=%ds entitlement_cooldown=%ds\n",
		time.Now().Format("2006-01-02 15:04:05.000"),
		g.CBThreshold, g.CBCooldown, g.CBSkipRequests, e.rateLimitCooldownSec(), e.entitlementCooldownSec())
}

// StartWatcher starts a goroutine that polls the config file for changes
// and hot-reloads the provider configuration.
func (e *Engine) StartWatcher(ctx context.Context, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if interval <= 0 {
		interval = 30 * time.Second
	}

	// The caller may have loaded cfg before a replacement or transient write.
	// Validate the disk version on the first tick too.
	var lastApplied [sha256.Size]byte

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				data, err := os.ReadFile(e.configPath)
				if err != nil {
					continue
				}
				digest := sha256.Sum256(data)
				if digest != lastApplied {
					cfg, err := config.Parse(data, filepath.Ext(e.configPath))
					if err != nil {
						fmt.Fprintf(e.logWriter, "[%s] CONFIG   | hot-reload failed: %v\n",
							time.Now().Format("2006-01-02 15:04:05.000"), err)
					} else {
						e.applyConfig(cfg)
						lastApplied = digest
						fmt.Fprintf(e.logWriter, "[%s] CONFIG   | hot-reloaded from %s\n",
							time.Now().Format("2006-01-02 15:04:05.000"), e.configPath)
					}
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return done
}

func (e *Engine) reloadConfig() error {
	cfg, err := config.Load(e.configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	e.applyConfig(cfg)
	return nil
}

func (e *Engine) applyConfig(cfg *config.Config) {
	e.reloadMu.Lock()
	e.cfg = cfg
	e.matcher = NewMatcher(cfg.ModelRoutes)
	e.reloadMu.Unlock()

	// Rebuild rate limiters
	e.rlMu.Lock()
	newRL := make(map[string]*ratelimit.TokenBucket, len(cfg.Providers))
	for _, p := range cfg.Providers {
		if p.RateLimit.Enabled {
			rps := p.RateLimit.RPM / 60.0
			if old, ok := e.rateLimiters[p.Name]; ok {
				old.SetRate(rps, p.RateLimit.Burst)
				newRL[p.Name] = old
			} else {
				newRL[p.Name] = ratelimit.New(rps, p.RateLimit.Burst)
			}
		}
	}
	e.rateLimiters = newRL
	configuredNames := make(map[string]bool, len(cfg.Providers))
	for _, provider := range cfg.Providers {
		configuredNames[provider.Name] = true
	}
	for name, until := range e.coolUntil {
		if !configuredNames[name] || !time.Now().Before(until) {
			delete(e.coolUntil, name)
		}
	}
	if cfg.Global.RateLimitCooldown <= 0 {
		clear(e.coolUntil)
	}
	for name, until := range e.quotaUntil {
		if !configuredNames[name] || !time.Now().Before(until) {
			delete(e.quotaUntil, name)
		}
	}
	if cfg.Global.EntitlementCooldown < 0 {
		clear(e.quotaUntil)
	}
	e.rlMu.Unlock()

	e.accounts.reconcile(cfg)
	e.pruneStreamTransports(cfg)
	e.reconcileProviderStats(cfg)

	e.logCBConfig()
}

const clientRequestSucceededKey = "client_request_succeeded"

func (e *Engine) HandleRequest(c *gin.Context) {
	if !e.stats.IsRunning() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "proxy is disabled"})
		return
	}

	body, cached := c.Get(middleware.CtxBodyKey)
	requestBody, _ := body.([]byte)
	var err error
	if !cached {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBodySize)
		requestBody, err = io.ReadAll(c.Request.Body)
	}
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large or unreadable"})
		return
	}
	bodyBytes := requestBody
	c.Set(preparationCacheKey, make(map[preparationKey]preparedBody))

	reqStart := time.Now()
	ctx := context.WithValue(c.Request.Context(), startTimeKey, reqStart)
	c.Request = c.Request.WithContext(ctx)

	requestFormat := middleware.GetRequestFormat(c)

	modelName := ""
	if cached {
		if model := gjson.GetBytes(bodyBytes, "model"); model.Type == gjson.String {
			modelName = model.Str
		}
	} else {
		modelName = extractModel(bodyBytes)
	}
	c.Set(middleware.CtxRequestedModel, modelName)
	if modelName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cannot extract model from request"})
		return
	}
	// Count every accepted client request, including requests that later fail
	// because no provider matches the detected protocol.
	epoch := e.stats.RecordClientRequest(middleware.GetReqID(c))
	defer func() { e.stats.RecordClientOutcome(epoch, c.GetBool(clientRequestSucceededKey)) }()

	// Capture the immutable config snapshot before applying model rules. Reloads
	// replace the config pointer, so reading it without this lock is a race.
	e.reloadMu.RLock()
	cfg := e.cfg
	allProviders := e.getOrderedProviders(modelName)
	bodyBytes, modelTimeout := applyModelDefaults(bodyBytes, modelName, cfg.ModelRules)
	e.reloadMu.RUnlock()

	streaming := hasStream(bodyBytes)

	tr := tracer.New(modelName, requestFormat, middleware.GetReqID(c), e.logWriter, e.fileWriter)

	// Request-body log level is read from config (off|snippet|full).
	e.reloadMu.RLock()
	logLevel := e.cfg.Global.LogRequestBody
	e.reloadMu.RUnlock()
	if logLevel == "" {
		logLevel = "snippet"
	}
	tr.LogRequest(c.Request.Method, c.Request.URL.Path, logLevel, buildRequestBodyLog(bodyBytes, logLevel))

	// Normalize OpenAI-only roles before any format conversion, so both the
	// openai->openai passthrough and the openai->anthropic system hoisting see a
	// body the upstream accepts. This runs after LogRequest on purpose: the log
	// keeps showing the role the client actually sent, which is what makes this
	// class of failure diagnosable.
	bodyBytes = normalizeDeveloperRole(bodyBytes)

	// Filter to providers that speak the upstream protocol needed by this
	// request. Responses is an OpenAI client protocol that is adapted to the
	// provider's Chat Completions endpoint, so it uses OpenAI providers.
	providerFormat := upstreamFormat(requestFormat)
	providers := make([]*config.Provider, 0, len(allProviders))
	for _, p := range allProviders {
		if p.Format == providerFormat {
			providers = append(providers, p)
		}
	}
	if len(providers) == 0 {
		tr.LogResult(false, "", 0)
		fmt.Fprint(e.logWriter, tr.Dump())
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no available provider"})
		return
	}
	{
		names := make([]string, len(providers))
		for i, p := range providers {
			names[i] = fmt.Sprintf("%s[P%d]", p.Name, p.Priority)
		}
		tr.LogRoute(modelName, modeFilter(modelName), names)
	}

	groups := groupByPriority(providers)
	if len(groups) == 0 {
		tr.LogResult(false, "", 0)
		fmt.Fprint(e.logWriter, tr.Dump())
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no available provider"})
		return
	}

	var lastErr error
	var completed bool

	for gi, group := range groups {
		if completed || c.Writer.Written() {
			break
		}
		if len(group) == 0 {
			continue
		}

		priority := group[0].Priority

		if gi > 0 {
			reason := fmt.Sprintf("P%d all failed", groups[gi-1][0].Priority)
			if lastErr != nil {
				reason += ": " + lastErr.Error()
			}
			tr.LogDegradeGroup(priority, reason)
		}

		var probeID uint64
		if e.shouldSkipGroup(priority, modelName, tr,
			cfg.Global.CBThreshold, cfg.Global.CBCooldown, cfg.Global.CBSkipRequests, false, &probeID) {
			tr.LogQueue(priority, "skipped (circuit breaker)", 0, len(group))
			continue
		}

		completed, lastErr = e.tryGroup(c, bodyBytes, requestFormat, streaming, group,
			modelTimeout, modelName, tr, cfg, probeID, epoch)
		if completed {
			break
		}
	}

	if completed || c.Writer.Written() {
		return
	}

	tr.LogResult(false, "", 0)
	fmt.Fprint(e.logWriter, tr.Dump())
	status := http.StatusServiceUnavailable
	message := "all provider groups unavailable (circuit breaker or local capacity)"
	if lastErr != nil {
		message = "all providers failed: " + lastErr.Error()
		var apiErr *adapter.APIError
		if errors.As(lastErr, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests {
			status = http.StatusTooManyRequests
		}
	}
	c.JSON(status, gin.H{"error": message})
}

// tryGroup attempts every provider in one priority group, honouring each
// provider's retry policy, and reports whether the request is finished.
//
// Client-initiated cancellations are classified here and deliberately kept out
// of the circuit breaker: a client that closes its connection says nothing
// about backend health.
func (e *Engine) tryGroup(c *gin.Context, body []byte, requestFormat string, streaming bool,
	group []*config.Provider, modelTimeout int, modelName string, tr *tracer.Recorder,
	cfg *config.Config, probeID uint64, epoch stats.RequestEpoch) (bool, error) {

	ctx := c.Request.Context()
	priority := group[0].Priority
	defer func() {
		e.cbMu.Lock()
		if probeID != 0 && e.probeLease[priority] == probeID {
			e.probeInFlight[priority] = false
		}
		e.cbMu.Unlock()
	}()
	startIdx := 0

	var lastErr error
	upstreamFailed := false
	var lastProvider *config.Provider
	lastIdx := 0

	candidates := make([]accountCandidate, len(group))
	for i, provider := range group {
		candidates[i] = accountCandidate{provider: provider, key: identifyAccount(provider)}
	}

	for {
		if ctx.Err() != nil {
			break
		}
		idx, lease, skipped := e.accounts.selectAndStart(ctx, candidates, e.checkRateLimit)
		for _, skip := range skipped {
			lastErr = skip.err
			tr.LogQueue(priority, fmt.Sprintf("provider %s skipping (%v)", group[skip.index].Name, skip.err), skip.index, len(group))
		}
		if idx < 0 {
			break
		}
		provider := group[idx]
		candidates[idx].tried = true

		if lastProvider == nil {
			startIdx = idx
		}
		if lastErr != nil {
			tr.LogDegradeProvider(provider.Name, priority, lastErr.Error())
		}
		lastProvider, lastIdx = provider, idx
		previousAttempt := "never"
		if !lease.previousAttempt.IsZero() {
			previousAttempt = lease.previousAttempt.Format(time.RFC3339Nano)
		}
		tr.LogQueue(priority, fmt.Sprintf("trying provider=%s strategy=least_active_oldest active=%d previous_attempt=%s",
			provider.Name, lease.active, previousAttempt), idx, len(group))

		maxRetries := provider.Retry.MaxRetries
		rm := retry.NewManager(maxRetries, provider.Retry.RetryInterval, provider.Retry.BackoffFactor)
		var previousStart time.Time
		for rm.ShouldRetry() {
			if ctx.Err() != nil {
				if lease != nil {
					lease.finish()
					lease = nil
				}
				break
			}
			attempt := rm.Attempt()
			start := time.Now()
			var startGap time.Duration
			if !previousStart.IsZero() {
				startGap = start.Sub(previousStart)
			}
			previousStart = start

			if lease == nil {
				lease = e.accounts.start(candidates[idx].key)
			}
			probe := &headerProbe{}
			fwdErr := func() error {
				defer lease.finish()
				if streaming {
					return e.forwardRequestStream(c, body, requestFormat, provider, effectiveTimeout(provider.Timeout, modelTimeout), tr, cfg.Global.ReasoningEffortOnNone, probe)
				}
				return e.forwardRequest(c, body, requestFormat, provider, effectiveTimeout(provider.Timeout, modelTimeout), tr, cfg.Global.ReasoningEffortOnNone, probe)
			}()
			lease = nil

			latency := time.Since(start)
			// Provider statistics and the attempt log keep the attempt-scoped
			// time-to-first-response (attempt start -> upstream 200 header);
			// failures keep their wall-clock cost.
			firstResponse := latency
			if !probe.at.IsZero() {
				if d := probe.at.Sub(start); d > 0 {
					firstResponse = d
				}
			}

			if fwdErr == nil {
				c.Set(clientRequestSucceededKey, true)
				e.stats.Record(middleware.GetReqID(c), provider.Name, provider.ModelID, priority, true, http.StatusOK, "", firstResponse)
				// The latency curve is client-request scoped end to end: the
				// agent's request arriving at the proxy until the first
				// upstream 200 response header, so queueing, 429 retries,
				// backoff waits and account/priority switches all count.
				endToEnd := firstResponse
				if requestStart := clientRequestStart(c); !requestStart.IsZero() && !probe.at.IsZero() {
					if d := probe.at.Sub(requestStart); d > 0 {
						endToEnd = d
					}
				}
				e.stats.RecordFirstResponse(middleware.GetReqID(c), provider.ModelID, priority, endToEnd)
				if counts, ok := probe.usage.Counts(provider.Format); ok {
					sample := stats.TokenUsage{Input: counts.Input, Output: counts.Output,
						CachedInput: counts.CachedInput, CacheEligible: counts.CacheEligible}
					if !probe.usage.FirstOutput.IsZero() {
						sample.HasFirstToken = true
						sample.FirstToken = probe.usage.FirstOutput.Sub(start)
						if decode := probe.usage.LastOutput.Sub(probe.usage.FirstOutput); decode >= 25*time.Millisecond {
							sample.Decode = decode
						}
					}
					e.stats.RecordTokenUsage(epoch, provider.ModelID, time.Now(), sample)
				}
				tr.LogAttempt(provider.Name, priority, attempt, maxRetries+1, true, "", latency, startGap)
				e.closeCircuitBreaker(priority, modelName, tr,
					cfg.Global.CBThreshold, cfg.Global.CBCooldown, cfg.Global.CBSkipRequests)
				tr.LogResult(true, provider.Name, idx)
				tr.LogQueue(priority, "released", idx, len(group))
				fmt.Fprint(e.logWriter, tr.Dump())
				return true, nil
			}

			// The client left mid-stream. Not an upstream failure: no failover
			// (nobody to write to) and no circuit-breaker penalty.
			if errors.Is(fwdErr, errClientGoneIncomplete) || isRequestCanceled(c, fwdErr) {
				e.stats.RecordCanceled(middleware.GetReqID(c), provider.Name, provider.ModelID, priority, "client disconnected", latency)
				tr.LogAttemptCanceled(provider.Name, priority, attempt, maxRetries+1, latency, startGap)
				tr.LogQueue(priority, "released (client disconnected)", idx, len(group))
				tr.LogCanceled(provider.Name, idx)
				fmt.Fprint(e.logWriter, tr.Dump())
				return true, nil
			}

			statusCode, errMsg := errorDetail(fwdErr)
			e.stats.Record(middleware.GetReqID(c), provider.Name, provider.ModelID, priority, false, statusCode, errMsg, latency)
			tr.LogAttempt(provider.Name, priority, attempt, maxRetries+1, false, fwdErr.Error(), latency, startGap)
			lastErr = fwdErr
			upstreamFailed = upstreamFailed || breakerFailure(fwdErr)

			// An exhausted token plan recovers neither on retry nor on the next
			// rate window: park the account for the long horizon and fail over
			// at once instead of spending the whole retry budget on it. It is
			// also deliberately kept out of the circuit breaker — the endpoint
			// is healthy, this account simply cannot pay for the request.
			if apiErr, ok := fwdErr.(*adapter.APIError); ok && apiErr.EntitlementExhausted() {
				if parked := e.markProviderQuotaExhausted(provider.Name); parked > 0 {
					tr.LogQueue(priority, fmt.Sprintf(
						"provider %s token plan entitlement exhausted | no retry, parked %v",
						provider.Name, parked), idx, len(group))
				} else {
					e.markProviderCooldown(provider.Name)
					tr.LogQueue(priority, fmt.Sprintf(
						"provider %s token plan entitlement exhausted | no retry, cooling %ds",
						provider.Name, e.rateLimitCooldownSec()), idx, len(group))
				}
				for i := range candidates {
					if candidates[i].key == candidates[idx].key {
						candidates[i].tried = true
					}
				}
				break
			}

			if statusCode == http.StatusTooManyRequests && attempt == maxRetries+1 {
				e.markProviderCooldown(provider.Name)
				for i := range candidates {
					if candidates[i].key == candidates[idx].key {
						candidates[i].tried = true
					}
				}
				break // cool down and fail over only after the YAML retry budget is exhausted
			}

			if c.Writer.Written() {
				tr.LogQueue(priority, "released (stream written)", idx, len(group))
				tr.LogResult(false, provider.Name, idx)
				if breakerFailure(fwdErr) {
					e.recordGroupFailure(modelName, priority, tr,
						cfg.Global.CBThreshold, cfg.Global.CBCooldown, cfg.Global.CBSkipRequests, probeID)
				}
				fmt.Fprint(e.logWriter, tr.Dump())
				return true, nil
			}

			if apiErr, ok := fwdErr.(*adapter.APIError); ok && !apiErr.Retryable() {
				tr.LogSkipRetry(provider.Name, priority, apiErr.StatusCode)
				break
			}

			if ctx.Err() != nil {
				break
			}

			// Pace the next attempt from this attempt's start, not its end: a
			// slow response that already covered the interval retries immediately,
			// an early one waits only the remainder. Skipped after the final attempt.
			if attempt < maxRetries+1 {
				if err := rm.WaitPaced(ctx, latency); err != nil {
					break
				}
			}
		}

		if c.Writer.Written() {
			return true, lastErr
		}
		if ctx.Err() != nil {
			// The client is gone; another provider would have nobody to write
			// to. Leave the final bookkeeping to the block below.
			break
		}
	}

	if !c.Writer.Written() {
		// A client that disappeared while we were backing off is not a backend
		// signal: report it without touching the breaker.
		if ctx.Err() != nil {
			name := ""
			if lastProvider != nil {
				name = lastProvider.Name
			}
			tr.LogQueue(priority, "released (client disconnected)", startIdx, len(group))
			tr.LogCanceled(name, lastIdx)
			fmt.Fprint(e.logWriter, tr.Dump())
			return true, lastErr
		}
		tr.LogQueue(priority, "released (all failed)", startIdx, len(group))
		if upstreamFailed {
			e.recordGroupFailure(modelName, priority, tr,
				cfg.Global.CBThreshold, cfg.Global.CBCooldown, cfg.Global.CBSkipRequests, probeID)
		}
	}
	return false, lastErr
}

// A cooldown or exhausted skip budget permits one probe, never an unbounded
// reset of the breaker. Its outcome decides when the breaker really closes.
func (e *Engine) shouldSkipGroup(priority int, modelName string, tr *tracer.Recorder, threshold, cooldownSec, skipRequests int, _ bool, lease ...*uint64) bool {
	e.cbMu.Lock()
	defer e.cbMu.Unlock()
	openSince := e.circuitOpenSince[priority]
	if openSince == nil || e.failureCount[priority] < threshold {
		return false
	}
	if e.probeInFlight[priority] {
		tr.LogCircuitBreaker(priority, "skip", "condition=probe_in_flight")
		return true
	}
	if time.Since(*openSince) >= time.Duration(cooldownSec)*time.Second || e.skipRemaining[priority] <= 0 {
		e.nextProbeLease++
		e.probeInFlight[priority] = true
		e.probeLease[priority] = e.nextProbeLease
		if len(lease) > 0 && lease[0] != nil {
			*lease[0] = e.nextProbeLease
		}
		tr.LogCircuitBreaker(priority, "half-open", "condition=probe_admitted model="+modelName)
		return false
	}
	e.skipRemaining[priority]--
	tr.LogCircuitBreaker(priority, "skip", fmt.Sprintf("condition=cooldown_pending skip_remaining=%d", e.skipRemaining[priority]))
	return true
}

func breakerFailure(err error) bool {
	var apiErr *adapter.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == 408 || apiErr.StatusCode >= 500
	}
	return !errors.Is(err, errClientGoneIncomplete)
}

func (e *Engine) recordGroupFailure(modelName string, priority int, tr *tracer.Recorder, threshold, cooldownSec, skipRequests int, lease ...uint64) {
	e.cbMu.Lock()

	e.failureCount[priority]++
	failures := e.failureCount[priority]

	wasProbe := len(lease) > 0 && lease[0] != 0 && e.probeLease[priority] == lease[0] && e.probeInFlight[priority]
	if failures >= threshold && (e.circuitOpenSince[priority] == nil || wasProbe) {
		now := time.Now()
		e.circuitOpenSince[priority] = &now
		e.skipRemaining[priority] = skipRequests
		tr.LogCircuitBreaker(priority, "opened",
			fmt.Sprintf("condition=failures_reached_threshold model=%s cb_threshold=%d failures=%d/%d cooldown=%ds skip_requests=%d",
				modelName, threshold, failures, threshold, cooldownSec, skipRequests))
	} else {
		tr.LogCircuitBreaker(priority, "failure-count",
			fmt.Sprintf("condition=group_all_failed model=%s failures=%d/%d (threshold=%d)",
				modelName, failures, threshold, threshold))
	}
	e.cbMu.Unlock()

	e.saveCBState()
}

func (e *Engine) closeCircuitBreaker(priority int, modelName string, tr *tracer.Recorder, threshold, cooldownSec, skipRequests int) {
	e.cbMu.Lock()

	wasOpen := e.circuitOpenSince[priority] != nil
	prevFailures := e.failureCount[priority]
	changed := wasOpen || prevFailures != 0 || e.skipRemaining[priority] != skipRequests

	e.failureCount[priority] = 0
	e.probeInFlight[priority] = false
	e.probeLease[priority] = 0
	e.circuitOpenSince[priority] = nil
	e.skipRemaining[priority] = skipRequests

	if wasOpen {
		tr.LogCircuitBreaker(priority, "closed",
			fmt.Sprintf("condition=request_succeeded model=%s previous_failures=%d reset to 0 skip_remaining=%d",
				modelName, prevFailures, skipRequests))
	} else if prevFailures > 0 {
		tr.LogCircuitBreaker(priority, "reset",
			fmt.Sprintf("condition=request_succeeded model=%s previous_failures=%d reset to 0 skip_remaining=%d",
				modelName, prevFailures, skipRequests))
	}
	e.cbMu.Unlock()

	if changed {
		e.saveCBState()
	}
}

func upstreamOrigin(baseURL string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.ToLower(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host
}

// headerProbe records the moment an upstream attempt receives a successful
// (200) response header. The dashboard latency curve measures this
// time-to-first-response (attempt start -> 200 header) instead of the full
// transfer duration, so it reflects how fast a model starts answering.
type headerProbe struct {
	at    time.Time
	usage stream.UsageMeter
}

func (p *headerProbe) wrap(rt http.RoundTripper) http.RoundTripper {
	if p == nil {
		return rt
	}
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := rt.RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			p.at = time.Now()
		}
		return resp, err
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (e *Engine) streamTransport(timeout int) *http.Transport {
	headerTimeout := time.Duration(timeout) * time.Second

	e.streamMu.Lock()
	defer e.streamMu.Unlock()
	if transport := e.streamTransports[headerTimeout]; transport != nil {
		return transport
	}
	// Old in-flight requests can introduce stale variants after a reload.
	if len(e.streamTransports) >= 16 {
		for key, old := range e.streamTransports {
			delete(e.streamTransports, key)
			old.CloseIdleConnections()
			break
		}
	}
	transport := e.transport.Clone()
	transport.ResponseHeaderTimeout = headerTimeout
	e.streamTransports[headerTimeout] = transport
	return transport
}

func (e *Engine) CloseIdleConnections() {
	e.transport.CloseIdleConnections()
	e.streamMu.Lock()
	defer e.streamMu.Unlock()
	for _, transport := range e.streamTransports {
		transport.CloseIdleConnections()
	}
}

// checkRateLimit checks the optional upstream cooldown and the local limiter.
// Both are disabled unless explicitly enabled in the configuration.
func (e *Engine) checkRateLimit(providerName string) error {
	quotaSec := e.entitlementCooldownSec()
	cooldownEnabled := e.rateLimitCooldownSec() > 0
	now := time.Now()
	e.rlMu.Lock()
	// Checked first on purpose: an exhausted plan outranks the rate-limit
	// cooldown that the same 429 would otherwise also have set, and the skip
	// message has to name the real reason.
	if quotaSec > 0 {
		if until, parked := e.quotaUntil[providerName]; parked {
			if now.Before(until) {
				remain := until.Sub(now)
				e.rlMu.Unlock()
				return &adapter.APIError{
					StatusCode: http.StatusTooManyRequests,
					Message: fmt.Sprintf("provider %s token plan entitlement exhausted (%v left)",
						providerName, remain.Round(time.Second)),
				}
			}
			delete(e.quotaUntil, providerName)
		}
	}
	until, cooling := e.coolUntil[providerName]
	if cooling && cooldownEnabled && now.Before(until) {
		remain := until.Sub(now)
		e.rlMu.Unlock()
		return &adapter.APIError{
			StatusCode: http.StatusTooManyRequests,
			Message:    fmt.Sprintf("provider %s cooling down after upstream 429 (%v left)", providerName, remain.Round(time.Second)),
		}
	}
	if cooling {
		delete(e.coolUntil, providerName)
	}
	rl := e.rateLimiters[providerName]
	e.rlMu.Unlock()

	if rl == nil {
		return nil
	}
	if !rl.Allow(providerName) {
		return &adapter.APIError{
			StatusCode: http.StatusTooManyRequests,
			Message:    fmt.Sprintf("rate limit exceeded for provider %s", providerName),
		}
	}
	return nil
}

// markProviderCooldown parks a provider after its configured retries still
// end in 429, giving the rate-limit window time to slide before new requests.
func (e *Engine) markProviderCooldown(providerName string) {
	sec := e.rateLimitCooldownSec()
	if sec <= 0 || providerName == "" {
		return
	}
	e.rlMu.Lock()
	e.coolUntil[providerName] = time.Now().Add(time.Duration(sec) * time.Second)
	e.rlMu.Unlock()
}

func (e *Engine) rateLimitCooldownSec() int {
	e.reloadMu.RLock()
	sec := e.cfg.Global.RateLimitCooldown
	e.reloadMu.RUnlock()
	if sec <= 0 {
		return 0
	}
	return sec
}

// defaultEntitlementCooldownSec parks an account with an exhausted token plan
// for 5 minutes unless the configuration asks for something else. The exact
// refill instant is unknown, so this is a probe interval, not a deadline.
const defaultEntitlementCooldownSec = 300

// markProviderQuotaExhausted parks an account whose token plan quota is gone
// and returns the park duration. Unlike a rate limit this does not clear on the
// next window, so the horizon is measured in minutes and the account is only
// re-probed once it expires. A zero return means the special handling is
// disabled and the caller should fall back to the ordinary 429 cooldown.
func (e *Engine) markProviderQuotaExhausted(providerName string) time.Duration {
	sec := e.entitlementCooldownSec()
	if sec <= 0 || providerName == "" {
		return 0
	}
	park := time.Duration(sec) * time.Second
	e.rlMu.Lock()
	e.quotaUntil[providerName] = time.Now().Add(park)
	e.rlMu.Unlock()
	return park
}

// QuotaSnapshot returns the park-until timestamps of providers whose token
// plan entitlement is currently exhausted. The dashboard uses it to count
// down to the next probe. Expired entries are left out; parking itself is
// in-memory only, so a restart simply re-probes immediately.
func (e *Engine) QuotaSnapshot() map[string]time.Time {
	now := time.Now()
	e.rlMu.Lock()
	defer e.rlMu.Unlock()
	out := make(map[string]time.Time, len(e.quotaUntil))
	for name, until := range e.quotaUntil {
		if now.Before(until) {
			out[name] = until
		}
	}
	return out
}

func (e *Engine) entitlementCooldownSec() int {
	e.reloadMu.RLock()
	sec := e.cfg.Global.EntitlementCooldown
	e.reloadMu.RUnlock()
	switch {
	case sec < 0:
		return 0
	case sec == 0:
		return defaultEntitlementCooldownSec
	}
	return sec
}

// isRequestCanceled reports whether err is the cancellation of the downstream
// request context (the client closed the connection), as opposed to our own
// deadline or an upstream failure.
func isRequestCanceled(c *gin.Context, err error) bool {
	ctxErr := c.Request.Context().Err()
	return ctxErr != nil && errors.Is(err, ctxErr)
}

func (e *Engine) forwardRequest(c *gin.Context, body []byte, requestFormat string, provider *config.Provider, timeout int, tr *tracer.Recorder, effortOnNone string, probes ...*headerProbe) error {
	var respBody []byte
	var err error

	prepared := cachedPreparation(c, body, requestFormat, provider, effortOnNone)
	if prepared.err != nil {
		return prepared.err
	}
	body, originalEffort, upstreamEffort := prepared.body, prepared.original, prepared.upstream

	requestCtx := c.Request.Context()
	if timeout > 0 {
		var cancel context.CancelFunc
		requestCtx, cancel = context.WithTimeout(requestCtx, time.Duration(timeout)*time.Second)
		defer cancel()
	}

	tr.LogReasoningEffortChange(provider.Name, provider.Priority, provider.ModelID, originalEffort, upstreamEffort)
	requestID := middleware.GetReqID(c)
	rt := http.RoundTripper(e.transport)
	if len(probes) > 0 {
		rt = probes[0].wrap(rt)
	}
	if provider.Format == "openai" {
		respBody, err = adapter.CallOpenAIRawContext(requestCtx, provider.BaseURL, provider.APIKey, body, timeout, requestID, rt)
	} else {
		respBody, err = adapter.CallAnthropicRawContext(requestCtx, provider.BaseURL, provider.APIKey, provider.AuthType, body, timeout, requestID, rt)
	}

	if err != nil {
		return err
	}

	if len(probes) > 0 && probes[0] != nil {
		probes[0].usage.ObserveJSON(respBody, provider.Format)
	}

	if provider.Format != requestFormat {
		respBody, err = adapter.ConvertResponse(respBody, provider.Format, requestFormat, provider.ModelID)
		if err != nil {
			return fmt.Errorf("convert response: %w", err)
		}
	}

	c.Data(http.StatusOK, "application/json", respBody)
	return nil
}

func upstreamFormat(requestFormat string) string {
	if requestFormat == "responses" {
		return "openai"
	}
	return requestFormat
}

// SenseNova Kimi streams omit usage unless requested. Other upstreams can
// report usage themselves or honor the caller's stream_options.
func requestStreamUsage(body []byte, provider *config.Provider) ([]byte, bool) {
	if provider.Format != "openai" || provider.ModelID != "kimi-k3" || !isSensenovaProvider(provider.BaseURL) {
		return body, false
	}
	options := gjson.GetBytes(body, "stream_options")
	if (options.Exists() && !options.IsObject()) || options.Get("include_usage").Exists() {
		return body, false
	}
	updated, err := sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		return body, false
	}
	return updated, true
}

func (e *Engine) forwardRequestStream(c *gin.Context, body []byte, requestFormat string, provider *config.Provider, timeout int, tr *tracer.Recorder, effortOnNone string, probes ...*headerProbe) error {
	prepared := cachedPreparation(c, body, requestFormat, provider, effortOnNone)
	if prepared.err != nil {
		return prepared.err
	}
	body, originalEffort, upstreamEffort := prepared.body, prepared.original, prepared.upstream
	var meter *stream.UsageMeter
	injectedUsage := false
	if len(probes) > 0 && probes[0] != nil {
		meter = &probes[0].usage
		body, injectedUsage = requestStreamUsage(body, provider)
	}

	path := "/chat/completions"
	if provider.Format == "anthropic" {
		path = "/v1/messages"
	}
	url := provider.BaseURL + path

	// Overall stream duration cap, configurable via global.max_stream_minutes
	// (default 3). A stream that trickles data forever would never trigger
	// the idle timeout, so this context acts as a hard safety net.
	e.reloadMu.RLock()
	maxStreamMin := e.cfg.Global.MaxStreamMinutes
	e.reloadMu.RUnlock()
	if maxStreamMin <= 0 {
		maxStreamMin = 3
	}
	streamCtx, streamCancel := context.WithTimeout(c.Request.Context(), time.Duration(maxStreamMin)*time.Minute)
	defer streamCancel()

	httpReq, err := http.NewRequestWithContext(streamCtx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if requestID := middleware.GetReqID(c); requestID != "" {
		httpReq.Header.Set("X-Request-ID", requestID)
	}
	if provider.Format == "openai" {
		httpReq.Header.Set("Authorization", "Bearer "+provider.APIKey)
	} else {
		httpReq.Header.Set("anthropic-version", "2023-06-01")
		if provider.AuthType == "bearer" {
			httpReq.Header.Set("Authorization", "Bearer "+provider.APIKey)
		} else {
			httpReq.Header.Set("x-api-key", provider.APIKey)
		}
	}

	// A shared transport reuses TLS/HTTP2 connections and avoids leaving one
	// idle connection pool behind for every completed streaming request.
	rt := http.RoundTripper(e.streamTransport(timeout))
	if len(probes) > 0 {
		rt = probes[0].wrap(rt)
	}
	client := &http.Client{Transport: rt}
	tr.LogReasoningEffortChange(provider.Name, provider.Priority, provider.ModelID, originalEffort, upstreamEffort)
	streamStart := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("send request: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		message := adapter.ReadErrorBody(resp.Body)
		resp.Body.Close()
		return &adapter.APIError{StatusCode: resp.StatusCode, Message: message}
	}

	ttfb := time.Since(streamStart)
	tr.LogTTFB(provider.Name, provider.Priority, ttfb, http.StatusOK)

	if !c.Writer.Written() {
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
	}

	idleReader := newIdleTimeoutReader(resp.Body, time.Duration(timeout)*time.Second)
	defer idleReader.Close()

	gate := newSSECommitWriter(c.Writer)
	tracker := newTerminalWriter(gate, requestFormat)
	if requestFormat == "responses" && provider.Format == "openai" {
		tracker.framer.MaxBytes = stream.MaxGeneratedEventBytes
	}
	if requestFormat != provider.Format {
		err = adapter.StreamConvertResponse(idleReader, tracker, provider.Format, requestFormat, meter)
	} else {
		tracker.usage = meter
		tracker.hideUsage = injectedUsage
		_, err = io.Copy(tracker, idleReader)
	}

	if errors.Is(err, errStreamTerminal) {
		err = nil
	}
	if err == nil && !tracker.Terminated() {
		err = tracker.Finish()
		if errors.Is(err, errStreamTerminal) {
			err = nil
		}
		if err == nil && !tracker.Terminated() {
			// Compatibility is limited to a clean EOF after a semantic finish.
			// Never turn a timeout, cancellation, or truncated event into success.
			err = writeStreamTerminator(tracker, requestFormat)
			if errors.Is(err, errStreamTerminal) {
				err = nil
			}
		}
	}
	if err == nil && !gate.Committed() {
		err = fmt.Errorf("upstream stream ended before the first event")
	}
	var writeErr *downstreamWriteError
	if err != nil && (errors.As(err, &writeErr) || isRequestCanceled(c, err)) {
		err = fmt.Errorf("%w: %v", errClientGoneIncomplete, err)
	}
	requestStart := middleware.RequestStartedAt(c)
	if requestStart.IsZero() {
		requestStart, _ = c.Request.Context().Value(startTimeKey).(time.Time)
		if requestStart.IsZero() {
			requestStart = streamStart
		}
	}
	tr.LogStreamEnd(tracker.Answered(), tracker.Terminated(), time.Since(requestStart), err)
	// An upstream failure may be reported inside an already committed stream.
	// A disconnected downstream must not receive an additional error event.
	if err != nil && c.Writer.Written() && !errors.Is(err, errClientGoneIncomplete) {
		errMsg := err.Error()
		if len(errMsg) > 500 {
			errMsg = errMsg[:500] + "..."
		}
		var payload interface{}
		if requestFormat == "responses" {
			payload = map[string]string{"type": "error", "code": "stream_interrupted", "message": "stream interrupted: " + errMsg}
		} else if requestFormat == "anthropic" {
			payload = map[string]interface{}{
				"type": "error",
				"error": map[string]string{
					"type":    "api_error",
					"message": "stream interrupted: " + errMsg,
				},
			}
		} else {
			payload = map[string]interface{}{
				"error": map[string]string{"message": "stream interrupted: " + errMsg},
			}
		}
		payloadJSON, marshalErr := json.Marshal(payload)
		if marshalErr == nil {
			if requestFormat == "anthropic" || requestFormat == "responses" {
				fmt.Fprintf(c.Writer, "event: error\ndata: %s\n\n", payloadJSON)
			} else {
				fmt.Fprintf(c.Writer, "data: %s\n\n", payloadJSON)
			}
		}
		if f, ok := c.Writer.(http.Flusher); ok {
			f.Flush()
		}
	}

	return err
}

type startTimeContextKey struct{}

var startTimeKey = startTimeContextKey{}

// clientRequestStart returns when the agent's request arrived at the proxy.
// The Logger middleware stamps it before routing; the context value set in
// HandleRequest (after the body is read) is the fallback used by tests and
// handlers invoked without the middleware chain.
func clientRequestStart(c *gin.Context) time.Time {
	if start := middleware.RequestStartedAt(c); !start.IsZero() {
		return start
	}
	start, _ := c.Request.Context().Value(startTimeKey).(time.Time)
	return start
}

const maxPendingSSEBytes = 1 << 20

// sseCommitWriter buffers upstream output until it contains one complete SSE
// event with a data field. This keeps the downstream response uncommitted when
// an upstream only sends heartbeats, a partial event, or closes immediately,
// allowing the router to retry or fail over to another provider.
type sseCommitWriter struct {
	w         http.ResponseWriter
	pending   []byte
	committed bool
}

func newSSECommitWriter(w http.ResponseWriter) *sseCommitWriter {
	return &sseCommitWriter{w: w}
}

func (w *sseCommitWriter) Committed() bool {
	return w.committed
}

func (w *sseCommitWriter) Write(p []byte) (int, error) {
	if w.committed {
		if err := w.writeAndFlush(p); err != nil {
			return 0, err
		}
		return len(p), nil
	}

	w.pending = append(w.pending, p...)
	for {
		end := sseEventEnd(w.pending)
		if end < 0 {
			if len(w.pending) > maxPendingSSEBytes {
				return 0, fmt.Errorf("first SSE event exceeds %d bytes", maxPendingSSEBytes)
			}
			return len(p), nil
		}

		event := w.pending[:end]
		if sseEventHasData(event) {
			w.committed = true
			if err := w.writeAndFlush(w.pending); err != nil {
				return 0, err
			}
			w.pending = nil
			return len(p), nil
		}

		// Pre-data comments are heartbeats. They should not prevent failover and
		// need not be replayed once a real event arrives.
		w.pending = w.pending[end:]
	}
}

func (w *sseCommitWriter) writeAndFlush(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if n, err := w.w.Write(p); err != nil {
		return err
	} else if n != len(p) {
		return io.ErrShortWrite
	}
	if f, ok := w.w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func sseEventEnd(data []byte) int {
	lf := bytes.Index(data, []byte("\n\n"))
	crlf := bytes.Index(data, []byte("\r\n\r\n"))
	switch {
	case lf < 0 && crlf < 0:
		return -1
	case lf < 0:
		return crlf + 4
	case crlf < 0:
		return lf + 2
	case lf < crlf:
		return lf + 2
	default:
		return crlf + 4
	}
}

func sseEventHasData(event []byte) bool {
	normalized := bytes.ReplaceAll(event, []byte("\r\n"), []byte("\n"))
	for _, line := range bytes.Split(normalized, []byte("\n")) {
		line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
		if bytes.Equal(line, []byte("data")) || bytes.HasPrefix(line, []byte("data:")) {
			return true
		}
	}
	return false
}

// ─────────────────────────────────────────────────────────────
//  Stream completion tracking
// ─────────────────────────────────────────────────────────────

// idleTimeoutError marks reads that stopped because the upstream went silent.
// It is a distinct type so the router can tell "upstream stalled" apart from
// "client finished" and "we hit the overall stream cap".
type idleTimeoutError struct{ timeout time.Duration }

func (e *idleTimeoutError) Error() string { return fmt.Sprintf("idle timeout after %v", e.timeout) }

func isIdleTimeoutErr(err error) bool {
	var target *idleTimeoutError
	return errors.As(err, &target)
}

type idleTimeoutReader struct {
	r         io.ReadCloser
	timeout   time.Duration
	timer     *time.Timer
	closeOnce sync.Once
	mu        sync.Mutex
	reading   bool
	closed    bool
	timedOut  bool
	deadline  time.Time
}

// newIdleTimeoutReader wraps an io.ReadCloser with an idle timeout.
// If no data arrives within timeout, reads return an error.
// Close is safe to call multiple times (sync.Once).
func newIdleTimeoutReader(r io.ReadCloser, timeout time.Duration) *idleTimeoutReader {
	reader := &idleTimeoutReader{
		r:       r,
		timeout: timeout,
	}
	reader.timer = time.AfterFunc(time.Hour, reader.expire)
	reader.timer.Stop()
	return reader
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	if r.timedOut {
		r.mu.Unlock()
		return 0, &idleTimeoutError{timeout: r.timeout}
	}
	if r.closed {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	r.reading = true
	r.deadline = time.Now().Add(r.timeout)
	if r.timeout > 0 {
		r.timer.Reset(r.timeout)
	}
	r.mu.Unlock()

	// HTTP response bodies guarantee Close unblocks Read. Reuse one timer,
	// with no goroutine/channel/buffer allocation for each upstream chunk.
	n, err := r.r.Read(p)
	r.mu.Lock()
	r.reading = false
	r.timer.Stop()
	timedOut := r.timedOut
	r.mu.Unlock()
	if timedOut {
		return n, &idleTimeoutError{timeout: r.timeout}
	}
	return n, err
}

func (r *idleTimeoutReader) expire() {
	r.mu.Lock()
	if !r.reading || r.closed || time.Now().Before(r.deadline) {
		r.mu.Unlock()
		return
	}
	r.timedOut = true
	r.mu.Unlock()
	r.Close()
}

func (r *idleTimeoutReader) Close() error {
	var err error
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.timer.Stop()
		r.mu.Unlock()
		err = r.r.Close()
	})
	return err
}

// OpenAIModelIDs lists model IDs and routes backed by the running OpenAI configuration.
func (e *Engine) OpenAIModelIDs() []string {
	e.reloadMu.RLock()
	defer e.reloadMu.RUnlock()

	ids := make(map[string]struct{})
	openAIProviders := make(map[string]struct{})
	keywords := map[string]struct{}{"Max": {}, "Flash": {}, "Medium": {}}
	for _, p := range e.cfg.Providers {
		if p.Format != "openai" {
			continue
		}
		openAIProviders[p.Name] = struct{}{}
		if config.IsRouteKeyword(p.ModelID) {
			keywords[p.ModelID] = struct{}{}
		} else if p.ModelID != "" {
			ids[p.ModelID] = struct{}{}
		}
		keywords[fmt.Sprintf("P%d", p.Priority)] = struct{}{}
	}
	for _, route := range e.cfg.ModelRoutes {
		if config.IsRouteKeyword(route.Alias) {
			keywords[route.Alias] = struct{}{}
			continue
		}
		if config.IsRouteKeyword(route.Target) {
			// A hard route takes precedence even when the alias is also a real model ID.
			keywords[route.Alias] = struct{}{}
			delete(ids, route.Alias)
		} else if _, ok := openAIProviders[route.Target]; ok {
			ids[route.Alias] = struct{}{}
		}
	}
	for keyword := range keywords {
		for _, p := range e.getOrderedProviders(keyword) {
			if p.Format == "openai" {
				ids[keyword] = struct{}{}
				break
			}
		}
	}
	result := make([]string, 0, len(ids))
	for id := range ids {
		result = append(result, id)
	}
	sort.Strings(result)
	return result
}

func (e *Engine) getOrderedProviders(modelName string) []*config.Provider {
	if providers, ok := e.filterByKeyword(modelName); ok {
		return providers
	}

	matched := make(map[string]bool)
	var result []*config.Provider

	if target, ok := e.matcher.Match(modelName); ok {
		// Keyword targets are hard selections, identical to the client sending
		// the keyword itself, and take precedence over provider names: a
		// provider literally named "P1" or "Max" is shadowed by the keyword.
		if providers, ok := e.filterByKeyword(target); ok {
			return providers
		}
		// Provider-name targets keep the legacy soft-pin semantics: the target
		// provider leads the chain and every other provider stays available as
		// fallback.
		for i := range e.cfg.Providers {
			if e.cfg.Providers[i].Name == target {
				result = append(result, &e.cfg.Providers[i])
				matched[target] = true
				break
			}
		}
	}

	for i := range e.cfg.Providers {
		if p := &e.cfg.Providers[i]; p.ModelID == modelName && !matched[p.Name] {
			result = append(result, p)
			matched[p.Name] = true
		}
	}

	if target, ok := e.matcher.Default(); ok && !matched[target] {
		// The default route resolves through the same rules but stays soft: a
		// keyword expands to its band at the default position, and the
		// remaining providers still follow as fallback.
		if keyword, isKeyword := e.filterByKeyword(target); isKeyword {
			for _, p := range keyword {
				if !matched[p.Name] {
					result = append(result, p)
					matched[p.Name] = true
				}
			}
		} else {
			for i := range e.cfg.Providers {
				if e.cfg.Providers[i].Name == target {
					result = append(result, &e.cfg.Providers[i])
					matched[target] = true
					break
				}
			}
		}
	}

	for i := range e.cfg.Providers {
		if p := &e.cfg.Providers[i]; !matched[p.Name] {
			result = append(result, p)
			matched[p.Name] = true
		}
	}

	return result
}

// filterByKeyword resolves a routing keyword to its provider set: "Max"
// (highest priority only), "Flash" (skip the highest group), "Medium" (all),
// or a "P{n}"/"P{n}up"/"P{n}down" priority band. ok is false when name is not
// a keyword. A valid keyword with no matching providers yields an empty set.
func (e *Engine) filterByKeyword(name string) ([]*config.Provider, bool) {
	switch name {
	case "Max":
		return e.filterProviders(func(p *config.Provider) bool {
			return p.Priority == e.minPriority()
		}), true
	case "Flash":
		return e.filterProviders(func(p *config.Provider) bool {
			return p.Priority > e.minPriority()
		}), true
	case "Medium":
		return e.allProviders(), true
	}
	if pri, mode, ok := config.ParsePriorityKeyword(name); ok {
		minP := e.minPriority()
		return e.filterProviders(func(p *config.Provider) bool {
			switch mode {
			case "only":
				return p.Priority == pri
			case "up":
				return p.Priority >= minP && p.Priority <= pri
			case "down":
				return p.Priority >= pri
			}
			return false
		}), true
	}
	return nil, false
}

func (e *Engine) allProviders() []*config.Provider {
	result := make([]*config.Provider, len(e.cfg.Providers))
	for i := range e.cfg.Providers {
		result[i] = &e.cfg.Providers[i]
	}
	return result
}

func (e *Engine) minPriority() int {
	if len(e.cfg.Providers) == 0 {
		return 0
	}
	return e.cfg.Providers[0].Priority
}

func (e *Engine) filterProviders(fn func(*config.Provider) bool) []*config.Provider {
	var result []*config.Provider
	for i := range e.cfg.Providers {
		if fn(&e.cfg.Providers[i]) {
			result = append(result, &e.cfg.Providers[i])
		}
	}
	return result
}

func groupByPriority(providers []*config.Provider) [][]*config.Provider {
	if len(providers) == 0 {
		return nil
	}

	var groups [][]*config.Provider
	current := providers[0].Priority
	start := 0

	for i := 1; i <= len(providers); i++ {
		if i == len(providers) || providers[i].Priority != current {
			group := make([]*config.Provider, i-start)
			copy(group, providers[start:i])
			groups = append(groups, group)
			if i < len(providers) {
				current = providers[i].Priority
				start = i
			}
		}
	}

	return groups
}

func setModelInBody(body []byte, modelID string) []byte {
	if !gjson.ValidBytes(body) {
		return body
	}
	modified, err := sjson.SetBytes(body, "model", modelID)
	if err != nil {
		return body
	}
	return modified
}

// prepareProviderRequest applies provider-specific compatibility adjustments
// after any request-format conversion and model alias replacement.
// The effort values are empty when unchanged. An empty upstream effort with a
// nonempty original effort means the field was removed.
func prepareProviderRequest(body []byte, provider *config.Provider, effortOnNone string) (prepared []byte, originalEffort, upstreamEffort string) {
	body = setModelInBody(body, provider.ModelID)
	if provider.Format == "openai" {
		return normalizeProviderReasoning(body, provider, effortOnNone)
	}
	if provider.Format == "anthropic" {
		return normalizeAnthropicReasoning(body, effortOnNone)
	}
	return body, "", ""
}

func isSensenovaProvider(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && strings.EqualFold(u.Hostname(), "token.sensenova.cn")
}

// Apply the configured none policy first, then preserve the built-in SenseNova
// compatibility behavior for requests with other effort values.
func normalizeProviderReasoning(body []byte, provider *config.Provider, effortOnNone string) (prepared []byte, originalEffort, upstreamEffort string) {
	field := gjson.GetBytes(body, "reasoning_effort")
	if field.Type != gjson.String {
		return body, "", ""
	}
	effort := field.Str
	canonicalEffort := strings.ToLower(strings.TrimSpace(effort))
	if canonicalEffort == "" {
		return body, "", ""
	}
	sensenova := isSensenovaProvider(provider.BaseURL)
	normalizedEffort := effort
	if canonicalEffort == "none" {
		normalizedEffort = effortOnNone
		if normalizedEffort == "" {
			body, _ = sjson.DeleteBytes(body, "reasoning_effort")
		} else {
			body, _ = sjson.SetBytes(body, "reasoning_effort", normalizedEffort)
		}
	} else if sensenova {
		if strings.HasPrefix(provider.ModelID, "glm-5.3") {
			switch canonicalEffort {
			case "low", "high", "max":
				normalizedEffort = canonicalEffort
			case "minimal", "medium":
				normalizedEffort = "low"
			default:
				normalizedEffort = "max"
			}
			body, _ = sjson.SetBytes(body, "reasoning_effort", normalizedEffort)
		}
	} else {
		return body, "", ""
	}
	if sensenova && normalizedEffort != "" {
		body, _ = sjson.SetBytes(body, "reasoning", true)
	}

	if normalizedEffort != effort {
		return body, effort, normalizedEffort
	}
	return body, "", ""
}

// normalizeDeveloperRole rewrites the OpenAI "developer" role to "system" in the
// messages array. OpenAI defines developer as the successor of system, but no
// other vendor is obliged to accept it: Sensenova's glm-5.2 endpoint answers such
// a request with 400 invalid_parameter_error, and because the router degrades
// across every account of a group, one unsupported role fails the whole request
// even when sibling models (deepseek-flash, kimi-k3) tolerate it.
//
// Only the role string is touched; message count, order, content, tool_calls and
// tool_call_id are preserved. The rewrite is idempotent and never fails a request:
// an unparsable body, a missing messages array, or a marshal error leaves the
// original bytes in place.
func normalizeDeveloperRole(body []byte) []byte {
	// A Unicode escape can spell part of the role without the literal name.
	if middleware.UseRequestFastPath(int64(len(body))) &&
		!bytes.Contains(body, []byte("developer")) && !bytes.Contains(body, []byte(`\u`)) {
		return body
	}
	if !gjson.ValidBytes(body) {
		return body
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body
	}
	messages.ForEach(func(index, message gjson.Result) bool {
		if role := message.Get("role"); role.Type == gjson.String && role.Str == "developer" {
			if changed, err := sjson.SetBytes(body, fmt.Sprintf("messages.%d.role", index.Int()), "system"); err == nil {
				body = changed
			}
		}
		return true
	})
	return body
}

func extractModel(body []byte) string {
	if !gjson.ValidBytes(body) {
		return ""
	}
	model := gjson.GetBytes(body, "model")
	if model.Type == gjson.String {
		return model.Str
	}
	return ""
}

func applyModelDefaults(body []byte, modelName string, rules []config.ModelRule) ([]byte, int) {
	var rule *config.ModelRule
	for i := range rules {
		if rules[i].Model == modelName {
			rule = &rules[i]
			break
		}
	}
	if rule == nil || len(rule.Defaults) == 0 {
		return body, 0
	}

	var data map[string]json.RawMessage
	if err := json.Unmarshal(body, &data); err != nil {
		return body, 0
	}

	changed := false
	modelTimeout := 0
	for k, v := range rule.Defaults {
		if k == "timeout" {
			if existing, ok := data[k]; ok {
				var number json.Number
				_ = json.Unmarshal(existing, &number)
				if n, valid := configNumberAsInt(number); valid && n > 0 {
					modelTimeout = n
				}
			} else if n, ok := configNumberAsInt(v); ok && n > 0 {
				modelTimeout = n
			}
			continue
		}
		if _, exists := data[k]; !exists {
			data[k], _ = json.Marshal(v)
			changed = true
		}
	}

	if !changed {
		return body, modelTimeout
	}

	modified, err := json.Marshal(data)
	if err != nil {
		return body, modelTimeout
	}
	return modified, modelTimeout
}

func configNumberAsInt(value interface{}) (int, bool) {
	switch n := value.(type) {
	case json.Number:
		v, err := n.Int64()
		return int(v), err == nil && int64(int(v)) == v
	case int:
		return n, true
	case int64:
		return int(n), int64(int(n)) == n
	case uint64:
		return int(n), uint64(int(n)) == n
	case float64:
		return int(n), float64(int(n)) == n
	case float32:
		return int(n), float32(int(n)) == n
	default:
		return 0, false
	}
}

func effectiveTimeout(providerTimeout, modelTimeout int) int {
	if modelTimeout > 0 {
		return modelTimeout
	}
	return providerTimeout
}

// dataURLPattern matches data: URLs carrying base64 payloads (images attached
// by clients). Logged bodies keep a short prefix so the attachment is still
// visible in traces without inflating the log file by megabytes per request.
var dataURLPattern = regexp.MustCompile(`data:image/[a-zA-Z0-9.+-]+;base64,[A-Za-z0-9+/=]+`)

func truncateDataURLs(s string) string {
	return dataURLPattern.ReplaceAllStringFunc(s, func(m string) string {
		const keep = 64
		if len(m) <= keep+32 {
			return m
		}
		return fmt.Sprintf("%s...[base64 truncated, total %d KB]", m[:keep], len(m)/1024)
	})
}

// buildRequestBodyLog renders the request body for logging according to level:
//
//	"off"     → "" (no content)
//	"snippet" → first message's content, truncated to 80 chars
//	"full"    → the entire request body, pretty-printed (model/messages/role/stream/tools/...)
//	            with base64 image data URLs truncated
func buildRequestBodyLog(body []byte, level string) string {
	switch level {
	case "off":
		return ""
	case "full":
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, body, "", "  "); err != nil {
			return truncateDataURLs(string(body)) // fall back to raw if not valid JSON
		}
		return truncateDataURLs(pretty.String())
	default: // "snippet"
		return extractBodySnippet(body)
	}
}

func hasStream(body []byte) bool {
	return gjson.GetBytes(body, "stream").Type == gjson.True
}

func extractBodySnippet(body []byte) string {
	first := gjson.GetBytes(body, "messages.0")
	if !first.IsObject() {
		return ""
	}
	role := first.Get("role").String()
	content := first.Get("content")

	// Handle string content
	if content.Type == gjson.String {
		text := content.Str
		if len(text) > 80 {
			text = text[:80] + "..."
		}
		return fmt.Sprintf("%s: %s", role, text)
	}

	// Handle array content (multimodal — images, tools, etc.)
	if content.IsArray() && content.Get("#").Int() > 0 {
		var snippet strings.Builder
		content.ForEach(func(_, block gjson.Result) bool {
			if !block.IsObject() {
				return true
			}
			part := ""
			switch block.Get("type").String() {
			case "text":
				part = block.Get("text").String()
			case "image_url", "image":
				part = "[image]"
			case "tool_use":
				part = "[tool_use]"
			case "tool_result":
				part = "[tool_result]"
			default:
				part = "[" + block.Get("type").String() + "]"
			}
			if part == "" {
				return true
			}
			if snippet.Len() > 0 {
				snippet.WriteByte(' ')
			}
			if len(part) > 81-snippet.Len() {
				part = part[:81-snippet.Len()]
			}
			snippet.WriteString(part)
			return snippet.Len() <= 80
		})
		text := snippet.String()
		if len(text) > 80 {
			text = text[:80] + "..."
		}
		return fmt.Sprintf("%s: %s", role, text)
	}

	return fmt.Sprintf("%s: [non-text content]", role)
}

func modeFilter(modelName string) string {
	switch modelName {
	case "Max":
		return "highest priority only"
	case "Flash":
		return "skip highest priority group"
	case "Medium":
		return "all priorities"
	}
	if pri, mode, ok := config.ParsePriorityKeyword(modelName); ok {
		switch mode {
		case "only":
			return fmt.Sprintf("P%d only", pri)
		case "up":
			return fmt.Sprintf("P1..P%d", pri)
		case "down":
			return fmt.Sprintf("P%d..max", pri)
		}
	}
	return "model match"
}

// ─────────────────────────────────────────────────────────────
//  Circuit breaker persistence
// ─────────────────────────────────────────────────────────────

// cbStateJSON is the on-disk format for circuit breaker state.
type cbStateJSON struct {
	FailureCount  map[int]int    `json:"failure_count"`
	SkipRemaining map[int]int    `json:"skip_remaining"`
	CircuitsOpen  map[int]string `json:"circuits_open"` // priority → RFC3339 timestamp
}

// errorDetail extracts an HTTP status code and message from a forwarding error.
// Non-API errors (network/timeout) return statusCode=0 with the error string.
func errorDetail(err error) (int, string) {
	if err == nil {
		return 0, ""
	}
	if apiErr, ok := err.(*adapter.APIError); ok {
		return apiErr.StatusCode, apiErr.Message
	}
	return 0, err.Error()
}

func statsIdentity(p config.Provider) stats.ProviderIdentity {
	return stats.ProviderIdentity{Name: p.Name, ModelID: p.ModelID, Priority: p.Priority}
}

func (e *Engine) reconcileProviderStats(cfg *config.Config) {
	if e.stats == nil {
		return
	}
	ids := make([]stats.ProviderIdentity, 0, len(cfg.Providers))
	for _, p := range cfg.Providers {
		ids = append(ids, statsIdentity(p))
	}
	e.stats.ReconcileProviders(ids)
}

// ConfiguredProviders returns dashboard metadata from the running config.
func (e *Engine) ConfiguredProviders() []stats.ConfiguredProvider {
	e.reloadMu.RLock()
	defer e.reloadMu.RUnlock()
	providers := make([]stats.ConfiguredProvider, 0, len(e.cfg.Providers))
	for _, p := range e.cfg.Providers {
		providers = append(providers, stats.ConfiguredProvider{ProviderIdentity: statsIdentity(p), Format: p.Format})
	}
	return providers
}

// CBSnapshot returns a read-only view of every configured priority's circuit-breaker state.
func (e *Engine) CBSnapshot() []stats.CBState {
	e.reloadMu.RLock()
	cooldownSec := e.cfg.Global.CBCooldown
	seen := make(map[int]struct{})
	for _, provider := range e.cfg.Providers {
		if provider.Priority > 0 {
			seen[provider.Priority] = struct{}{}
		}
	}
	e.reloadMu.RUnlock()
	cooldown := time.Duration(cooldownSec) * time.Second

	e.cbMu.Lock()
	defer e.cbMu.Unlock()

	// Current YAML is authoritative. Persisted maps can still contain removed
	// priorities; they must not create phantom groups in the dashboard.
	out := make([]stats.CBState, 0, len(seen))
	for p := range seen {
		openSince := e.circuitOpenSince[p]
		open := openSince != nil && *openSince != (time.Time{})
		rem := 0
		if open {
			elapsed := time.Since(*openSince)
			if left := cooldown - elapsed; left > 0 {
				rem = int(left.Round(time.Second).Seconds())
			}
		}
		out = append(out, stats.CBState{
			Priority:       p,
			Open:           open,
			Failures:       e.failureCount[p],
			CooldownSec:    cooldownSec,
			CooldownRemSec: rem,
			SkipRemaining:  e.skipRemaining[p],
		})
	}
	// Sort by priority ascending for stable UI ordering.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].Priority > out[j].Priority; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

func (e *Engine) cbStatePath() string {
	dir := filepath.Dir(e.configPath)
	return filepath.Join(dir, ".cb_state.json")
}

func (e *Engine) saveCBState() {
	if e.configPath == "" {
		return
	}
	e.fileMu.Lock()
	defer e.fileMu.Unlock()
	e.cbMu.Lock()
	state := e.captureCBState()
	e.cbMu.Unlock()

	// Write outside the CB lock to minimize hold time.
	// Use temp file + rename for atomic write (prevents concurrent write corruption).
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return
	}
	path := e.cbStatePath()
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return
	}
	os.Rename(tmpPath, path)
}

// captureCBState must be called with e.cbMu held.
func (e *Engine) captureCBState() cbStateJSON {
	fc := make(map[int]int, len(e.failureCount))
	for k, v := range e.failureCount {
		fc[k] = v
	}
	sr := make(map[int]int, len(e.skipRemaining))
	for k, v := range e.skipRemaining {
		sr[k] = v
	}
	co := make(map[int]string)
	for k, v := range e.circuitOpenSince {
		if v != nil {
			co[k] = v.Format(time.RFC3339)
		}
	}
	return cbStateJSON{
		FailureCount:  fc,
		SkipRemaining: sr,
		CircuitsOpen:  co,
	}
}

func (e *Engine) loadCBState() {
	if e.configPath == "" {
		return
	}
	data, err := os.ReadFile(e.cbStatePath())
	if err != nil {
		return // no state file yet
	}

	var state cbStateJSON
	if err := json.Unmarshal(data, &state); err != nil {
		return
	}

	e.cbMu.Lock()
	defer e.cbMu.Unlock()

	for k, v := range state.FailureCount {
		if v > 0 {
			e.failureCount[k] = v
		}
	}
	for k, v := range state.SkipRemaining {
		e.skipRemaining[k] = v
	}
	for k, v := range state.CircuitsOpen {
		t, err := time.Parse(time.RFC3339, v)
		if err == nil {
			e.circuitOpenSince[k] = &t
		}
	}
}
