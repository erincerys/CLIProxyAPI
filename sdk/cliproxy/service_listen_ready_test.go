package cliproxy

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const listenReadyWait = 5 * time.Second

// listenReadyRun drives Service.Run with a watcher whose barrier only the test can complete.
type listenReadyRun struct {
	service  *Service
	addr     string
	barriers chan chan struct{}
	before   chan struct{}
	cancel   context.CancelFunc
	result   chan error
}

// startListenReadyRun runs a service with one enabled account that has no models,
// or with no accounts when withAccount is false.
func startListenReadyRun(t *testing.T, name string, withAccount bool) *listenReadyRun {
	t.Helper()
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("failed to listen: %v", errListen)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if errClose := listener.Close(); errClose != nil {
		t.Fatalf("failed to close listener: %v", errClose)
	}

	authDir := t.TempDir()
	configPath := filepath.Join(authDir, "config.yaml")
	if errWrite := os.WriteFile(configPath, []byte("{}"), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	cfg := &config.Config{Host: "127.0.0.1", Port: port, AuthDir: authDir}
	if withAccount {
		cfg.OpenAICompatibility = []config.OpenAICompatibility{{
			Name:          name,
			BaseURL:       "https://compat.example.com/v1",
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "sk-" + name}},
		}}
	}

	run := &listenReadyRun{
		addr:     net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		barriers: make(chan chan struct{}, 1),
		before:   make(chan struct{}),
		result:   make(chan error, 1),
	}
	service, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(configPath).
		WithHooks(Hooks{OnBeforeStart: func(*config.Config) { close(run.before) }}).
		WithWatcherFactory(func(string, string, func(*config.Config)) (*WatcherWrapper, error) {
			return &WatcherWrapper{
				enqueueBarrier: func(done chan struct{}) bool {
					run.barriers <- done
					return true
				},
			}, nil
		}).
		Build()
	if errBuild != nil {
		t.Fatalf("Build() failed: %v", errBuild)
	}
	run.service = service

	ctx, cancel := context.WithCancel(context.Background())
	run.cancel = cancel
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		run.result <- service.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(listenReadyWait):
			t.Errorf("timed out waiting for Run to exit")
		}
		for _, auth := range service.coreManager.List() {
			internalregistry.GetGlobalRegistry().UnregisterClient(auth.ID)
		}
	})
	return run
}

func (r *listenReadyRun) waitForBarrier(t *testing.T) chan struct{} {
	t.Helper()
	select {
	case done := <-r.barriers:
		return done
	case errRun := <-r.result:
		t.Fatalf("Run returned before enqueueing a barrier: %v", errRun)
	case <-time.After(listenReadyWait):
		t.Fatal("timed out waiting for the startup barrier")
	}
	return nil
}

func (r *listenReadyRun) dial() error {
	conn, errDial := net.DialTimeout("tcp", r.addr, time.Second)
	if errDial != nil {
		return errDial
	}
	return conn.Close()
}

func (r *listenReadyRun) waitForListener(t *testing.T) {
	t.Helper()
	deadline := time.After(listenReadyWait)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for r.dial() != nil {
		select {
		case errRun := <-r.result:
			t.Fatalf("Run returned before listening: %v", errRun)
		case <-deadline:
			t.Fatalf("timed out waiting for listener on %s", r.addr)
		case <-tick.C:
		}
	}
}

func setStartupReadinessTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := startupReadinessTimeout
	startupReadinessTimeout = timeout
	// Registered before the Run cleanup, so it restores only after Run has exited.
	t.Cleanup(func() { startupReadinessTimeout = previous })
}

func TestWaitForAuthQueueReady_BlocksUntilBarrier(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	authDir := t.TempDir()
	wrapper, errWatcher := defaultWatcherFactory(filepath.Join(authDir, "config.yaml"), authDir, nil)
	if errWatcher != nil {
		t.Fatalf("create watcher: %v", errWatcher)
	}
	defer func() {
		if errStop := wrapper.Stop(); errStop != nil {
			t.Errorf("stop watcher: %v", errStop)
		}
	}()

	service := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	service.setWatcher(wrapper)
	service.ensureAuthUpdateQueue(ctx)
	wrapper.SetAuthUpdateQueue(service.authUpdates)

	authID := "listen-ready-blocked"
	t.Cleanup(func() { internalregistry.GetGlobalRegistry().UnregisterClient(authID) })

	service.authUpdateMu.Lock()
	unlock := func() { service.authUpdateMu.Unlock() }
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	if !wrapper.DispatchRuntimeAuthUpdate(watcher.AuthUpdate{
		Action: watcher.AuthUpdateActionAdd,
		ID:     authID,
		Auth:   &coreauth.Auth{ID: authID, Provider: "codex", Status: coreauth.StatusActive},
	}) {
		t.Fatal("expected the watcher to accept the auth update")
	}

	result := make(chan error, 1)
	go func() { result <- service.waitForAuthQueueReady(ctx, listenReadyWait) }()

	select {
	case errReady := <-result:
		t.Fatalf("returned before the queued update was applied: %v", errReady)
	case <-time.After(100 * time.Millisecond):
	}

	unlock()
	unlock = nil

	select {
	case errReady := <-result:
		if errReady != nil {
			t.Fatalf("waitForAuthQueueReady() = %v, want nil", errReady)
		}
	case <-time.After(listenReadyWait):
		t.Fatal("timed out waiting for the barrier")
	}
	if _, ok := service.coreManager.GetByID(authID); !ok {
		t.Fatal("expected the queued update to be applied before the barrier completed")
	}
}

func TestWaitForAuthQueueReady_Timeout(t *testing.T) {
	setStartupReadinessTimeout(t, 50*time.Millisecond)

	// No consumer drains this queue, so the barrier never completes.
	stalled := &Service{authUpdates: make(chan watcher.AuthUpdate, 1)}
	errReady := stalled.waitForAuthQueueReady(context.Background(), startupReadinessTimeout)
	if !errors.Is(errReady, context.DeadlineExceeded) {
		t.Fatalf("waitForAuthQueueReady() = %v, want %v", errReady, context.DeadlineExceeded)
	}

	previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
	hook := logtest.NewGlobal()

	run := startListenReadyRun(t, "listen-ready-timeout", true)
	run.waitForBarrier(t)
	run.waitForListener(t)

	want := "startup readiness timed out after 50ms with 1 enabled account(s) not ready; listening anyway"
	warnings := 0
	for _, entry := range hook.AllEntries() {
		if !strings.HasPrefix(entry.Message, "startup readiness timed out") {
			continue
		}
		warnings++
		if entry.Level != log.WarnLevel || entry.Message != want {
			t.Errorf("log entry = %s %q, want warning %q", entry.Level, entry.Message, want)
		}
	}
	if warnings != 1 {
		t.Fatalf("readiness warnings = %d, want 1", warnings)
	}
}

func TestWaitForAuthQueueReady_NoEnabledAccounts(t *testing.T) {
	setStartupReadinessTimeout(t, time.Hour)

	run := startListenReadyRun(t, "listen-ready-empty", false)
	run.waitForListener(t)

	select {
	case <-run.barriers:
		t.Fatal("expected no barrier without enabled accounts")
	default:
	}
}

func TestWaitForAuthQueueReady_Cancel(t *testing.T) {
	setStartupReadinessTimeout(t, time.Hour)

	run := startListenReadyRun(t, "listen-ready-cancel", true)
	run.waitForBarrier(t)
	run.cancel()

	select {
	case errRun := <-run.result:
		if !errors.Is(errRun, context.Canceled) {
			t.Fatalf("Run() = %v, want %v", errRun, context.Canceled)
		}
	case <-time.After(listenReadyWait):
		t.Fatal("timed out waiting for Run to return after cancel")
	}
	select {
	case <-run.before:
		t.Fatal("startup reached the listener step after cancel")
	default:
	}
	if run.dial() == nil {
		t.Fatalf("expected no listener on %s", run.addr)
	}
}

func TestServiceRun_ListensAfterWatcherReady(t *testing.T) {
	setStartupReadinessTimeout(t, time.Hour)

	run := startListenReadyRun(t, "listen-ready-order", true)
	done := run.waitForBarrier(t)
	if run.dial() == nil {
		t.Fatalf("listener on %s opened before the barrier completed", run.addr)
	}

	close(done)
	run.waitForListener(t)
}
