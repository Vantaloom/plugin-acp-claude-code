package bridge

import (
	"encoding/json"
	"testing"
)

func TestParseClaudeGetUsageResponse_FableUltraNo5hAndTimezones(t *testing.T) {
	// 1. Full subscription with 5h, 7d, Opus, Sonnet, and Fable dedicated model_scoped quota + non-UTC offset
	rawFull := json.RawMessage(`{
		"subscription_type": "claude_max_20x",
		"rate_limits": {
			"five_hour": {"utilization": 34.5, "resets_at": "2026-12-10T02:30:00-05:00"},
			"seven_day": {"utilization": 18.0, "resets_at": "2026-12-14T07:30:00Z"},
			"seven_day_opus": {"utilization": 40.0, "resets_at": "2026-12-14T07:30:00Z"},
			"model_scoped": [
				{"display_name": "Fable", "utilization": 62.5, "resets_at": "2026-12-14T15:30:00+08:00"}
			]
		}
	}`)
	res, err := ParseClaudeGetUsageResponse(rawFull)
	if err != nil {
		t.Fatalf("ParseClaudeGetUsageResponse: %v", err)
	}
	if res.SubscriptionType != "claude_max_20x" || len(res.Windows) != 4 {
		t.Fatalf("expected 4 windows (5h, 7d, opus, fable), got %+v", res)
	}
	// Verify 2026-12-10T02:30:00-05:00 == 2026-12-10T07:30:00Z
	want5hMs := ParseClaudeTimestampUnixMs("2026-12-10T07:30:00Z")
	if res.Windows[0].Key != "five_hour" || res.Windows[0].ResetsAtUnixMs != want5hMs {
		t.Fatalf("timezone conversion mismatch on five_hour: got %d, want %d", res.Windows[0].ResetsAtUnixMs, want5hMs)
	}
	// Verify 2026-12-14T15:30:00+08:00 == 2026-12-14T07:30:00Z
	want7dMs := ParseClaudeTimestampUnixMs("2026-12-14T07:30:00Z")
	fableWin := res.Windows[3]
	if fableWin.Key != "model:fable" || fableWin.Label != "Fable 专属额度" || fableWin.UsedPercent != 62.5 || fableWin.ResetsAtUnixMs != want7dMs {
		t.Fatalf("unexpected Fable window: %+v (want resetsAt=%d)", fableWin, want7dMs)
	}

	// 2. Ultra / Enterprise subscription with NO 5h window (`five_hour: null`)
	rawUltra := json.RawMessage(`{
		"subscription_type": "ultra",
		"rate_limits": {
			"five_hour": null,
			"seven_day": {"utilization": 12.0, "resets_at": "2026-12-15T00:00:00Z"},
			"model_scoped": [
				{"display_name": "Fable", "utilization": 5.0, "resets_at": "2026-12-15T00:00:00Z"}
			]
		}
	}`)
	ultraRes, err := ParseClaudeGetUsageResponse(rawUltra)
	if err != nil {
		t.Fatalf("ParseClaudeGetUsageResponse ultra: %v", err)
	}
	if len(ultraRes.Windows) != 2 {
		t.Fatalf("expected 2 windows without fake 5h bar, got %+v", ultraRes.Windows)
	}
	for _, w := range ultraRes.Windows {
		if w.Key == "five_hour" {
			t.Fatalf("must not synthesize five_hour window when null: %+v", w)
		}
	}

	// 3. Live `rate_limit_event` with internal `seven_day_omelette` alias -> Fable 专属额度
	evFrame := []byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","rateLimitType":"seven_day_omelette","resetsAt":1797000000,"utilization":0.82}}`)
	liveWin, ok := ParseClaudeRateLimitEventFrame(evFrame)
	if !ok || liveWin.Key != "model:fable" || liveWin.Label != "Fable 专属额度" || liveWin.UsedPercent != 82.0 || liveWin.ResetsAtUnixMs != 1797000000*1000 {
		t.Fatalf("unexpected rate_limit_event Fable conversion: ok=%v win=%+v", ok, liveWin)
	}
}

func TestParseClaudeContextUsageResponse_FiltersFreeSpaceAndDeferred(t *testing.T) {
	raw := json.RawMessage(`{
		"totalTokens": 42500,
		"maxTokens": 200000,
		"categories": [
			{"id": "system-prompt", "name": "System prompt", "tokens": 4500},
			{"id": "system-tools", "name": "System tools", "tokens": 8000},
			{"id": "mcp-tools", "name": "MCP tools", "tokens": 12000, "isDeferred": true},
			{"id": "memory-files", "name": "Memory files", "tokens": 2000},
			{"id": "messages", "name": "Messages", "tokens": 28000},
			{"id": "free-space", "name": "Free space", "tokens": 124500},
			{"id": "autocompact-buffer", "name": "Autocompact buffer", "tokens": 33000}
		]
	}`)
	used, size, segs, ok := ParseClaudeContextUsageResponse(raw)
	if !ok || used != 42500 || size != 200000 {
		t.Fatalf("unexpected totals: ok=%v used=%d size=%d", ok, used, size)
	}
	var sum uint64
	for _, s := range segs {
		sum += s.Tokens
	}
	if sum != 42500 {
		t.Fatalf("expected occupied segments to sum to 42500 (excluding deferred & free-space), got %d (%+v)", sum, segs)
	}
}
