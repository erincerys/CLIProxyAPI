package auth

import (
	"slices"
	"testing"
	"time"
)

func claudeReading(windows map[string]string) map[string]string {
	reading := make(map[string]string, len(windows))
	for window, utilization := range windows {
		reading["Anthropic-Ratelimit-Unified-"+window+"-Utilization"] = utilization
	}
	return reading
}

func TestShouldReleaseQuotaCooldown(t *testing.T) {
	started := time.Unix(1791700000, 0)
	after := started.Add(time.Minute)
	rejected5h := map[string]string{
		"Anthropic-Ratelimit-Unified-Status":    "rejected",
		"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
		"Anthropic-Ratelimit-Unified-7d-Status": "allowed",
	}
	rejectedFable := map[string]string{"anthropic-ratelimit-unified-7d_oi-status": " Rejected "}
	healthy := claudeReading(map[string]string{"5h": "0.10", "7d": "0.40"})
	codex := func(primary, secondary, resetAt, limitReached string) map[string]string {
		reading := map[string]string{"X-Codex-Primary-Used-Percent": primary}
		if secondary != "" {
			reading["X-Codex-Secondary-Used-Percent"] = secondary
		}
		if resetAt != "" {
			reading["X-Codex-Primary-Reset-At"] = resetAt
		}
		if limitReached != "" {
			reading["X-Codex-Limit-Reached"] = limitReached
		}
		return reading
	}
	both := []string{"primary", "secondary"}
	for _, test := range []struct {
		name     string
		provider string
		signals  map[string]string
		started  time.Time
		reading  map[string]string
		observed time.Time
		windows  []string
	}{
		{"claude 5h back", "claude", rejected5h, started, healthy, after, []string{"5h", "7d"}},
		{"claude above threshold", "claude", rejected5h, started, claudeReading(map[string]string{"5h": "0.96", "7d": "0.4"}), after, nil},
		{"claude at threshold", "Claude", rejected5h, started, claudeReading(map[string]string{"5h": "0.95", "7d": "0.4"}), after, []string{"5h", "7d"}},
		{"claude missing window", "claude", rejected5h, started, claudeReading(map[string]string{"5h": "0.1"}), after, nil},
		{"claude non-numeric", "claude", rejected5h, started, claudeReading(map[string]string{"5h": "x", "7d": "0.4"}), after, nil},
		{"claude negative", "claude", rejected5h, started, claudeReading(map[string]string{"5h": "-0.1", "7d": "0.4"}), after, nil},
		{"claude NaN", "claude", rejected5h, started, claudeReading(map[string]string{"5h": "NaN", "7d": "0.4"}), after, nil},
		{"claude Inf", "claude", rejected5h, started, claudeReading(map[string]string{"5h": "-Inf", "7d": "0.4"}), after, nil},
		{"requested before cooldown", "claude", rejected5h, started, healthy, started.Add(-time.Second), nil},
		{"requested at cooldown start", "claude", rejected5h, started, healthy, started, nil},
		{"unknown start after restart", "claude", rejected5h, time.Time{}, healthy, after, nil},
		{"zero observation time", "claude", rejected5h, started, healthy, time.Time{}, nil},
		{"empty reading", "claude", rejected5h, started, nil, after, nil},
		{"no rejected window", "claude", map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected"}, started, healthy, after, nil},
		{"fable without fable reading", "claude", rejectedFable, started, healthy, after, nil},
		{"fable with fable reading", "claude", rejectedFable, started, claudeReading(map[string]string{"5h": "0.1", "7d": "0.4", "7d_oi": "0.20"}), after, []string{"5h", "7d", "7d_oi"}},
		{"claude ignores rejected overage", "claude", map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Status":      "rejected",
			"Anthropic-Ratelimit-Unified-Overage-Status": "rejected",
		}, started, healthy, after, []string{"5h", "7d"}},
		{"codex back", "codex", nil, started, codex("50", "80", "", "false"), after, both},
		{"codex past reset", "CODEX", nil, started, codex("99", "80", "1791700030", ""), after, both},
		{"codex future reset", "codex", nil, started, codex("99", "80", "1791800000", ""), after, nil},
		{"codex full without reset", "codex", nil, started, codex("99", "", "", ""), after, nil},
		{"codex invalid percent", "codex", nil, started, codex("x", "", "1791700030", ""), after, nil},
		{"codex limit reached", "codex", nil, started, codex("50", "80", "", "True"), after, nil},
		{"codex no window", "codex", nil, started, map[string]string{"X-Codex-Plan-Type": "plus"}, after, nil},
		{"other provider", "devin", rejected5h, started, healthy, after, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			release, windows := shouldReleaseQuotaCooldown(test.provider, test.signals, test.started, test.reading, test.observed)
			if release != (test.windows != nil) || !slices.Equal(windows, test.windows) {
				t.Fatalf("shouldReleaseQuotaCooldown() = %v, %v; want windows %v", release, windows, test.windows)
			}
		})
	}
}
