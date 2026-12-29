package auth

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestObserveQuotaSnapshotPreservesState(t *testing.T) {
	now := time.Unix(1791700000, 0)
	a := &Auth{ID: "account", Provider: "claude", Quota: QuotaState{
		ObservedAt: now, Signals: map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.2"},
		Exceeded: true, Reason: "existing", BackoffLevel: 3, NextRecoverAt: now.Add(time.Hour),
	}, ModelStates: map[string]*ModelState{"model": {Unavailable: true, NextRetryAfter: now.Add(time.Hour), Quota: QuotaState{Exceeded: true}}}}
	m := NewManager(nil, nil, nil)
	if _, errRegister := m.Register(context.Background(), a); errRegister != nil {
		t.Fatal(errRegister)
	}
	before, _ := m.GetByID(a.ID)
	headers := make(http.Header)
	headers.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.125")
	headers.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.42")
	if m.ObserveQuotaSnapshot(context.Background(), a.ID, "claude", headers, now.Add(-time.Second)) {
		t.Fatal("older snapshot accepted")
	}
	if after, _ := m.GetByID(a.ID); !reflect.DeepEqual(before, after) {
		t.Fatal("older snapshot changed account")
	}
	if !m.ObserveQuotaSnapshot(context.Background(), a.ID, "claude", headers, now.Add(time.Second)) {
		t.Fatal("fresh snapshot rejected")
	}
	after, _ := m.GetByID(a.ID)
	if !reflect.DeepEqual(cooldownFieldsOf(before.Quota), cooldownFieldsOf(after.Quota)) || !reflect.DeepEqual(before.ModelStates, after.ModelStates) || after.Generation != before.Generation+1 || after.UpdatedAt.IsZero() {
		t.Fatal("usage observation changed cooldown/model state or did not advance generation")
	}
	if rank := usageRankFor(after, "", now, rescuePolicy{}); rank.score != 0.42 {
		t.Fatalf("Claude rank = %+v", rank)
	}
	if m.ObserveQuotaSnapshot(context.Background(), "missing", "claude", headers, now) || m.ObserveQuotaSnapshot(context.Background(), a.ID, "claude", nil, now.Add(time.Hour)) {
		t.Fatal("missing auth or empty headers reported a change")
	}
}

func TestObserveQuotaSnapshotCodexWeekly(t *testing.T) {
	now := time.Unix(1791700000, 0)
	m := NewManager(nil, nil, nil)
	if _, errRegister := m.Register(context.Background(), &Auth{ID: "codex", Provider: "codex"}); errRegister != nil {
		t.Fatal(errRegister)
	}
	headers := make(http.Header)
	headers.Set("X-Codex-Primary-Used-Percent", "4")
	headers.Set("X-Codex-Primary-Window-Minutes", "10080")
	headers.Set("X-Codex-Primary-Reset-At", "1792295858")
	headers.Set("X-Codex-Primary-Reset-After-Seconds", "537020")
	m.ObserveQuotaSnapshot(context.Background(), "codex", "codex", headers, now)
	a, _ := m.GetByID("codex")
	rank := usageRankFor(a, "", now, rescuePolicy{within: 7 * time.Hour * 24, headroom: 0.25})
	if rank.score != 0.04 || rank.weeklyReset.Unix() != 1792295858 || !rank.rescue {
		t.Fatalf("Codex weekly rank = %+v", rank)
	}
}

func TestObserveQuotaSnapshotUpdatesEveryModel(t *testing.T) {
	a, b := claudeUsageAuth("a", "0.2"), &Auth{ID: "b", Provider: "claude", Status: StatusActive}
	m := newUsageTestManager(t, &FillMostUsedSelector{}, a, b)
	for _, candidate := range []*Auth{a, b} {
		registry.GetGlobalRegistry().RegisterClient(candidate.ID, "claude", []*registry.ModelInfo{{ID: "usage-model"}, {ID: "other-usage-model"}})
	}
	m.syncScheduler()
	for _, model := range []string{"usage-model", "other-usage-model"} {
		picked, _, errPick := m.pickNext(context.Background(), "claude", model, cliproxyexecutor.Options{}, nil)
		if errPick != nil || picked.ID != a.ID {
			t.Fatalf("initial pick = %v, %v", picked, errPick)
		}
	}
	headers := make(http.Header)
	headers.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.9")
	if !m.ObserveQuotaSnapshot(context.Background(), b.ID, "claude", headers, time.Now()) {
		t.Fatal("unused account snapshot rejected")
	}
	for _, model := range []string{"usage-model", "other-usage-model"} {
		picked, _, errPick := m.pickNext(context.Background(), "claude", model, cliproxyexecutor.Options{}, nil)
		if errPick != nil || picked.ID != b.ID {
			t.Fatalf("refreshed pick = %v, %v; want %s", picked, errPick, b.ID)
		}
	}
}

// cooledModelState builds a model cooling on a quota 429 recorded at started
// with the given rejected Claude window.
func cooledModelState(window string, started time.Time) *ModelState {
	until := started.Add(time.Hour)
	return &ModelState{
		Status: StatusError, Unavailable: true, NextRetryAfter: until,
		LastError: &Error{HTTPStatus: http.StatusTooManyRequests},
		Quota: QuotaState{
			Exceeded: true, Reason: "quota", NextRecoverAt: until, BackoffLevel: 2,
			cooldownSignals:   map[string]string{"Anthropic-Ratelimit-Unified-" + window + "-Status": "rejected"},
			cooldownStartedAt: started,
		},
	}
}

func healthyClaudeHeaders() http.Header {
	headers := make(http.Header)
	headers.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.1")
	headers.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.4")
	return headers
}

// observeHealthy registers a, applies guard to the registered credential (which
// Register would otherwise normalize), and records a healthy Claude reading.
func observeHealthy(t *testing.T, a *Auth, guard ...func(*Auth)) *Auth {
	t.Helper()
	m := NewManager(nil, nil, nil)
	if _, errRegister := m.Register(context.Background(), a); errRegister != nil {
		t.Fatal(errRegister)
	}
	for _, apply := range guard {
		apply(m.auths[a.ID])
	}
	if !m.ObserveQuotaSnapshot(context.Background(), a.ID, "claude", healthyClaudeHeaders(), time.Now()) {
		t.Fatal("fresh snapshot rejected")
	}
	after, _ := m.GetByID(a.ID)
	return after
}

func TestObserveQuotaSnapshotReleaseGuards(t *testing.T) {
	future := time.Now().Add(time.Hour)
	for _, test := range []struct {
		name    string
		guard   func(*Auth)
		release bool
	}{
		{"no guard", func(*Auth) {}, true},
		{"unauthorized", func(a *Auth) {
			a.Status, a.Unavailable, a.NextRetryAfter = StatusError, true, time.Time{}
			a.LastError = &Error{HTTPStatus: http.StatusUnauthorized}
		}, false},
		{"disabled", func(a *Auth) { a.Disabled = true }, false},
		{"disabled status", func(a *Auth) { a.Status = StatusDisabled }, false},
		{"non-quota cooldown", func(a *Auth) { a.nonQuotaCooldownUntil = future }, false},
		{"non-auth credential retry", func(a *Auth) { a.nonAuthCredentialRetryAfter = future }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := time.Now().Add(-time.Minute)
			cooled := cooledModelState("5h", started)
			a := &Auth{
				ID: "guarded", Provider: "claude", Status: StatusError, Unavailable: true,
				NextRetryAfter: cooled.NextRetryAfter, Quota: cooled.Quota.Clone(),
				ModelStates: map[string]*ModelState{"model": cooled},
			}
			after := observeHealthy(t, a, test.guard)
			state := after.ModelStates["model"]
			if after.Quota.Exceeded == test.release || state.Quota.Exceeded == test.release || state.Unavailable == test.release {
				t.Fatalf("release = %v, auth quota = %+v, state = %+v", test.release, after.Quota, state)
			}
		})
	}
}

func TestObserveQuotaSnapshotReleasesModelsIndependently(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	nonQuota := cooledModelState("5h", started)
	nonQuota.nonQuotaCooldownUntil = started.Add(time.Hour)
	serverError := cooledModelState("5h", started)
	serverError.LastError = &Error{HTTPStatus: http.StatusInternalServerError}
	noError := cooledModelState("5h", started)
	noError.LastError = nil
	forced := cooledModelState("5h", started)
	forced.forceCooldownUntil, forced.quotaForceCooldownUntil = forced.NextRetryAfter, forced.NextRetryAfter
	a := &Auth{
		ID: "models", Provider: "claude", Status: StatusError,
		Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: started.Add(time.Hour), BackoffLevel: 2},
		ModelStates: map[string]*ModelState{
			"released": cooledModelState("5h", started),
			"fable":    cooledModelState("7d_oi", started),
			"newer":    cooledModelState("5h", time.Now().Add(time.Hour)),
			"nonquota": nonQuota,
			"error":    serverError,
			"noerror":  noError,
			"forced":   forced,
		},
	}
	after := observeHealthy(t, a)
	for _, model := range []string{"released", "noerror", "forced"} {
		state := after.ModelStates[model]
		if state.Unavailable || !state.NextRetryAfter.IsZero() || state.Quota.Exceeded || state.Quota.BackoffLevel != 0 ||
			!state.forceCooldownUntil.IsZero() || !state.quotaForceCooldownUntil.IsZero() {
			t.Fatalf("%s kept its cooldown: %+v", model, state)
		}
	}
	for _, model := range []string{"fable", "newer", "nonquota", "error"} {
		state := after.ModelStates[model]
		if !state.Unavailable || !state.NextRetryAfter.Equal(a.ModelStates[model].NextRetryAfter) || !state.Quota.Exceeded {
			t.Fatalf("%s lost its cooldown: %+v", model, state)
		}
	}
	if after.Unavailable || !after.Quota.Exceeded || after.Quota.Reason != "quota" {
		t.Fatalf("aggregate = %v %+v", after.Unavailable, after.Quota)
	}

	// With every cooled model released, the aggregate clears too.
	only := observeHealthy(t, &Auth{
		ID: "only", Provider: "claude", Status: StatusError, Unavailable: true,
		NextRetryAfter: started.Add(time.Hour),
		Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: started.Add(time.Hour)},
		ModelStates:    map[string]*ModelState{"released": cooledModelState("5h", started)},
	})
	if only.Unavailable || !only.NextRetryAfter.IsZero() || only.Quota.Exceeded || !only.Quota.NextRecoverAt.IsZero() {
		t.Fatalf("aggregate not cleared: %+v", only)
	}
}

func TestObserveQuotaSnapshotReinstatesShadow(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	wrapped := cooledModelState("5h", started)
	wrapped.Quota.Reason = "credential_quota"
	wrapped.credentialQuotaPropagated = true
	wrapped.LastError = &Error{HTTPStatus: http.StatusInternalServerError}
	wrapped.credentialQuotaShadow = cooledModelState("7d_oi", started)
	plain := cooledModelState("5h", started)
	plain.Quota.Reason = "credential_quota"
	plain.credentialQuotaPropagated = true
	after := observeHealthy(t, &Auth{
		ID: "wrapped", Provider: "claude", Status: StatusError, Unavailable: true,
		NextRetryAfter: plain.NextRetryAfter, Quota: plain.Quota.Clone(),
		ModelStates: map[string]*ModelState{"wrapped": wrapped, "plain": plain},
	})
	shadow := after.ModelStates["wrapped"]
	if !shadow.Unavailable || shadow.Quota.Reason != "quota" || shadow.credentialQuotaPropagated || shadow.credentialQuotaShadow != nil {
		t.Fatalf("independent cooldown not reinstated: %+v", shadow)
	}
	if state := after.ModelStates["plain"]; state.Unavailable || state.Quota.Exceeded || state.credentialQuotaPropagated {
		t.Fatalf("propagated cooldown kept: %+v", state)
	}
}

func TestQuotaCooldownReleaseAfter429(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	const model = "release-model"
	const sibling = "release-sibling"
	for _, test := range []struct {
		name            string
		model           string
		credentialScope bool
	}{
		{"credential", model, true},
		{"model", model, false},
		{"auth without model", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := t.Name()
			registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}, {ID: sibling}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			store := NewFileCooldownStateStore(t.TempDir())
			newManager := func() *Manager {
				m := NewManager(nil, &RoundRobinSelector{}, nil)
				m.SetCooldownStateStore(store)
				if _, errRegister := m.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "claude", Status: StatusActive}); errRegister != nil {
					t.Fatal(errRegister)
				}
				return m
			}
			quotaOf := func(m *Manager) QuotaState {
				a, _ := m.GetByID(id)
				if test.model != "" {
					return a.ModelStates[test.model].Quota
				}
				return a.Quota
			}
			fail := func(m *Manager, retryAfter time.Duration) {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeaders(ctx, http.Header{
					"Anthropic-Ratelimit-Unified-Status":    {"rejected"},
					"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
				})
				m.MarkResult(ctx, Result{
					AuthID: id, Provider: "claude", Model: test.model, CredentialScope: test.credentialScope,
					RetryAfter: &retryAfter, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate_limit_error"},
				})
			}

			m := newManager()
			fail(m, time.Hour)
			first := quotaOf(m)
			if first.cooldownStartedAt.IsZero() {
				t.Fatal("429 did not record the cooldown start")
			}
			between := time.Now()
			fail(m, 10*time.Second)
			second := quotaOf(m)
			if !second.NextRecoverAt.Equal(first.NextRecoverAt) || !second.cooldownStartedAt.After(between) {
				t.Fatalf("newer 429: recover %v -> %v, started %v", first.NextRecoverAt, second.NextRecoverAt, second.cooldownStartedAt)
			}

			restarted := newManager()
			if errRestore := restarted.RestoreCooldownStates(context.Background()); errRestore != nil {
				t.Fatal(errRestore)
			}
			if got := quotaOf(restarted).cooldownStartedAt; !got.Equal(second.cooldownStartedAt) {
				t.Fatalf("restored cooldown start = %v, want %v", got, second.cooldownStartedAt)
			}

			if !restarted.ObserveQuotaSnapshot(context.Background(), id, "claude", healthyClaudeHeaders(), time.Now()) {
				t.Fatal("fresh snapshot rejected")
			}
			a, _ := restarted.GetByID(id)
			for _, checked := range []string{model, sibling} {
				if blocked, _, _ := isAuthBlockedForModel(a, checked, time.Now()); blocked {
					t.Fatalf("%s still blocked: %+v %+v", checked, a.Quota, a.ModelStates[checked])
				}
				if _, errPick := restarted.scheduler.pickSingle(context.Background(), "claude", checked, cliproxyexecutor.Options{}, nil); errPick != nil {
					t.Fatalf("scheduler still blocks %s: %v", checked, errPick)
				}
			}
			records, errLoad := store.Load(context.Background())
			if errLoad != nil || len(records) != 0 {
				t.Fatalf("persisted cooldowns after release = %+v, %v", records, errLoad)
			}
		})
	}
}
