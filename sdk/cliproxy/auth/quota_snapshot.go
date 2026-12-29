package auth

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

// ObserveQuotaSnapshot records fresh usage signals and ends quota cooldowns that
// the reading proves are over. observedAt is when the reading was requested.
func (m *Manager) ObserveQuotaSnapshot(ctx context.Context, authID, provider string, headers http.Header, observedAt time.Time) bool {
	releaseMutation := m.lockAuthMutation(authID)
	defer releaseMutation()
	m.mu.Lock()
	auth := m.auths[authID]
	if auth == nil || observedAt.Before(auth.Quota.ObservedAt) ||
		!auth.Quota.ObserveResponseHeadersForProvider(provider, headers, observedAt) {
		m.mu.Unlock()
		return false
	}
	now := time.Now()
	released := releaseQuotaCooldowns(auth, provider, observedAt, now)
	auth.Generation++
	auth.UpdatedAt = now
	_ = m.persistLocked(ctx, auth)
	snapshot := auth.Clone()
	m.mu.Unlock()
	if len(released) > 0 {
		releaseMutation()
		m.persistCooldownStates(context.Background())
		m.publishReleasedCooldown(snapshot, now)
		index := snapshot.Index
		if index == "" {
			index = snapshot.ID
		}
		log.WithFields(log.Fields{"auth_index": index, "windows": strings.Join(released, ",")}).Info("quota cooldown released early")
	}
	if m.scheduler != nil {
		m.scheduler.upsertAuthResult(snapshot, nil, true)
	}
	return true
}

// releaseQuotaCooldowns clears the quota cooldowns that the latest reading in
// auth.Quota.Signals proves are over, and returns the windows that proved it.
// Callers must hold m.mu.
func releaseQuotaCooldowns(auth *Auth, provider string, observedAt, now time.Time) []string {
	if hasUnauthorizedAuthFailure(auth) || auth.Disabled || auth.Status == StatusDisabled ||
		auth.nonQuotaCooldownUntil.After(now) || auth.nonAuthCredentialRetryAfter.After(now) {
		return nil
	}
	reading := auth.Quota.Signals
	proves := func(q QuotaState) (bool, []string) {
		if !q.Exceeded {
			return false, nil
		}
		return shouldReleaseQuotaCooldown(provider, q.cooldownSignals, q.cooldownStartedAt, reading, observedAt)
	}

	authReleased, authWindows := proves(auth.Quota)
	released := slices.Clone(authWindows)
	if authReleased {
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
		prevQuotaForce := auth.quotaForceCooldownUntil
		auth.quotaForceCooldownUntil = time.Time{}
		if auth.forceCooldownUntil.Equal(prevQuotaForce) {
			auth.forceCooldownUntil = time.Time{}
		}
		auth.credQuotaForceUntil = time.Time{}
		applyCooldownFields(&auth.Quota, QuotaState{})
		auth.cooldownRecordedSeq = 0
	}

	stateReleased := false
	for _, state := range auth.ModelStates {
		if state == nil || state.nonQuotaCooldownUntil.After(now) {
			continue
		}
		wrapped := state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota"
		ok, windows := wrapped && authReleased, authWindows
		if !ok && (wrapped || isQuotaCooldownLastError(state.LastError)) {
			ok, windows = proves(state.Quota)
		}
		if !ok {
			continue
		}
		stateReleased = true
		released = append(released, windows...)
		if wrapped && state.credentialQuotaShadow != nil {
			*state = *state.credentialQuotaShadow
			continue
		}
		state.Unavailable = false
		state.NextRetryAfter = time.Time{}
		prevModelForce := state.quotaForceCooldownUntil
		state.quotaForceCooldownUntil = time.Time{}
		if state.forceCooldownUntil.Equal(prevModelForce) {
			state.forceCooldownUntil = time.Time{}
		}
		applyCooldownFields(&state.Quota, QuotaState{})
		state.credentialQuotaPropagated = false
	}
	if !authReleased && !stateReleased {
		return nil
	}

	// An auth quota summarized from model states has no start or signals of its
	// own; drop it so it is recomputed from the models that are still cooling.
	if stateReleased && auth.Quota.Reason == "quota" && auth.Quota.cooldownStartedAt.IsZero() &&
		len(auth.Quota.cooldownSignals) == 0 && len(auth.ModelStates) > 0 {
		applyCooldownFields(&auth.Quota, QuotaState{})
	}
	updateAggregatedAvailability(auth, observedAt)
	slices.Sort(released)
	return slices.Compact(released)
}

// publishReleasedCooldown updates the global model registry after a release.
func (m *Manager) publishReleasedCooldown(snapshot *Auth, now time.Time) {
	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(snapshot.ID)
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, supported := range supportedModels {
		if supported == nil || strings.TrimSpace(supported.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(snapshot, supported.ID, now))
	}
	registry.GetGlobalRegistry().ApplyClientModelProjections(snapshot.ID, regEpoch, snapshot.Generation, projections)
}
