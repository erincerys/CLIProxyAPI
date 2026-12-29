package auth

import (
	"slices"
	"strings"
	"time"
)

const quotaReleaseMaxUtilization = 0.95

// shouldReleaseQuotaCooldown reports whether a usage reading requested at
// observedAt proves that the quota behind a cooldown is back, and which windows
// were checked. A reading requested before the latest 429 proves nothing.
func shouldReleaseQuotaCooldown(
	provider string,
	cooldownSignals map[string]string,
	cooldownStartedAt time.Time,
	reading map[string]string,
	observedAt time.Time,
) (release bool, windows []string) {
	if cooldownStartedAt.IsZero() || observedAt.IsZero() || !observedAt.After(cooldownStartedAt) || len(reading) == 0 {
		return false, nil
	}
	switch strings.ToLower(provider) {
	case "claude":
		return claudeQuotaReleased(cooldownSignals, reading)
	case "codex":
		return codexQuotaReleased(reading, observedAt)
	default:
		return false, nil
	}
}

// claudeQuotaReleased requires the 5h and 7d windows plus every window the
// cooldown's 429 rejected to be at or below the release threshold.
func claudeQuotaReleased(cooldownSignals, reading map[string]string) (bool, []string) {
	var required []string
	for key, value := range cooldownSignals {
		window, ok := claudeUnifiedWindowName(key)
		if ok && strings.EqualFold(strings.TrimSpace(value), "rejected") {
			required = append(required, window)
		}
	}
	if len(required) == 0 {
		return false, nil
	}
	required = append(required, "5h", "7d")
	slices.Sort(required)
	required = slices.Compact(required)
	for _, window := range required {
		value, found := quotaReadingValue(reading, "Anthropic-Ratelimit-Unified-"+window+"-Utilization")
		utilization, valid := parseUsageNumber(value)
		if !found || !valid || utilization > quotaReleaseMaxUtilization {
			return false, nil
		}
	}
	return true, required
}

// codexQuotaReleased requires every reported window to be at or below the
// release threshold or past its reset, and no limit-reached flag.
func codexQuotaReleased(reading map[string]string, observedAt time.Time) (bool, []string) {
	var windows []string
	for _, window := range []string{"primary", "secondary"} {
		value, found := quotaReadingValue(reading, "X-Codex-"+window+"-Used-Percent")
		if !found {
			continue
		}
		usedPercent, valid := parseUsageNumber(value)
		if !valid {
			return false, nil
		}
		if usedPercent/100 > quotaReleaseMaxUtilization {
			resetValue, _ := quotaReadingValue(reading, "X-Codex-"+window+"-Reset-At")
			reset := parseUsageReset(resetValue)
			if reset.IsZero() || reset.After(observedAt) {
				return false, nil
			}
		}
		windows = append(windows, window)
	}
	limitReached, _ := quotaReadingValue(reading, "X-Codex-Limit-Reached")
	if len(windows) == 0 || strings.EqualFold(strings.TrimSpace(limitReached), "true") {
		return false, nil
	}
	return true, windows
}

func quotaReadingValue(reading map[string]string, name string) (string, bool) {
	for key, value := range reading {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

func latestTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
