package cliproxy

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	executor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type claudeDiscoveryExecutor struct {
	mockBatchTestExecutor
	calls atomic.Int32
	list  func(*coreauth.Auth, *http.Request) *http.Response
}

func (e *claudeDiscoveryExecutor) HttpRequest(_ context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	e.calls.Add(1)
	return e.list(auth, req), nil
}

func (e *claudeDiscoveryExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, req executor.Request, _ executor.Options) (executor.Response, error) {
	return executor.Response{Payload: []byte(req.Model)}, nil
}

const claudeDiscoveryResponse = `{"data":[
    {"id":"claude-opus-99-1","lifecycle":"active","created_at":"2099-01-10T00:00:00Z","display_name":"Claude Opus 99.1","max_input_tokens":1000000,"max_tokens":128000,
    "capabilities":{"image_input":{"supported":true},"server_tools":{"web_search":{"supported":true}},"effort":{"low":{"supported":true},"high":{"supported":true}},"thinking":{"types":{"adaptive":{"supported":true},"disabled":{"supported":false}}}}},
    {"id":"claude-opus-99-2","lifecycle":"active","created_at":"2099-01-11T00:00:00Z"},
    {"id":"claude-opus-99-3","lifecycle":"retired","created_at":"2099-01-10T00:00:00Z"},
    {"id":"claude-opus-3-1","lifecycle":"active","created_at":"2024-01-10T00:00:00Z"}
]}`

func TestClaudeDiscoveryRoutesFirstMissThroughScheduler(t *testing.T) {
	ctx := t.Context()
	cfg := &config.Config{OAuthExcludedModels: map[string][]string{"claude": {"claude-opus-99-2"}}}
	cfg.ForceModelPrefix = true
	manager := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: cfg, coreManager: manager}
	e := &claudeDiscoveryExecutor{mockBatchTestExecutor: mockBatchTestExecutor{provider: "claude"}}
	e.list = func(a *coreauth.Auth, req *http.Request) *http.Response {
		if a.ID != t.Name() || req.Method != http.MethodGet || req.URL.String() != "https://api.anthropic.com/v1/models?limit=100" || req.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" || req.Body != nil {
			t.Fatalf("unexpected discovery request for %q: %v", a.ID, req)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(claudeDiscoveryResponse))}
	}
	manager.RegisterExecutor(e)
	a, err := manager.Register(ctx, &coreauth.Auth{ID: t.Name(), Provider: "claude", Prefix: "tenant", Attributes: map[string]string{"auth_kind": "oauth"}})
	if err != nil {
		t.Fatal(err)
	}
	reg := GlobalModelRegistry()
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	s.registerModelsForAuth(ctx, a)
	manager.RefreshSchedulerEntry(a.ID)
	h := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	h.DiscoverModel = s.discoverClaudeModels
	const id = "tenant/claude-opus-99-1"
	for _, bad := range []string{"claude-opus-99-1", "other/claude-opus-99-1", "tenant/claude-unknown", "tenant/gpt-9"} {
		if _, _, msg := h.ExecuteCountWithAuthManager(ctx, "claude", bad, nil, ""); msg == nil || msg.StatusCode != 400 {
			t.Fatalf("expected rejection for %q, got %+v", bad, msg)
		}
	}
	if e.calls.Load() != 0 {
		t.Fatal("unrelated or unscoped request triggered discovery")
	}
	for range 2 {
		body, _, msg := h.ExecuteCountWithAuthManager(ctx, "claude", id+"(high)", []byte(`{"messages":[]}`), "")
		if msg != nil || string(body) != "claude-opus-99-1(high)" {
			t.Fatalf("count returned %q, error %+v", body, msg)
		}
		s.registerModelsForAuth(ctx, a)
	}
	info := registry.LookupModelInfo(id, "claude")
	if info == nil || info.ContextLength != 1000000 || info.MaxCompletionTokens != 128000 || info.Thinking == nil || info.Thinking.ZeroAllowed || !slices.Equal(info.Thinking.Levels, []string{"low", "high"}) || info.NativeCapabilities == nil || info.NativeCapabilities.WebSearch == nil || !*info.NativeCapabilities.WebSearch {
		t.Fatalf("unexpected model capabilities: %+v", info)
	}
	for _, bad := range []string{"claude-opus-99-1", "tenant/claude-opus-99-2", "tenant/claude-opus-99-3", "tenant/claude-opus-3-1", "tenant/claude-opus-99-4"} {
		if _, _, msg := h.ExecuteCountWithAuthManager(ctx, "claude", bad, nil, ""); msg == nil || msg.StatusCode != 400 {
			t.Fatalf("expected rejection for %q, got %+v", bad, msg)
		}
	}
	if e.calls.Load() != 1 {
		t.Fatalf("got %d model requests, want 1", e.calls.Load())
	}
}

func TestClaudeDiscoverySkipsRestrictedAccounts(t *testing.T) {
	cfg := &config.Config{ClaudeKey: []config.ClaudeKey{{APIKey: "restricted", Models: []internalconfig.ClaudeModel{{Name: "claude-opus-5-5"}}}}}
	manager := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: cfg, coreManager: manager}
	e := &claudeDiscoveryExecutor{mockBatchTestExecutor: mockBatchTestExecutor{provider: "claude"}}
	e.list = func(*coreauth.Auth, *http.Request) *http.Response { t.Fatal("unexpected catalog request"); return nil }
	manager.RegisterExecutor(e)
	for _, a := range []*coreauth.Auth{
		{ID: "disabled", Provider: "claude", Disabled: true, Attributes: map[string]string{"auth_kind": "oauth"}},
		{ID: "third-party", Provider: "claude", Attributes: map[string]string{"api_key": "custom", "base_url": "https://example.org"}},
		{ID: "allowlist", Provider: "claude", Attributes: map[string]string{"api_key": "restricted"}},
	} {
		if _, err := manager.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	s.discoverClaudeModels(t.Context(), "claude-opus-99-1")
}

func TestClaudeDiscoveryRejectsRemovedCredential(t *testing.T) {
	ctx := t.Context()
	manager := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: &config.Config{}, coreManager: manager}
	e := &claudeDiscoveryExecutor{mockBatchTestExecutor: mockBatchTestExecutor{provider: "claude"}}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	e.list = func(*coreauth.Auth, *http.Request) *http.Response {
		close(started)
		<-release
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(claudeDiscoveryResponse))}
	}
	manager.RegisterExecutor(e)
	a, err := manager.Register(ctx, &coreauth.Auth{ID: t.Name(), Provider: "claude", Attributes: map[string]string{"api_key": "test"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
	s.registerModelsForAuth(ctx, a)
	go func() {
		defer close(done)
		s.discoverClaudeModels(ctx, "claude-opus-99-1")
	}()
	<-started
	s.applyCoreAuthRemoval(ctx, a.ID)
	close(release)
	<-done
	if len(GlobalModelRegistry().GetModelsForClient(a.ID)) != 0 {
		t.Fatal("late discovery restored a removed credential")
	}
}
