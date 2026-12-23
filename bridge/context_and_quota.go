package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

type claudeUsageWindowRaw struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

type claudeModelScopedWindowRaw struct {
	DisplayName string   `json:"display_name"`
	Name        string   `json:"name"`
	Model       string   `json:"model"`
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

// ParseClaudeTimestampUnixMs parses RFC3339 / ISO-8601 timestamps (with `Z` or `±HH:MM` timezone offsets)
// into exact UTC Unix epoch milliseconds so the frontend converts cleanly into the user's local timezone.
func ParseClaudeTimestampUnixMs(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02T15:04:05-0700",
		"2006-01-02 15:04:05Z07:00",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().UnixMilli()
		}
	}
	return 0
}

func clampPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*10) / 10
}

// ParseClaudeGetUsageResponse decodes Claude CLI's `control_request: { subtype: "get_usage" }` payload,
// supporting `five_hour`, `seven_day`, `seven_day_opus`, `seven_day_sonnet`, `model_scoped` (e.g. Fable dedicated quota),
// and plans where `five_hour` is `null` (such as Ultra / weekly-only tiers — omitted cleanly, never fabricated).
func ParseClaudeGetUsageResponse(raw json.RawMessage) (acp.SessionQuotaResult, error) {
	var parsed struct {
		SubscriptionType string `json:"subscription_type"`
		RateLimits       struct {
			FiveHour       *claudeUsageWindowRaw        `json:"five_hour"`
			SevenDay       *claudeUsageWindowRaw        `json:"seven_day"`
			SevenDayOpus   *claudeUsageWindowRaw        `json:"seven_day_opus"`
			SevenDaySonnet *claudeUsageWindowRaw        `json:"seven_day_sonnet"`
			SevenDayFable  *claudeUsageWindowRaw        `json:"seven_day_fable"`
			Omelette       *claudeUsageWindowRaw        `json:"seven_day_omelette"`
			ModelScoped    []claudeModelScopedWindowRaw `json:"model_scoped"`
		} `json:"rate_limits"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return acp.SessionQuotaResult{}, fmt.Errorf("decode claude get_usage response: %w", err)
	}

	res := acp.SessionQuotaResult{
		SubscriptionType: strings.TrimSpace(parsed.SubscriptionType),
		FetchedAtUnixMs:  time.Now().UnixMilli(),
	}

	addWindow := func(key, label string, w *claudeUsageWindowRaw, mins uint32) {
		if w == nil || w.Utilization == nil {
			return
		}
		res.Windows = append(res.Windows, acp.QuotaWindow{
			Key:                key,
			Label:              label,
			UsedPercent:        clampPercent(*w.Utilization),
			ResetsAtUnixMs:     ParseClaudeTimestampUnixMs(w.ResetsAt),
			WindowDurationMins: mins,
		})
	}

	addWindow("five_hour", "5 小时额度", parsed.RateLimits.FiveHour, 300)
	addWindow("seven_day", "7 天额度", parsed.RateLimits.SevenDay, 10080)
	addWindow("seven_day_opus", "Opus 7 天额度", parsed.RateLimits.SevenDayOpus, 10080)
	addWindow("seven_day_sonnet", "Sonnet 7 天额度", parsed.RateLimits.SevenDaySonnet, 10080)

	seenFable := false
	for idx, ms := range parsed.RateLimits.ModelScoped {
		if ms.Utilization == nil {
			continue
		}
		name := strings.TrimSpace(ms.DisplayName)
		if name == "" {
			name = strings.TrimSpace(ms.Name)
		}
		if name == "" {
			name = strings.TrimSpace(ms.Model)
		}
		if name == "" {
			name = fmt.Sprintf("Model %d", idx+1)
		}
		lower := strings.ToLower(name)
		if strings.Contains(lower, "fable") || strings.Contains(lower, "omelette") {
			seenFable = true
			name = "Fable"
		}
		label := name
		if !strings.HasSuffix(label, "额度") {
			label = name + " 专属额度"
		}
		keySlug := strings.ToLower(strings.ReplaceAll(name, " ", "_"))
		res.Windows = append(res.Windows, acp.QuotaWindow{
			Key:                "model:" + keySlug,
			Label:              label,
			UsedPercent:        clampPercent(*ms.Utilization),
			ResetsAtUnixMs:     ParseClaudeTimestampUnixMs(ms.ResetsAt),
			WindowDurationMins: 10080,
		})
	}
	if !seenFable {
		if parsed.RateLimits.SevenDayFable != nil {
			addWindow("model:fable", "Fable 专属额度", parsed.RateLimits.SevenDayFable, 10080)
		} else if parsed.RateLimits.Omelette != nil {
			addWindow("model:fable", "Fable 专属额度", parsed.RateLimits.Omelette, 10080)
		}
	}

	return res, nil
}

// ParseClaudeRateLimitEventFrame converts a live `type: "rate_limit_event"` stream-json notification
// into a single `acp.QuotaWindow` update.
func ParseClaudeRateLimitEventFrame(rawLine []byte) (acp.QuotaWindow, bool) {
	var env struct {
		RateLimitInfo struct {
			Status        string   `json:"status"`
			RateLimitType string   `json:"rateLimitType"`
			ResetsAt      *int64   `json:"resetsAt"`
			Utilization   *float64 `json:"utilization"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(rawLine, &env) != nil {
		return acp.QuotaWindow{}, false
	}
	rlType := strings.TrimSpace(env.RateLimitInfo.RateLimitType)
	if rlType == "" {
		return acp.QuotaWindow{}, false
	}
	var pct float64
	if env.RateLimitInfo.Utilization != nil {
		u := *env.RateLimitInfo.Utilization
		// In `rate_limit_event`, Claude emits `utilization` as a 0..1 ratio (whereas `get_usage` emits 0..100).
		if u > 0 && u <= 1.0 {
			pct = u * 100.0
		} else {
			pct = u
		}
	} else if strings.EqualFold(env.RateLimitInfo.Status, "rejected") {
		pct = 100.0
	} else {
		return acp.QuotaWindow{}, false
	}

	var resetsMs int64
	if env.RateLimitInfo.ResetsAt != nil && *env.RateLimitInfo.ResetsAt > 0 {
		v := *env.RateLimitInfo.ResetsAt
		if v < 1_000_000_000_000 {
			resetsMs = v * 1000
		} else {
			resetsMs = v
		}
	}

	key := rlType
	label := rlType
	var mins uint32
	switch rlType {
	case "five_hour":
		label = "5 小时额度"
		mins = 300
	case "seven_day":
		label = "7 天额度"
		mins = 10080
	case "seven_day_opus":
		label = "Opus 7 天额度"
		mins = 10080
	case "seven_day_sonnet":
		label = "Sonnet 7 天额度"
		mins = 10080
	case "seven_day_omelette", "seven_day_fable":
		key = "model:fable"
		label = "Fable 专属额度"
		mins = 10080
	default:
		if strings.Contains(strings.ToLower(rlType), "fable") || strings.Contains(strings.ToLower(rlType), "omelette") {
			key = "model:fable"
			label = "Fable 专属额度"
			mins = 10080
		}
	}

	return acp.QuotaWindow{
		Key:                key,
		Label:              label,
		UsedPercent:        clampPercent(pct),
		ResetsAtUnixMs:     resetsMs,
		WindowDurationMins: mins,
		Status:             strings.TrimSpace(env.RateLimitInfo.Status),
	}, true
}

// ParseClaudeContextUsageResponse decodes Claude CLI's `control_request: { subtype: "get_context_usage" }`
// into real measured `(usedTokens, maxTokens, segments)`.
func ParseClaudeContextUsageResponse(raw json.RawMessage) (used uint64, size uint64, segments []acp.ContextSegment, ok bool) {
	var parsed struct {
		TotalTokens  uint64 `json:"totalTokens"`
		MaxTokens    uint64 `json:"maxTokens"`
		RawMaxTokens uint64 `json:"rawMaxTokens"`
		Categories   []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Kind       string `json:"kind"`
			Tokens     uint64 `json:"tokens"`
			IsDeferred bool   `json:"isDeferred"`
		} `json:"categories"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.TotalTokens == 0 {
		return 0, 0, nil, false
	}
	maxTok := parsed.MaxTokens
	if parsed.RawMaxTokens > maxTok {
		maxTok = parsed.RawMaxTokens
	}
	catOrder := []string{"system", "tools", "history", "files", "other"}
	acc := make(map[string]uint64, len(catOrder))
	for _, c := range parsed.Categories {
		if c.Tokens == 0 || c.IsDeferred {
			continue
		}
		idLow := strings.ToLower(strings.TrimSpace(c.ID))
		if idLow == "" {
			idLow = strings.ToLower(strings.TrimSpace(c.Kind))
		}
		nameLow := strings.ToLower(strings.TrimSpace(c.Name))
		// Skip unoccupied free-space / autocompact reserve buckets
		if strings.Contains(idLow, "free") || strings.Contains(idLow, "buffer") ||
			strings.Contains(nameLow, "free") || strings.Contains(nameLow, "buffer") {
			continue
		}
		switch {
		case strings.Contains(idLow, "system-prompt") || strings.Contains(nameLow, "system prompt"):
			acc["system"] += c.Tokens
		case strings.Contains(idLow, "tool") || strings.Contains(nameLow, "tool") || strings.Contains(idLow, "mcp"):
			acc["tools"] += c.Tokens
		case strings.Contains(idLow, "memory") || strings.Contains(idLow, "file") || strings.Contains(nameLow, "memory"):
			acc["files"] += c.Tokens
		case strings.Contains(idLow, "message") || strings.Contains(nameLow, "message"):
			acc["history"] += c.Tokens
		default:
			acc["other"] += c.Tokens
		}
	}
	for _, k := range catOrder {
		if acc[k] > 0 {
			segments = append(segments, acp.ContextSegment{Key: k, Tokens: acc[k]})
		}
	}
	return parsed.TotalTokens, maxTok, segments, true
}

func (b *Bridge) refreshClaudeContextUsage(parentCtx context.Context, s *claudeSession) (used uint64, size uint64) {
	raw, err := b.sendControlRequest(parentCtx, s, "ctx", map[string]any{
		"subtype": "get_context_usage",
	}, 2500*time.Millisecond)
	if err != nil || len(raw) == 0 {
		return 0, 0
	}
	uTok, maxTok, segs, ok := ParseClaudeContextUsageResponse(raw)
	if !ok {
		return 0, 0
	}
	s.mu.Lock()
	maxTok = b.measuredWindow(s.modelID, maxTok)
	s.lastContextUsed = uTok
	if maxTok > 0 {
		s.lastContextWindow = maxTok
	}
	s.mu.Unlock()

	upd := map[string]any{
		"sessionUpdate": "usage_update",
		"used":          uTok,
	}
	if maxTok > 0 {
		upd["size"] = maxTok
	}
	if len(segs) > 0 {
		upd["_meta"] = map[string]any{"segments": segs}
	}
	b.emitUpdate(s.id, upd)
	return uTok, maxTok
}

func (b *Bridge) queryClaudeQuotaFromAgent(parentCtx context.Context, s *claudeSession) (acp.SessionQuotaResult, error) {
	if err := b.ensureClaudeProcess(s); err != nil {
		return acp.SessionQuotaResult{}, &acp.RPCError{Code: acp.CodeInternalError, Message: err.Error()}
	}
	raw, err := b.sendControlRequest(parentCtx, s, "usage", map[string]any{
		"subtype":        "get_usage",
		"skip_behaviors": true,
	}, 8*time.Second)
	if err != nil {
		return acp.SessionQuotaResult{}, err
	}
	res, pErr := ParseClaudeGetUsageResponse(raw)
	if pErr != nil {
		return acp.SessionQuotaResult{}, &acp.RPCError{Code: acp.CodeInternalError, Message: pErr.Error()}
	}
	return res, nil
}
