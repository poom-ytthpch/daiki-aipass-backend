package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/poom-ytthpch/daiki-ai-passport-backend/internal/store"
)

type modelRecoveryMeta struct {
	Attempts                   int    `json:"attempts"`
	ContextTrimmed             bool   `json:"contextTrimmed"`
	OriginalInputTokens        int    `json:"originalInputTokens"`
	FinalInputTokens           int    `json:"finalInputTokens"`
	ObservedRateLimit          int    `json:"observedRateLimit,omitempty"`
	ObservedRequested          int    `json:"observedRequested,omitempty"`
	ObservedRateKind           string `json:"observedRateKind,omitempty"`
	ObservedHTTPStatus         int    `json:"observedHttpStatus,omitempty"`
	FailureKind                string `json:"failureKind,omitempty"`
	CircuitBypass              bool   `json:"circuitBypass,omitempty"`
	CircuitModel               string `json:"circuitModel,omitempty"`
	FallbackFrom               string `json:"fallbackFrom,omitempty"`
	PreflightFallback          bool   `json:"preflightFallback,omitempty"`
	PredictedInputTokens       int    `json:"predictedInputTokens,omitempty"`
	FallbackTo                 string `json:"fallbackTo,omitempty"`
	OutputCapped               bool   `json:"outputCapped,omitempty"`
	OriginalOutputTokens       int    `json:"originalOutputTokens,omitempty"`
	FinalOutputTokens          int    `json:"finalOutputTokens,omitempty"`
	FinalModel                 string `json:"finalModel"`
	RuntimeProfile             string `json:"runtimeProfile,omitempty"`
	AppliedOverheadTokens      int    `json:"appliedOverheadTokens,omitempty"`
	AdmissionWaitMS            int64  `json:"admissionWaitMs,omitempty"`
	AdmissionSpillover         bool   `json:"admissionSpillover,omitempty"`
	AdmissionTokens            int    `json:"admissionTokens,omitempty"`
	DailyAdmissionSpillover    bool   `json:"dailyAdmissionSpillover,omitempty"`
	DailyRequestLimit          int    `json:"dailyRequestLimit,omitempty"`
	DailyRequestCapacity       int    `json:"dailyRequestCapacity,omitempty"`
	DailyRequestsUsed          int    `json:"dailyRequestsUsed,omitempty"`
	RequestedReasoningEffort   string `json:"requestedReasoningEffort,omitempty"`
	EffectiveReasoningEffort   string `json:"effectiveReasoningEffort,omitempty"`
	NativeReasoning            bool   `json:"nativeReasoning"`
	ReasoningModel             string `json:"reasoningModel,omitempty"`
	ProviderCompatibilityRetry bool   `json:"providerCompatibilityRetry,omitempty"`
	PoolRoute                  string `json:"poolRoute,omitempty"`
	PoolInitialModel           string `json:"poolInitialModel,omitempty"`
	PoolCandidateCount         int    `json:"poolCandidateCount,omitempty"`
}

type rateLimitObservation struct {
	Kind      string
	Limit     int
	Requested int
}

var providerLimitPattern = regexp.MustCompile(`(?i)limit\s+([0-9][0-9,]*)\s*,\s*requested\s+([0-9][0-9,]*)`)
var providerSimpleLimitPattern = regexp.MustCompile(`(?i)\blimit\s*:\s*([0-9][0-9,]*)`)
var providerRetryInPattern = regexp.MustCompile(`(?i)(?:retry|try again)\s+in\s+([0-9]+(?:\.[0-9]+)?)s`)
var providerRetryDelayPattern = regexp.MustCompile(`(?i)"retryDelay"\s*:\s*"([0-9]+(?:\.[0-9]+)?s)"`)
var providerHTTPStatusPattern = regexp.MustCompile(`(?i)\bHTTP\s+([1-5][0-9]{2})\b`)
var providerJSONCodePattern = regexp.MustCompile(`(?i)"code"\s*:\s*"?([1-5][0-9]{2})"?`)

func recoverableProviderStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound || status == http.StatusRequestTimeout || status == http.StatusRequestEntityTooLarge || status == http.StatusTooManyRequests || status >= 500
}

func providerFailureStatus(raw []byte) int {
	text := string(raw)
	for _, re := range []*regexp.Regexp{providerHTTPStatusPattern, providerJSONCodePattern} {
		if m := re.FindStringSubmatch(text); len(m) == 2 {
			status, _ := strconv.Atoi(m[1])
			if recoverableProviderStatus(status) {
				return status
			}
		}
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "authenticationerror") || strings.Contains(lower, "authentication error") || strings.Contains(lower, "user not found") {
		return http.StatusUnauthorized
	}
	if strings.Contains(lower, "ratelimiterror") || strings.Contains(lower, "rate limit") {
		return http.StatusTooManyRequests
	}
	// Hermes can surface provider/tool incompatibilities inside an HTTP 200
	// completion with finish_reason=error. Treat the deterministic no-tools
	// conflict as an upstream failure so the normal model recovery path can
	// retry/fallback and, if Hermes still cannot complete, fall back to direct
	// LiteLLM instead of returning an agent error as a successful assistant turn.
	if (strings.Contains(lower, `"finish_reason": "error"`) || strings.Contains(lower, `"finish_reason":"error"`) || strings.Contains(lower, `"failed": true`) || strings.Contains(lower, `"failed":true`)) &&
		strings.Contains(lower, "tool choice is none") && strings.Contains(lower, "called a tool") {
		return http.StatusBadGateway
	}
	return 0
}

func applyTextOnlyProviderCompatibility(body []byte) []byte {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return body
	}
	delete(payload, "tools")
	delete(payload, "tool_choice")
	delete(payload, "parallel_tool_calls")
	messages, ok := payload["messages"].([]any)
	if !ok {
		return body
	}
	const instruction = "PROVIDER COMPATIBILITY: Return the answer as normal text only. Do not call, invoke, request, or emit any tool or function. Do not use provider-native browser_search, code_interpreter, or hidden tool calls. Use only the evidence already supplied in this conversation."
	for _, raw := range messages {
		msg, _ := raw.(map[string]any)
		content, _ := msg["content"].(string)
		if strings.Contains(content, "PROVIDER COMPATIBILITY: Return the answer as normal text only") {
			return body
		}
	}
	payload["messages"] = append([]any{map[string]any{"role": "system", "content": instruction}}, messages...)
	out, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return out
}

func failureKindForStatus(status int) string {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "provider_auth"
	case http.StatusNotFound:
		return "provider_model"
	case http.StatusRequestTimeout:
		return "provider_timeout"
	case http.StatusRequestEntityTooLarge:
		return "provider_payload_too_large"
	case http.StatusTooManyRequests:
		return "provider_rate_limit"
	default:
		if status >= 500 {
			return "provider_upstream"
		}
	}
	return "provider_error"
}

func parsePositiveInt(s string) int {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	v, _ := strconv.Atoi(s)
	if v < 0 {
		return 0
	}
	return v
}

func parseRateLimitObservation(status int, body []byte) rateLimitObservation {
	if status != http.StatusTooManyRequests {
		return rateLimitObservation{}
	}
	text := strings.ToLower(string(body))
	obs := rateLimitObservation{}
	switch {
	case strings.Contains(text, "input tokens per minute") || strings.Contains(text, "itpm"):
		obs.Kind = "itpm"
	case strings.Contains(text, "output tokens per minute") || strings.Contains(text, "otpm"):
		obs.Kind = "otpm"
	case strings.Contains(text, "tokens per minute") || strings.Contains(text, "tpm"):
		obs.Kind = "tpm"
	case strings.Contains(text, "requests per day") || strings.Contains(text, "requestsperday") || strings.Contains(text, "rpd"):
		obs.Kind = "rpd"
	case strings.Contains(text, "requests per minute") || strings.Contains(text, "rpm"):
		obs.Kind = "rpm"
	default:
		obs.Kind = "rate_limit"
	}
	if m := providerLimitPattern.FindStringSubmatch(string(body)); len(m) == 3 {
		obs.Limit, obs.Requested = parsePositiveInt(m[1]), parsePositiveInt(m[2])
	} else if m := providerSimpleLimitPattern.FindStringSubmatch(string(body)); len(m) == 2 {
		obs.Limit = parsePositiveInt(m[1])
	}
	return obs
}

func providerRetryAfter(body []byte) time.Duration {
	raw := string(body)
	if m := providerRetryInPattern.FindStringSubmatch(raw); len(m) == 2 {
		if seconds, err := strconv.ParseFloat(m[1], 64); err == nil && seconds > 0 {
			return time.Duration(seconds * float64(time.Second))
		}
	}
	if m := providerRetryDelayPattern.FindStringSubmatch(raw); len(m) == 2 {
		if d, err := time.ParseDuration(m[1]); err == nil && d > 0 {
			return d
		}
	}
	return 0
}

func estimateMessageTokens(v any) int {
	switch x := v.(type) {
	case string:
		return max(1, (len([]byte(x))+3)/4)
	case []any:
		n := 0
		for _, item := range x {
			n += estimateMessageTokens(item)
		}
		return n
	case map[string]any:
		typ, _ := x["type"].(string)
		if typ == "image_url" || typ == "input_image" || typ == "image" {
			return 512
		}
		n := 0
		for k, item := range x {
			if k == "image_url" || k == "url" {
				continue
			}
			n += estimateMessageTokens(item)
		}
		return n
	default:
		return 0
	}
}

func estimateChatInputTokens(body []byte) int {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return max(1, len(body)/4)
	}
	messages, _ := payload["messages"].([]any)
	total := 64
	for _, raw := range messages {
		total += 8 + estimateMessageTokens(raw)
	}
	return max(1, total)
}

func compactText(v string, budgetTokens int) string {
	if budgetTokens <= 0 {
		return ""
	}
	maxBytes := budgetTokens * 4
	if len(v) <= maxBytes {
		return v
	}
	if maxBytes < 160 {
		return v[len(v)-maxBytes:]
	}
	head := maxBytes * 3 / 5
	tail := maxBytes - head - len("\n…[context compacted]…\n")
	if tail < 32 {
		tail = 32
	}
	return v[:head] + "\n…[context compacted]…\n" + v[len(v)-tail:]
}

func compactMessage(raw any, budgetTokens int) any {
	m, ok := raw.(map[string]any)
	if !ok {
		return raw
	}
	copyMap := make(map[string]any, len(m))
	for k, v := range m {
		copyMap[k] = v
	}
	switch c := copyMap["content"].(type) {
	case string:
		copyMap["content"] = compactText(c, budgetTokens)
	case []any:
		remaining := budgetTokens
		out := make([]any, 0, len(c))
		for _, part := range c {
			pm, _ := part.(map[string]any)
			if pm != nil {
				typ, _ := pm["type"].(string)
				if typ == "image_url" || typ == "input_image" || typ == "image" {
					out = append(out, part)
					remaining -= 512
					continue
				}
				if text, ok := pm["text"].(string); ok {
					cp := make(map[string]any, len(pm))
					for k, v := range pm {
						cp[k] = v
					}
					cp["text"] = compactText(text, max(0, remaining))
					remaining -= estimateMessageTokens(cp["text"])
					out = append(out, cp)
					continue
				}
			}
			out = append(out, part)
			remaining -= estimateMessageTokens(part)
		}
		copyMap["content"] = out
	}
	return copyMap
}

func trimChatContext(body []byte, target int) ([]byte, int, int, error) {
	if target <= 0 {
		return body, estimateChatInputTokens(body), estimateChatInputTokens(body), nil
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, 0, 0, err
	}
	messages, ok := payload["messages"].([]any)
	if !ok || len(messages) == 0 {
		return body, estimateChatInputTokens(body), estimateChatInputTokens(body), nil
	}
	original := estimateChatInputTokens(body)
	if original <= target {
		return body, original, original, nil
	}
	budget := max(256, target-96)
	selected := make([]any, 0, len(messages))
	used := 0
	for i := len(messages) - 1; i >= 0; i-- {
		cost := 8 + estimateMessageTokens(messages[i])
		if len(selected) == 0 || used+cost <= budget {
			selected = append(selected, messages[i])
			used += cost
			continue
		}
		// Preserve a leading system/developer instruction if it fits after compaction.
		if i == 0 {
			if m, ok := messages[i].(map[string]any); ok {
				role, _ := m["role"].(string)
				if role == "system" || role == "developer" {
					selected = append(selected, compactMessage(messages[i], max(64, budget-used)))
					used = budget
				}
			}
		}
	}
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	payload["messages"] = selected
	out, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, 0, err
	}
	final := estimateChatInputTokens(out)
	if final > target && len(selected) > 0 {
		// The newest turn itself is larger than the target. Compact it rather than failing repeatedly.
		last := len(selected) - 1
		selected[last] = compactMessage(selected[last], max(128, target-192))
		payload["messages"] = selected
		out, err = json.Marshal(payload)
		if err != nil {
			return nil, 0, 0, err
		}
		final = estimateChatInputTokens(out)
	}
	return out, original, final, nil
}

func runtimeOutputCap(m store.ProviderModel) int {
	cap := m.MaxOutputTokens
	if m.OTPMLimit > 0 {
		// Never submit a single completion budget that already exceeds the
		// provider output-tokens-per-minute ceiling. Keep a little headroom for
		// provider-side accounting and concurrent short completions.
		safeOTPM := max(1, int(float64(m.OTPMLimit)*0.90))
		if cap <= 0 || safeOTPM < cap {
			cap = safeOTPM
		}
	}
	return cap
}

func requestCompletionLimit(body []byte) int {
	var p struct {
		MaxTokens           int `json:"max_tokens"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	}
	if json.Unmarshal(body, &p) != nil {
		return 0
	}
	if p.MaxCompletionTokens > 0 {
		return p.MaxCompletionTokens
	}
	return max(0, p.MaxTokens)
}

func applyModelOutputCap(body []byte, maxOutput int) []byte {
	if maxOutput <= 0 {
		return body
	}
	var p map[string]any
	if json.Unmarshal(body, &p) != nil {
		return body
	}
	cur := maxOutput
	for _, key := range []string{"max_completion_tokens", "max_tokens"} {
		if v, ok := p[key].(float64); ok && int(v) > 0 && int(v) < cur {
			cur = int(v)
		}
		delete(p, "max_tokens")
	}
	p["max_completion_tokens"] = cur
	out, err := json.Marshal(p)
	if err != nil {
		return body
	}
	return out
}

func setRequestModel(body []byte, model string) []byte {
	if strings.TrimSpace(model) == "" {
		return body
	}
	var p map[string]any
	if json.Unmarshal(body, &p) != nil {
		return body
	}
	p["model"] = model
	out, err := json.Marshal(p)
	if err != nil {
		return body
	}
	return out
}

func runtimeContextTarget(m store.ProviderModel, observed int, factor float64) int {
	candidates := []int{}
	if m.ContextTargetTokens > 0 {
		candidates = append(candidates, m.ContextTargetTokens)
	}
	if m.MaxInputTokens > 0 {
		candidates = append(candidates, m.MaxInputTokens)
	}
	if m.ITPMLimit > 0 {
		candidates = append(candidates, int(float64(m.ITPMLimit)*0.78))
	}
	if observed > 0 {
		candidates = append(candidates, int(float64(observed)*0.78))
	}
	if len(candidates) == 0 {
		return 0
	}
	target := candidates[0]
	for _, v := range candidates[1:] {
		if v > 0 && v < target {
			target = v
		}
	}
	if factor > 0 && factor < 1 {
		target = int(float64(target) * factor)
	}
	return max(256, target)
}

func defaultRuntimeModel(name string) store.ProviderModel {
	return store.ProviderModel{LiteLLMModelName: name, TimeoutSeconds: 300, StreamTimeoutSeconds: 300, MaxRetries: 2, ProviderMaxRetries: 0, RetryBackoffMS: 500, ContextStrategy: "adaptive"}
}

func (a *app) runtimeModel(ctx context.Context, name string) store.ProviderModel {
	if a.store == nil || strings.TrimSpace(name) == "" {
		return defaultRuntimeModel(name)
	}
	m, err := a.store.ProviderModelByLiteLLMName(ctx, name)
	if err != nil {
		return defaultRuntimeModel(name)
	}
	if m.TimeoutSeconds <= 0 {
		m.TimeoutSeconds = 300
	}
	if m.StreamTimeoutSeconds <= 0 {
		m.StreamTimeoutSeconds = m.TimeoutSeconds
	}
	if m.ContextStrategy == "" {
		m.ContextStrategy = "adaptive"
	}
	return m
}

type replayReadCloser struct {
	io.Reader
	closer io.Closer
}

func (r *replayReadCloser) Close() error {
	if r.closer != nil {
		return r.closer.Close()
	}
	return nil
}

func sseEventHasVisibleContent(raw []byte) bool {
	var event map[string]any
	if json.Unmarshal(raw, &event) != nil {
		return false
	}
	choices, _ := event["choices"].([]any)
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if text, _ := delta["content"].(string); strings.TrimSpace(text) != "" {
			return true
		}
		message, _ := choice["message"].(map[string]any)
		if text, _ := message["content"].(string); strings.TrimSpace(text) != "" {
			return true
		}
	}
	return false
}

// inspectHermesSoftFailure keeps the upstream response private until Hermes has
// produced a real assistant token. Hermes may answer HTTP 200 and only later emit
// an SSE `finish_reason:error` carrying the provider's 429. If that happens before
// visible content, Daiki can still recover without leaking the failed attempt to
// the browser.
func inspectHermesSoftFailure(resp *http.Response) ([]byte, int, error) {
	if resp == nil || resp.Body == nil || resp.StatusCode != http.StatusOK {
		return nil, 0, nil
	}
	contentType := strings.ToLower(resp.Header.Get("content-type"))
	if strings.Contains(contentType, "text/event-stream") {
		original := resp.Body
		reader := bufio.NewReader(original)
		var captured bytes.Buffer
		for captured.Len() < 512<<10 {
			line, err := reader.ReadString('\n')
			captured.WriteString(line)
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				payload := bytes.TrimSpace([]byte(strings.TrimPrefix(trimmed, "data:")))
				if bytes.Equal(payload, []byte("[DONE]")) {
					resp.Body = &replayReadCloser{Reader: io.MultiReader(bytes.NewReader(captured.Bytes()), reader), closer: original}
					return nil, 0, nil
				}
				// Once a real token exists, the response is committed; replay everything
				// captured so the browser receives the role/keepalive/content events intact.
				if sseEventHasVisibleContent(payload) {
					resp.Body = &replayReadCloser{Reader: io.MultiReader(bytes.NewReader(captured.Bytes()), reader), closer: original}
					return nil, 0, nil
				}
				if status := providerFailureStatus(payload); status != 0 {
					_ = original.Close()
					return append([]byte(nil), payload...), status, nil
				}
			}
			if err != nil {
				if err == io.EOF {
					resp.Body = io.NopCloser(bytes.NewReader(captured.Bytes()))
					_ = original.Close()
					return nil, 0, nil
				}
				_ = original.Close()
				return nil, 0, err
			}
		}
		resp.Body = &replayReadCloser{Reader: io.MultiReader(bytes.NewReader(captured.Bytes()), reader), closer: original}
		return nil, 0, nil
	}
	if strings.Contains(contentType, "application/json") || resp.ContentLength >= 0 && resp.ContentLength <= 2<<20 {
		original := resp.Body
		raw, err := io.ReadAll(io.LimitReader(original, 2<<20))
		if err != nil {
			_ = original.Close()
			return nil, 0, err
		}
		if status := providerFailureStatus(raw); status != 0 {
			_ = original.Close()
			return raw, status, nil
		}
		resp.Body = &replayReadCloser{Reader: io.MultiReader(bytes.NewReader(raw), original), closer: original}
	}
	return nil, 0, nil
}

func runtimeAgentOverhead(m store.ProviderModel, profile string) int {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "research", "research-direct", "guest", "vision":
		if m.ResearchOverheadTokens > 0 {
			return m.ResearchOverheadTokens
		}
	}
	return m.AgentOverheadTokens
}
func runtimeTokenLimit(m store.ProviderModel) int {
	limit := m.TPMLimit
	if limit <= 0 || (m.ITPMLimit > 0 && m.ITPMLimit < limit) {
		limit = m.ITPMLimit
	}
	return limit
}

func requestCompletionReserve(body []byte, m store.ProviderModel) int {
	var payload struct {
		MaxTokens           int `json:"max_tokens"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	}
	_ = json.Unmarshal(body, &payload)
	out := payload.MaxCompletionTokens
	if out <= 0 {
		out = payload.MaxTokens
	}
	if out <= 0 {
		out = m.MaxOutputTokens
	}
	if out <= 0 {
		out = 256
	}
	// Admission protects throughput, not the user's quota. Reserving a bounded
	// completion tail tracks provider TPM closely without making a large configured
	// max_output_tokens stall every short chat turn for a full minute.
	return min(out, 256)
}

func modelAdmissionCost(body []byte, m store.ProviderModel, profile string) int {
	limit := runtimeTokenLimit(m)
	if limit <= 0 {
		return 0
	}
	cost := estimateChatInputTokens(body) + runtimeAgentOverhead(m, profile) + requestCompletionReserve(body, m)
	capacity := max(1, int(float64(limit)*0.85))
	if cost > capacity {
		cost = capacity
	}
	return max(1, cost)
}

func (a *app) tryModelAdmission(ctx context.Context, model string, body []byte, m store.ProviderModel, profile string) (bool, time.Duration, int, error) {
	if a.redis == nil {
		return true, 0, 0, nil
	}
	limit := runtimeTokenLimit(m)
	cost := modelAdmissionCost(body, m, profile)
	if limit <= 0 || cost <= 0 {
		return true, 0, 0, nil
	}
	// Keep 15% headroom for provider-side token accounting differences, title/
	// auxiliary calls and traffic that may not pass through this backend process.
	capacity := max(1, int(float64(limit)*0.85))
	refillPerMS := float64(limit) / 60000.0
	if refillPerMS <= 0 {
		return true, 0, cost, nil
	}
	key := "model:tpm:" + strings.TrimPrefix(modelCircuitKey(model), "model:circuit:")
	script := `local now=tonumber(ARGV[1]); local capacity=tonumber(ARGV[2]); local refill=tonumber(ARGV[3]); local cost=tonumber(ARGV[4]); local tokens=tonumber(redis.call('HGET',KEYS[1],'tokens')); local last=tonumber(redis.call('HGET',KEYS[1],'last')); if not tokens or not last then tokens=capacity; last=now end; tokens=math.min(capacity,tokens); if now>last then tokens=math.min(capacity,tokens+((now-last)*refill)); last=now end; if tokens>=cost then tokens=tokens-cost; redis.call('HSET',KEYS[1],'tokens',tokens,'last',last); redis.call('PEXPIRE',KEYS[1],120000); return 0 end; local need=cost-tokens; local wait=math.ceil(need/refill); redis.call('HSET',KEYS[1],'tokens',tokens,'last',last); redis.call('PEXPIRE',KEYS[1],120000); return wait`
	nowMS := time.Now().UnixMilli()
	waitMS, err := a.redis.Eval(ctx, script, []string{key}, nowMS, capacity, refillPerMS, cost).Int64()
	if err != nil {
		// Admission is an availability optimization. Redis queue/quota failures are
		// handled elsewhere; fail open rather than taking inference down here.
		return true, 0, cost, nil
	}
	if waitMS <= 0 {
		return true, 0, cost, nil
	}
	return false, time.Duration(waitMS) * time.Millisecond, cost, nil
}

func modelDailyAdmissionCapacity(limit int) int {
	if limit <= 0 {
		return 0
	}
	// Preserve 10% headroom for manual/admin tests, provider-side accounting,
	// and requests that may bypass this backend instance. A 20 RPD free tier
	// therefore admits at most 18 automatic requests per Pacific day.
	return max(1, int(float64(limit)*0.90))
}
func pacificAdmissionWindow(now time.Time) (string, time.Duration) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		loc = time.FixedZone("PacificFallback", -8*60*60)
	}
	local := now.In(loc)
	next := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc)
	ttl := next.Sub(local)
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return local.Format("2006-01-02"), ttl
}
func (a *app) tryModelDailyAdmission(ctx context.Context, model string, m store.ProviderModel) (bool, int, int, error) {
	limit := a.effectiveModelRPDLimit(ctx, model, m.RPDLimit)
	if a.redis == nil || limit <= 0 {
		return true, 0, 0, nil
	}
	capacity := modelDailyAdmissionCapacity(limit)
	day, ttl := pacificAdmissionWindow(time.Now())
	key := "model:rpd:" + strings.TrimPrefix(modelCircuitKey(model), "model:circuit:") + ":" + day
	// Check-and-increment is atomic so concurrent replicas cannot over-admit the
	// last request. A rejected request does not consume another local slot.
	script := `local current=tonumber(redis.call('GET',KEYS[1]) or '0'); local cap=tonumber(ARGV[1]); if current>=cap then return -current end; current=redis.call('INCR',KEYS[1]); if current==1 then redis.call('PEXPIRE',KEYS[1],ARGV[2]) end; return current`
	value, err := a.redis.Eval(ctx, script, []string{key}, capacity, ttl.Milliseconds()).Int64()
	if err != nil {
		// RPD admission is an availability optimization. Fail open on Redis errors;
		// provider 429 recovery remains the final safety net.
		return true, 0, capacity, nil
	}
	if value < 0 {
		return false, int(-value), capacity, nil
	}
	return true, int(value), capacity, nil
}
func (a *app) markModelDailyExhausted(ctx context.Context, model string, observedLimit int) {
	if a == nil || a.redis == nil || observedLimit <= 0 || strings.TrimSpace(model) == "" {
		return
	}
	capacity := modelDailyAdmissionCapacity(observedLimit)
	day, ttl := pacificAdmissionWindow(time.Now())
	key := "model:rpd:" + strings.TrimPrefix(modelCircuitKey(model), "model:circuit:") + ":" + day
	// Provider-observed RPD exhaustion is authoritative even when some of the
	// day's requests happened outside this backend. Seed the local counter to the
	// admission capacity so subsequent calls spill to fallback without another 429.
	_ = a.redis.Set(ctx, key, capacity, ttl).Err()
}
func dailyLimitResponse(model string, used, capacity int) *http.Response {
	raw, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message":  "Daiki provider daily admission limit reached; use configured fallback or retry after the Pacific daily reset",
			"type":     "daiki_daily_model_limit",
			"model":    model,
			"used":     used,
			"capacity": capacity,
		},
	})
	return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw)), ContentLength: int64(len(raw))}
}
func shouldSpillModelAdmission(primaryWait, fallbackWait time.Duration) bool {
	const spillThreshold = 2 * time.Second
	const meaningfulGain = 500 * time.Millisecond
	if primaryWait < spillThreshold {
		return false
	}
	return fallbackWait <= 0 || fallbackWait+meaningfulGain < primaryWait
}

func (a *app) waitForModelAdmission(ctx context.Context, model string, body []byte, m store.ProviderModel, profile string) (time.Duration, int, error) {
	started := time.Now()
	for {
		admitted, waitHint, cost, err := a.tryModelAdmission(ctx, model, body, m, profile)
		if err != nil {
			return time.Since(started), cost, err
		}
		if admitted {
			return time.Since(started), cost, nil
		}
		select {
		case <-ctx.Done():
			return time.Since(started), cost, ctx.Err()
		case <-time.After(min(waitHint, 15*time.Second)):
		}
	}
}

func runtimeSafeInputBudget(m store.ProviderModel, overhead int) int {
	limit := m.ITPMLimit
	if limit <= 0 || (m.TPMLimit > 0 && m.TPMLimit < limit) {
		limit = m.TPMLimit
	}
	if limit <= 0 {
		return 0
	}
	budget := int(float64(limit) * 0.90)
	if m.TPMLimit > 0 && m.MaxOutputTokens > 0 {
		reserve := min(m.MaxOutputTokens, max(128, int(float64(m.TPMLimit)*0.20)))
		budget -= reserve
	}
	messageBudget := budget - overhead
	if messageBudget <= 0 {
		return -1
	}
	return max(256, messageBudget)
}
func runtimeMessageTarget(m store.ProviderModel, observed int, factor float64, overhead int) int {
	target := runtimeContextTarget(m, observed, factor)
	limit := m.ITPMLimit
	if limit <= 0 || (m.TPMLimit > 0 && m.TPMLimit < limit) {
		limit = m.TPMLimit
	}
	if observed > 0 && (limit == 0 || observed < limit) {
		limit = observed
	}
	if limit > 0 {
		messageBudget := int(float64(limit)*0.90) - overhead
		if m.TPMLimit > 0 && m.MaxOutputTokens > 0 {
			messageBudget -= min(m.MaxOutputTokens, max(128, int(float64(m.TPMLimit)*0.20)))
		}
		if messageBudget <= 0 {
			return 0
		}
		if target == 0 || messageBudget < target {
			target = messageBudget
		}
	}
	if target <= 0 {
		return 0
	}
	return max(256, target)
}
func shouldPreflightFallback(m store.ProviderModel, body []byte, overhead int) bool {
	budget := runtimeSafeInputBudget(m, overhead)
	if strings.TrimSpace(m.FallbackModelName) == "" || !(m.ContextStrategy == "adaptive" || m.ContextStrategy == "fallback") {
		return false
	}
	if budget < 0 {
		return true
	}
	if budget == 0 {
		return false
	}
	predictedMessages := estimateChatInputTokens(body)
	return predictedMessages > budget
}

type inferenceRequestFactory func(body []byte) (*http.Request, error)

func modelCircuitKey(model string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(model)))
	return "model:circuit:" + hex.EncodeToString(sum[:12])
}

func modelCircuitTTL(status int, kind string) time.Duration {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return 10 * time.Minute
	case http.StatusTooManyRequests:
		return 60 * time.Second
	case http.StatusRequestTimeout:
		return 45 * time.Second
	}
	if status >= 500 {
		return 45 * time.Second
	}
	if kind == "hermes_transport" {
		return 45 * time.Second
	}
	return 30 * time.Second
}

func (a *app) modelCircuitOpen(ctx context.Context, model string) bool {
	if a == nil || a.redis == nil || strings.TrimSpace(model) == "" {
		return false
	}
	n, err := a.redis.Exists(ctx, modelCircuitKey(model)).Result()
	return err == nil && n > 0
}

func modelCircuitTTLForFailure(status int, kind string, body []byte) time.Duration {
	ttl := modelCircuitTTL(status, kind)
	if status != http.StatusTooManyRequests {
		return ttl
	}
	if retry := providerRetryAfter(body); retry > 0 {
		ttl = retry + 2*time.Second
		if ttl < 30*time.Second {
			ttl = 30 * time.Second
		}
		if ttl > 15*time.Minute {
			ttl = 15 * time.Minute
		}
	}
	return ttl
}

func (a *app) openModelCircuitForFailure(ctx context.Context, model string, status int, kind string, body []byte) {
	if a == nil || a.redis == nil || strings.TrimSpace(model) == "" {
		return
	}
	_ = a.redis.Set(ctx, modelCircuitKey(model), first(kind, failureKindForStatus(status)), modelCircuitTTLForFailure(status, kind, body)).Err()
}

func (a *app) openModelCircuit(ctx context.Context, model string, status int, kind string) {
	a.openModelCircuitForFailure(ctx, model, status, kind, nil)
}

func (a *app) clearModelCircuit(ctx context.Context, model string) {
	if a == nil || a.redis == nil || strings.TrimSpace(model) == "" {
		return
	}
	_ = a.redis.Del(ctx, modelCircuitKey(model)).Err()
}

func chatPayloadHasImage(body []byte) bool {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return bytes.Contains(body, []byte(`"image_url"`)) || bytes.Contains(body, []byte(`"input_image"`))
	}
	var walk func(any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case []any:
			for _, item := range x {
				if walk(item) {
					return true
				}
			}
		case map[string]any:
			if typ, _ := x["type"].(string); typ == "image_url" || typ == "input_image" || typ == "image" {
				return true
			}
			for key, item := range x {
				if key == "image_url" || key == "input_image" {
					return true
				}
				if walk(item) {
					return true
				}
			}
		}
		return false
	}
	return walk(payload["messages"])
}

func requestedReasoningEffort(body []byte) string {
	var payload struct {
		ModelOptions struct {
			Reasoning struct {
				Enabled *bool  `json:"enabled"`
				Effort  string `json:"effort"`
			} `json:"reasoning"`
		} `json:"model_options"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	effort := strings.ToLower(strings.TrimSpace(payload.ModelOptions.Reasoning.Effort))
	if payload.ModelOptions.Reasoning.Enabled != nil && !*payload.ModelOptions.Reasoning.Enabled {
		return "none"
	}
	return effort
}

func reasoningEffortForModel(model, requested string) (string, bool) {
	model = strings.ToLower(strings.TrimSpace(model))
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "off" {
		requested = "none"
	}
	if requested == "" {
		return "", false
	}
	if strings.Contains(model, "qwen3.8") {
		switch requested {
		case "none", "low", "medium", "high":
			return requested, true
		case "minimal":
			return "low", true
		case "xhigh", "max", "ultra":
			return "high", true
		default:
			return "", false
		}
	}
	if strings.Contains(model, "gemini-") || strings.Contains(model, "gemini/") {
		switch requested {
		case "none":
			return "", false
		case "minimal", "low":
			return "low", true
		case "medium":
			return "medium", true
		case "high", "xhigh", "max", "ultra":
			// Gemini 3.7/3.8 High repeatedly exceeded the 90s interactive budget in
			// the live Daiki reasoning benchmark. Preserve the stronger Daiki High
			// verification prompt while capping provider-native effort at Medium.
			return "medium", true
		default:
			return "", false
		}
	}
	if strings.Contains(model, "gpt-oss-20b") || strings.Contains(model, "gpt-oss-120b") {
		switch requested {
		case "none", "minimal":
			// Groq GPT-OSS does not accept `none`; preserve availability with the
			// weakest native reasoning level if a non-reasoning Qwen request falls back.
			return "low", true
		case "low", "medium", "high":
			return requested, true
		case "xhigh", "max", "ultra":
			return "high", true
		default:
			return "", false
		}
	}
	return "", false
}

func applyReasoningForModel(body []byte, model, requested string) ([]byte, string, bool, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, "", false, err
	}
	delete(payload, "reasoning_effort")
	delete(payload, "reasoning_format")
	delete(payload, "include_reasoning")
	options, _ := payload["model_options"].(map[string]any)
	if options == nil {
		options = map[string]any{}
	}
	effective, native := reasoningEffortForModel(model, requested)
	if native {
		options["reasoning"] = map[string]any{"enabled": effective != "none", "effort": effective}
	} else {
		delete(options, "reasoning")
	}
	if len(options) == 0 {
		delete(payload, "model_options")
	} else {
		payload["model_options"] = options
	}
	out, err := json.Marshal(payload)
	return out, effective, native, err
}

func profileRequiresProviderTools(profile string) bool {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "skills", "guest-skills", "agent", "guest-media", "vision":
		return true
	default:
		return false
	}
}

func providerToolCompatibilityFailure(body []byte) bool {
	text := strings.ToLower(string(body))
	return strings.Contains(text, "tool calling is not supported with this model") ||
		strings.Contains(text, "`tool calling` is not supported with this model") ||
		(strings.Contains(text, "tool call validation failed") && strings.Contains(text, "not in request.tools"))
}

func modelCanFallback(m store.ProviderModel, currentModel, strategy string) bool {
	return (strategy == "adaptive" || strategy == "fallback") && strings.TrimSpace(m.FallbackModelName) != "" && m.FallbackModelName != currentModel
}

func applyFallbackModel(ctx context.Context, a *app, body []byte, currentModel, profile string, m store.ProviderModel, meta *modelRecoveryMeta) ([]byte, string, store.ProviderModel, int, string) {
	if meta.FallbackFrom == "" {
		meta.FallbackFrom = currentModel
	}
	meta.FallbackTo = m.FallbackModelName
	currentModel = m.FallbackModelName
	body = setRequestModel(body, currentModel)
	m = a.runtimeModel(ctx, currentModel)
	m = a.preparePoolFallback(ctx, currentModel, m)
	overhead := runtimeAgentOverhead(m, profile)
	meta.AppliedOverheadTokens = overhead
	meta.FinalModel = currentModel
	body = applyModelOutputCap(body, runtimeOutputCap(m))
	strategy := m.ContextStrategy
	if strategy == "" {
		strategy = "adaptive"
	}
	return body, currentModel, m, overhead, strategy
}

func (a *app) doModelRequestWithRecovery(ctx context.Context, body []byte, model, profile string, makeReq inferenceRequestFactory) (*http.Response, []byte, string, modelRecoveryMeta, error) {
	m := a.runtimeModel(ctx, model)
	m = a.preparePoolFallback(ctx, model, m)
	overhead := runtimeAgentOverhead(m, profile)
	meta := modelRecoveryMeta{Attempts: 0, OriginalInputTokens: estimateChatInputTokens(body), FinalModel: model, RuntimeProfile: profile, AppliedOverheadTokens: overhead}
	if state := modelPoolState(ctx); state != nil {
		meta.PoolRoute = state.Route
		meta.PoolInitialModel = state.Initial.Model
		meta.PoolCandidateCount = state.Initial.CandidateCount
	}
	meta.PredictedInputTokens = meta.OriginalInputTokens + overhead
	currentModel := model
	// Image requests may fail over only inside the explicitly configured Vision pool.
	// Without a Vision pool, preserve the previous safety rule and never downgrade
	// pixels to a text-only fallback model.
	allowModelFallback := !chatPayloadHasImage(body)
	if state := modelPoolState(ctx); state != nil && state.Route == "vision" {
		allowModelFallback = true
	}
	strategy := m.ContextStrategy
	if strategy == "" {
		strategy = "adaptive"
	}

	// A recent deterministic provider failure opens a short shared circuit. Keep
	// the configured alias intact, but route new requests straight to its model-level
	// fallback until the circuit expires or an admin save/sync clears it.
	if allowModelFallback && a.modelCircuitOpen(ctx, currentModel) && modelCanFallback(m, currentModel, strategy) {
		meta.PreflightFallback = true
		meta.CircuitBypass = true
		meta.CircuitModel = currentModel
		body, currentModel, m, overhead, strategy = applyFallbackModel(ctx, a, body, currentModel, profile, m, &meta)
	}

	// A model whose Hermes/tool overhead already consumes its provider token budget cannot
	// succeed even with an empty conversation. Route around it before spending a
	// provider attempt or exposing an SSE stream.
	if allowModelFallback && !meta.PreflightFallback && shouldPreflightFallback(m, body, overhead) {
		meta.PreflightFallback = true
		meta.FallbackFrom = currentModel
		meta.FallbackTo = m.FallbackModelName
		currentModel = m.FallbackModelName
		body = setRequestModel(body, currentModel)
		m = a.runtimeModel(ctx, currentModel)
		m = a.preparePoolFallback(ctx, currentModel, m)
		overhead = runtimeAgentOverhead(m, profile)
		meta.AppliedOverheadTokens = overhead
		strategy = m.ContextStrategy
		if strategy == "" {
			strategy = "adaptive"
		}
	}

	body = applyModelOutputCap(body, runtimeOutputCap(m))
	if strategy == "adaptive" || strategy == "trim" {
		if target := runtimeMessageTarget(m, 0, 1, overhead); target > 0 {
			trimmed, orig, final, err := trimChatContext(body, target)
			if err == nil {
				body = trimmed
				if !meta.PreflightFallback {
					meta.OriginalInputTokens = orig
				}
				meta.FinalInputTokens = final
				meta.ContextTrimmed = final < orig
			}
		}
	}
	if meta.FinalInputTokens == 0 {
		meta.FinalInputTokens = estimateChatInputTokens(body)
	}
	meta.FinalModel = currentModel
	requestedReasoning := requestedReasoningEffort(body)
	meta.RequestedReasoningEffort = requestedReasoning
	maxRetries := m.MaxRetries
	compatibilityRetried := false
	unsupportedOptionsModel := ""
	if maxRetries < 0 {
		maxRetries = 0
	}
	if state := modelPoolState(ctx); state != nil && state.Initial.CandidateCount > 1 {
		poolRetries := min(4, state.Initial.CandidateCount-1)
		if poolRetries > maxRetries {
			maxRetries = poolRetries
		}
	}
	if maxRetries > 4 {
		maxRetries = 4
	}

	for attempt := 0; ; attempt++ {
		meta.Attempts++
		var reasoningErr error
		effort := requestedReasoning
		if currentModel == unsupportedOptionsModel {
			effort = ""
		}
		body, meta.EffectiveReasoningEffort, meta.NativeReasoning, reasoningErr = applyReasoningForModel(body, currentModel, effort)
		if reasoningErr == nil && currentModel == unsupportedOptionsModel {
			var fields map[string]json.RawMessage
			if reasoningErr = json.Unmarshal(body, &fields); reasoningErr == nil {
				delete(fields, "model_options")
				body, reasoningErr = json.Marshal(fields)
			}
		}
		meta.ReasoningModel = currentModel
		if reasoningErr != nil {
			return nil, body, currentModel, meta, reasoningErr
		}
		admitted, primaryWait, admissionTokens, admissionErr := a.tryModelAdmission(ctx, currentModel, body, m, profile)
		if admissionErr != nil {
			return nil, body, currentModel, meta, admissionErr
		}
		if !admitted && allowModelFallback && modelCanFallback(m, currentModel, strategy) && primaryWait >= 2*time.Second {
			fallbackModel := m.FallbackModelName
			fallbackRuntime := a.runtimeModel(ctx, fallbackModel)
			fallbackAdmitted, fallbackWait, fallbackTokens, _ := a.tryModelAdmission(ctx, fallbackModel, body, fallbackRuntime, profile)
			if fallbackAdmitted || shouldSpillModelAdmission(primaryWait, fallbackWait) {
				body, currentModel, m, overhead, strategy = applyFallbackModel(ctx, a, body, currentModel, profile, m, &meta)
				meta.AdmissionSpillover = true
				admitted = fallbackAdmitted
				admissionTokens = fallbackTokens
			}
		}
		if !admitted {
			waited, tokens, waitErr := a.waitForModelAdmission(ctx, currentModel, body, m, profile)
			meta.AdmissionWaitMS += waited.Milliseconds()
			meta.AdmissionTokens = tokens
			if waitErr != nil {
				return nil, body, currentModel, meta, waitErr
			}
		} else {
			meta.AdmissionTokens = admissionTokens
		}
		dailyAdmitted, dailyUsed, dailyCapacity, dailyErr := a.tryModelDailyAdmission(ctx, currentModel, m)
		if dailyErr != nil {
			return nil, body, currentModel, meta, dailyErr
		}
		if effectiveRPD := a.effectiveModelRPDLimit(ctx, currentModel, m.RPDLimit); effectiveRPD > 0 {
			meta.DailyRequestLimit = effectiveRPD
			meta.DailyRequestCapacity = dailyCapacity
			meta.DailyRequestsUsed = dailyUsed
		}
		if !dailyAdmitted {
			meta.FailureKind = "provider_daily_limit"
			if allowModelFallback && modelCanFallback(m, currentModel, strategy) {
				body, currentModel, m, overhead, strategy = applyFallbackModel(ctx, a, body, currentModel, profile, m, &meta)
				meta.DailyAdmissionSpillover = true
				continue
			}
			resp := dailyLimitResponse(currentModel, dailyUsed, dailyCapacity)
			meta.ObservedHTTPStatus = http.StatusTooManyRequests
			meta.FinalModel = currentModel
			return resp, body, currentModel, meta, nil
		}
		req, err := makeReq(body)
		if err != nil {
			return nil, body, currentModel, meta, err
		}
		attemptStarted := time.Now()
		resp, err := a.inferenceHTTP.Do(req)
		if err != nil {
			a.recordModelPoolHealth(ctx, currentModel, 0, time.Since(attemptStarted))
			meta.FailureKind = "hermes_transport"
			a.openModelCircuit(ctx, currentModel, 0, meta.FailureKind)
			if allowModelFallback && attempt < maxRetries && strategy != "reject" && modelCanFallback(m, currentModel, strategy) {
				body, currentModel, m, overhead, strategy = applyFallbackModel(ctx, a, body, currentModel, profile, m, &meta)
				continue
			}
			return resp, body, currentModel, meta, err
		}

		var errBody []byte
		statusForRecovery := resp.StatusCode
		if resp.StatusCode == http.StatusOK {
			softBody, softStatus, inspectErr := inspectHermesSoftFailure(resp)
			if inspectErr != nil {
				a.recordModelPoolHealth(ctx, currentModel, 0, time.Since(attemptStarted))
				return resp, body, currentModel, meta, inspectErr
			}
			if softStatus != 0 {
				errBody = softBody
				statusForRecovery = softStatus
				resp.StatusCode = softStatus
				resp.Status = fmt.Sprintf("%d %s", softStatus, http.StatusText(softStatus))
			}
		}
		a.recordModelPoolHealth(ctx, currentModel, statusForRecovery, time.Since(attemptStarted))
		if statusForRecovery == http.StatusBadRequest {
			errBody, _ = io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			_ = resp.Body.Close()
			if unsupportedOptionsModel == "" && meta.NativeReasoning && strings.Contains(strings.ToLower(string(errBody)), "property 'model_options' is unsupported") {
				// Retry once without provider-native reasoning; preserve the prompt, tools and quota path.
				unsupportedOptionsModel = currentModel
				meta.ProviderCompatibilityRetry = true
				meta.FailureKind = "provider_model_options"
				continue
			}
			if profileRequiresProviderTools(profile) && providerToolCompatibilityFailure(errBody) {
				// Tool-capable Hermes profiles must remain tool-capable. If a pool
				// candidate cannot accept custom tools (or emits an invalid tool name),
				// rotate to the next healthy free-pool model instead of stripping tools.
				meta.FailureKind = "provider_tool_compatibility"
				if allowModelFallback && attempt < maxRetries && strategy != "reject" && modelCanFallback(m, currentModel, strategy) {
					body, currentModel, m, overhead, strategy = applyFallbackModel(ctx, a, body, currentModel, profile, m, &meta)
					continue
				}
			}
			if unexpectedBlockedToolCall(errBody) && !compatibilityRetried {
				// LiteLLM/Groq may reject a completion when the model emits a hidden
				// tool call despite tool_choice=none. HTTP 400 is normally terminal,
				// so detect only this exact compatibility signature and retry once
				// with all tool fields removed plus an explicit text-only instruction.
				body = applyTextOnlyProviderCompatibility(body)
				compatibilityRetried = true
				meta.ProviderCompatibilityRetry = true
				meta.FailureKind = "provider_tool_choice"
				continue
			}
			resp.Body = io.NopCloser(bytes.NewReader(errBody))
			resp.Header.Set("content-type", "application/json")
		}
		if !recoverableProviderStatus(statusForRecovery) {
			if statusForRecovery < 400 {
				a.clearModelCircuit(ctx, currentModel)
			}
			meta.FinalInputTokens = estimateChatInputTokens(body)
			meta.FinalModel = currentModel
			return resp, body, currentModel, meta, nil
		}
		if len(errBody) == 0 {
			errBody, _ = io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			_ = resp.Body.Close()
		}
		if unexpectedBlockedToolCall(errBody) && !compatibilityRetried {
			// Some providers occasionally emit a tool call even when Hermes/LiteLLM
			// explicitly set tool_choice=none. Give the request one bounded text-only
			// compatibility retry regardless of the model's normal retry budget so
			// Guest, foreground and background Deep Search recover consistently.
			body = applyTextOnlyProviderCompatibility(body)
			compatibilityRetried = true
			meta.ProviderCompatibilityRetry = true
			meta.FailureKind = "provider_tool_choice"
			continue
		}
		meta.ObservedHTTPStatus = statusForRecovery
		meta.FailureKind = failureKindForStatus(statusForRecovery)
		a.openModelCircuitForFailure(ctx, currentModel, statusForRecovery, meta.FailureKind, errBody)
		obs := parseRateLimitObservation(statusForRecovery, errBody)
		if statusForRecovery == http.StatusTooManyRequests {
			meta.ObservedRateKind, meta.ObservedRateLimit, meta.ObservedRequested = obs.Kind, obs.Limit, obs.Requested
			if obs.Kind == "rpd" && obs.Limit > 0 {
				a.observeModelRPDLimit(ctx, currentModel, obs.Limit)
				a.markModelDailyExhausted(ctx, currentModel, obs.Limit)
			}
		}
		if attempt >= maxRetries || strategy == "reject" {
			resp.Body = io.NopCloser(bytes.NewReader(errBody))
			resp.Header.Set("content-type", "application/json")
			return resp, body, currentModel, meta, nil
		}
		recovered := false
		if statusForRecovery == http.StatusTooManyRequests && obs.Kind == "otpm" && obs.Limit > 0 {
			before := requestCompletionLimit(body)
			if before <= 0 {
				before = obs.Requested
			}
			target := max(1, int(float64(obs.Limit)*0.90))
			if configured := m.MaxOutputTokens; configured > 0 && configured < target {
				target = configured
			}
			if before <= 0 || before > target {
				if meta.OriginalOutputTokens == 0 {
					meta.OriginalOutputTokens = before
				}
				body = applyModelOutputCap(body, target)
				meta.FinalOutputTokens = requestCompletionLimit(body)
				meta.OutputCapped = meta.FinalOutputTokens > 0 && (before <= 0 || meta.FinalOutputTokens < before)
				recovered = meta.OutputCapped
			}
		}
		if statusForRecovery == http.StatusTooManyRequests && !recovered && (strategy == "adaptive" || strategy == "trim") && (obs.Kind == "itpm" || obs.Kind == "tpm") {
			target := runtimeMessageTarget(m, obs.Limit, 1-float64(attempt)*0.18, overhead)
			if target == 0 && obs.Limit > 0 && overhead < int(float64(obs.Limit)*0.90) {
				target = max(256, int(float64(obs.Limit)*0.72)-overhead)
			}
			if target > 0 {
				before := estimateChatInputTokens(body)
				trimmed, orig, final, trimErr := trimChatContext(body, target)
				if trimErr == nil && final < before {
					body = trimmed
					if meta.OriginalInputTokens == 0 {
						meta.OriginalInputTokens = orig
					}
					meta.FinalInputTokens = final
					meta.ContextTrimmed = true
					recovered = true
				}
			}
		}
		if allowModelFallback && !recovered && modelCanFallback(m, currentModel, strategy) {
			body, currentModel, m, overhead, strategy = applyFallbackModel(ctx, a, body, currentModel, profile, m, &meta)
			recovered = true
		}
		if !recovered {
			if m.RetryBackoffMS <= 0 {
				resp.Body = io.NopCloser(bytes.NewReader(errBody))
				resp.Header.Set("content-type", "application/json")
				return resp, body, currentModel, meta, nil
			}
			select {
			case <-ctx.Done():
				return nil, body, currentModel, meta, ctx.Err()
			case <-time.After(time.Duration(min(m.RetryBackoffMS*(attempt+1), 3000)) * time.Millisecond):
			}
		}
	}
}

func recoveryMetadata(meta modelRecoveryMeta) map[string]any {
	return map[string]any{"modelRecovery": meta}
}

func friendlyRateLimitError(body []byte, meta modelRecoveryMeta) []byte {
	obs := parseRateLimitObservation(http.StatusTooManyRequests, body)
	message := "Model provider is temporarily rate limited. Daiki retried automatically; please continue in a moment."
	if obs.Kind == "itpm" && obs.Limit > 0 {
		message = fmt.Sprintf("This model's input limit is %d tokens/minute. Daiki compacted the conversation and retried automatically, but the provider is still rate limited. Your chat is preserved; send the next message normally.", obs.Limit)
	} else if obs.Kind == "otpm" && obs.Limit > 0 {
		message = fmt.Sprintf("This model's output limit is %d tokens/minute. Daiki reduced the response budget and retried automatically, but the provider is still rate limited. Your chat is preserved; retry in a moment.", obs.Limit)
	}
	out, _ := json.Marshal(map[string]any{"error": map[string]any{"code": "provider_rate_limited", "message": message}, "retryable": true, "recovery": meta})
	return out
}
