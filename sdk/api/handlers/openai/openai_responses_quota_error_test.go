package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type codexQuotaTestStatusErr struct {
	code             int
	msg              string
	retryAfter       *time.Duration
	credentialScoped bool
	headers          http.Header
}

func (e codexQuotaTestStatusErr) Error() string              { return e.msg }
func (e codexQuotaTestStatusErr) StatusCode() int            { return e.code }
func (e codexQuotaTestStatusErr) RetryAfter() *time.Duration { return e.retryAfter }
func (e codexQuotaTestStatusErr) IsCredentialScoped() bool   { return e.credentialScoped }
func (e codexQuotaTestStatusErr) Headers() http.Header {
	if e.headers == nil {
		return nil
	}
	return e.headers.Clone()
}

type codexQuotaTestExecutor struct {
	mu               sync.Mutex
	provider         string
	sessions         map[string]chan error
	onExecute        func(auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error)
	onExecuteStream  func(auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options, notifyDisconnect func(error)) (*coreexecutor.StreamResult, error)
	attemptedAuthIDs []string
}

func (e *codexQuotaTestExecutor) Identifier() string {
	if strings.TrimSpace(e.provider) != "" {
		return e.provider
	}
	return "codex"
}

func (e *codexQuotaTestExecutor) UpstreamDisconnectChan(sessionID string) <-chan error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sessions == nil {
		e.sessions = make(map[string]chan error)
	}
	ch, ok := e.sessions[sessionID]
	if !ok {
		ch = make(chan error, 1)
		e.sessions[sessionID] = ch
	}
	return ch
}

func (e *codexQuotaTestExecutor) notifyDisconnect(sessionID string, err error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	e.mu.Lock()
	ch := e.sessions[sessionID]
	e.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- err:
	default:
	}
}

func (e *codexQuotaTestExecutor) Execute(_ context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.mu.Lock()
	if auth != nil {
		e.attemptedAuthIDs = append(e.attemptedAuthIDs, auth.ID)
	}
	e.mu.Unlock()
	if e.onExecute != nil {
		return e.onExecute(auth, req, opts)
	}
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *codexQuotaTestExecutor) ExecuteStream(_ context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	if auth != nil {
		e.attemptedAuthIDs = append(e.attemptedAuthIDs, auth.ID)
	}
	e.mu.Unlock()
	sessionID, _ := opts.Metadata[coreexecutor.ExecutionSessionMetadataKey].(string)
	if e.onExecuteStream != nil {
		return e.onExecuteStream(auth, req, opts, func(err error) {
			e.notifyDisconnect(sessionID, err)
		})
	}
	return nil, errors.New("not implemented")
}

func (*codexQuotaTestExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (*codexQuotaTestExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (*codexQuotaTestExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

type codexQuotaHomeDispatcher struct {
	payload []byte
}

func (*codexQuotaHomeDispatcher) HeartbeatOK() bool { return true }

func (d *codexQuotaHomeDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return d.payload, nil
}

func (*codexQuotaHomeDispatcher) AbortAmbiguousDispatch() {}

func TestResponsesHTTPFormatsCodexModelCooldownAsUsageLimitWithoutRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const modelName = "codex-quota-http-cooldown-model"
	resetAt := time.Now().Add(3*time.Hour + 15*time.Minute).Truncate(time.Second)
	causeBody := fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"resets_in_seconds":11700}}`, resetAt.Unix())

	executor := &codexQuotaTestExecutor{provider: "codex"}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	auth := &coreauth.Auth{
		ID:       "codex-http-cooled-auth",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		ModelStates: map[string]*coreauth.ModelState{
			modelName: {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: resetAt,
				Quota: coreauth.QuotaState{
					Exceeded:      true,
					NextRecoverAt: resetAt,
					Reason:        "usage_limit_reached",
				},
				LastError: &coreauth.Error{
					HTTPStatus: http.StatusTooManyRequests,
					Message:    causeBody,
				},
			},
		},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: modelName}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.POST("/v1/responses", h.Responses)
	router.POST("/v1/responses/compact", h.Compact)
	router.POST("/backend-api/codex/responses", h.Responses)

	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "streaming responses",
			path: "/v1/responses",
			body: fmt.Sprintf(`{"model":%q,"input":"hi","stream":true}`, modelName),
		},
		{
			name: "non-streaming responses",
			path: "/v1/responses",
			body: fmt.Sprintf(`{"model":%q,"input":"hi","stream":false}`, modelName),
		},
		{
			name: "compact endpoint",
			path: "/v1/responses/compact",
			body: fmt.Sprintf(`{"model":%q,"input":"hi"}`, modelName),
		},
		{
			name: "backend-api codex path",
			path: "/backend-api/codex/responses",
			body: fmt.Sprintf(`{"model":%q,"input":"hi","stream":true}`, modelName),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", "codex_cli_rs/0.118.0")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429; body=%s", rec.Code, rec.Body.String())
			}
			if retryAfter := rec.Header().Get("Retry-After"); retryAfter != "" {
				t.Fatalf("Retry-After = %q, want empty so Codex does not sleep on multi-hour cooldown", retryAfter)
			}
			body := rec.Body.Bytes()
			if got := ojson.GetBytesNoCopy(body, "error.type").String(); got != "usage_limit_reached" {
				t.Fatalf("error.type = %q, want usage_limit_reached; body=%s", got, body)
			}
			if got := ojson.GetBytesNoCopy(body, "error.code").String(); got != "model_cooldown" {
				t.Fatalf("error.code = %q, want model_cooldown; body=%s", got, body)
			}
			if got := ojson.GetBytesNoCopy(body, "error.plan_type").String(); got != "plus" {
				t.Fatalf("error.plan_type = %q, want plus; body=%s", got, body)
			}
			if got := ojson.GetBytesNoCopy(body, "error.resets_at").Int(); got != resetAt.Unix() {
				t.Fatalf("error.resets_at = %d, want %d; body=%s", got, resetAt.Unix(), body)
			}
			if got := ojson.GetBytesNoCopy(body, "error.resets_in_seconds").Int(); got <= 0 {
				t.Fatalf("error.resets_in_seconds = %d, want > 0; body=%s", got, body)
			}
			if got := ojson.GetBytesNoCopy(body, "error.reset_time").String(); got == "" {
				t.Fatalf("error.reset_time is empty; body=%s", body)
			}
		})
	}
}

func TestResponsesHTTPPreservesRetryAfterForNonCodexCooldown(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const modelName = "non-codex-cooldown-model"
	resetAt := time.Now().Add(45 * time.Second).Truncate(time.Second)

	executor := &codexQuotaTestExecutor{provider: "gemini"}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	auth := &coreauth.Auth{
		ID:       "gemini-cooled-auth",
		Provider: "gemini",
		Status:   coreauth.StatusActive,
		ModelStates: map[string]*coreauth.ModelState{
			modelName: {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: resetAt,
				Quota: coreauth.QuotaState{
					Exceeded:      true,
					NextRecoverAt: resetAt,
				},
			},
		},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: modelName}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.POST("/v1/responses", h.Responses)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"hi","stream":false}`, modelName)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", rec.Code, rec.Body.String())
	}
	if retryAfter := rec.Header().Get("Retry-After"); retryAfter == "" {
		t.Fatalf("expected Retry-After header for non-Codex model_cooldown, got empty")
	}
	if got := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.type").String(); got == "usage_limit_reached" {
		t.Fatalf("non-Codex cooldown should not be rewritten to usage_limit_reached: %s", rec.Body.String())
	}
	if got := ojson.GetBytesNoCopy(rec.Body.Bytes(), "error.code").String(); got != "model_cooldown" {
		t.Fatalf("error.code = %q, want model_cooldown", got)
	}
}

func TestResponsesHTTPFormatsHomeCodexModelCooldownWithoutRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const modelName = "codex-home-cooldown-model"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	manager.PublishHomeDispatch(&codexQuotaHomeDispatcher{
		payload: []byte(`{"error":{"type":"model_cooldown","message":"All credentials for model codex-home-cooldown-model are cooling down","retry_after_ms":3600000}}`),
	}, executionregistry.New(), 1)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: "codex-home-auth", Provider: "codex", Status: coreauth.StatusActive}); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient("codex-home-auth", "codex", []*registry.ModelInfo{{ID: modelName}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient("codex-home-auth")
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.POST("/backend-api/codex/responses", h.Responses)

	req := httptest.NewRequest(http.MethodPost, "/backend-api/codex/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"hi","stream":true}`, modelName)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", rec.Code, rec.Body.String())
	}
	if retryAfter := rec.Header().Get("Retry-After"); retryAfter != "" {
		t.Fatalf("Retry-After = %q, want empty", retryAfter)
	}
	body := rec.Body.Bytes()
	if got := ojson.GetBytesNoCopy(body, "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached; body=%s", got, body)
	}
	if got := ojson.GetBytesNoCopy(body, "error.resets_at").Int(); got <= 0 {
		t.Fatalf("error.resets_at = %d, want > 0; body=%s", got, body)
	}
	if got := ojson.GetBytesNoCopy(body, "error.resets_in_seconds").Int(); got != 3600 {
		t.Fatalf("error.resets_in_seconds = %d, want 3600; body=%s", got, body)
	}
}

func TestResponsesWebsocketExposesCodexUsageLimitAndModelCooldownWithResetTime(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const modelName = "codex-ws-quota-model"
	resetIn := 2 * time.Hour
	resetAt := time.Now().Add(resetIn).Truncate(time.Second)
	usageLimitJSON := fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"resets_in_seconds":7200}}`, resetAt.Unix())

	executor := &codexQuotaTestExecutor{
		provider: "codex",
		onExecuteStream: func(_ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options, _ func(error)) (*coreexecutor.StreamResult, error) {
			d := resetIn
			return nil, codexQuotaTestStatusErr{
				code:             http.StatusTooManyRequests,
				msg:              usageLimitJSON,
				retryAfter:       &d,
				credentialScoped: true,
				headers:          http.Header{"Retry-After": []string{"7200"}},
			}
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	auth := &coreauth.Auth{
		ID:         "codex-ws-single-auth",
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"websockets": "true"},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: modelName}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
	dialAndRequest := func(t *testing.T) []byte {
		t.Helper()
		header := http.Header{"User-Agent": []string{"codex_cli_rs/0.118.0"}}
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, header)
		if err != nil {
			t.Fatalf("dial websocket: %v", err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

		reqPayload := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1"}]}`, modelName)
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(reqPayload)); errWrite != nil {
			t.Fatalf("write websocket request: %v", errWrite)
		}
		msgType, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("expected terminal error frame instead of silent disconnect: %v", errRead)
		}
		if msgType != websocket.TextMessage {
			t.Fatalf("msgType = %d, want TextMessage", msgType)
		}
		if _, extra, errExtra := conn.ReadMessage(); errExtra == nil {
			t.Fatalf("unexpected extra websocket frame after terminal error: %s", extra)
		}
		return payload
	}

	t.Run("turn 1 upstream usage_limit_reached exposes reset time without Retry-After", func(t *testing.T) {
		payload := dialAndRequest(t)
		if got := ojson.GetBytesNoCopy(payload, "type").String(); got != "error" {
			t.Fatalf("type = %q, want error; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "status").Int(); got != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429; payload=%s", got, payload)
		}
		if ojson.GetBytesNoCopy(payload, "headers.Retry-After").Exists() {
			t.Fatalf("headers.Retry-After must be omitted on usage_limit_reached frame: %s", payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("error.type = %q, want usage_limit_reached; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.plan_type").String(); got != "plus" {
			t.Fatalf("error.plan_type = %q, want plus; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.resets_at").Int(); got != resetAt.Unix() {
			t.Fatalf("error.resets_at = %d, want %d; payload=%s", got, resetAt.Unix(), payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.resets_in_seconds").Int(); got != 7200 {
			t.Fatalf("error.resets_in_seconds = %d, want 7200; payload=%s", got, payload)
		}
	})

	t.Run("turn 2 model_cooldown exposes usage_limit_reached with reset time", func(t *testing.T) {
		payload := dialAndRequest(t)
		if got := ojson.GetBytesNoCopy(payload, "type").String(); got != "error" {
			t.Fatalf("type = %q, want error; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "status").Int(); got != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429; payload=%s", got, payload)
		}
		if ojson.GetBytesNoCopy(payload, "headers.Retry-After").Exists() {
			t.Fatalf("headers.Retry-After must be omitted on cooldown frame: %s", payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.type").String(); got != "usage_limit_reached" {
			t.Fatalf("error.type = %q, want usage_limit_reached; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.code").String(); got != "model_cooldown" {
			t.Fatalf("error.code = %q, want model_cooldown; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.plan_type").String(); got != "plus" {
			t.Fatalf("error.plan_type = %q, want plus; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.resets_at").Int(); got <= time.Now().Unix() {
			t.Fatalf("error.resets_at = %d, want future timestamp; payload=%s", got, payload)
		}
		if got := ojson.GetBytesNoCopy(payload, "error.resets_in_seconds").Int(); got <= 0 {
			t.Fatalf("error.resets_in_seconds = %d, want > 0; payload=%s", got, payload)
		}
	})
}

func TestResponsesWebsocketBootstrapDisconnectDoesNotBreakMultiCredentialFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const modelName = "codex-ws-failover-model"
	resetIn := time.Hour
	selector := &orderedWebsocketSelector{order: []string{"codex-auth-1", "codex-auth-2"}}
	executor := &codexQuotaTestExecutor{
		provider: "codex",
		onExecuteStream: func(auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options, notifyDisconnect func(error)) (*coreexecutor.StreamResult, error) {
			if auth != nil && auth.ID == "codex-auth-1" {
				d := resetIn
				errQuota := codexQuotaTestStatusErr{
					code:             http.StatusTooManyRequests,
					msg:              `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":3600}}`,
					retryAfter:       &d,
					credentialScoped: true,
				}
				// Even if an upstream disconnect fires during bootstrap failover,
				// the downstream socket must stay open so codex-auth-2 can serve the turn.
				notifyDisconnect(errQuota)
				return nil, errQuota
			}
			chunks := make(chan coreexecutor.StreamChunk, 1)
			chunks <- coreexecutor.StreamChunk{
				Payload: []byte(`data: {"type":"response.completed","response":{"id":"resp-auth-2","status":"completed","output":[]}}` + "\n\n"),
			}
			close(chunks)
			return &coreexecutor.StreamResult{Chunks: chunks}, nil
		},
	}

	manager := coreauth.NewManager(nil, selector, nil)
	manager.RegisterExecutor(executor)
	for _, id := range []string{"codex-auth-1", "codex-auth-2"} {
		auth := &coreauth.Auth{
			ID:         id,
			Provider:   "codex",
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"websockets": "true"},
		}
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: modelName}})
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(auth.ID)
		})
	}

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewOpenAIResponsesAPIHandler(base)
	router := gin.New()
	router.GET("/v1/responses", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	reqPayload := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"msg-1"}]}`, modelName)
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(reqPayload)); errWrite != nil {
		t.Fatalf("write request: %v", errWrite)
	}
	_, payload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("failover to codex-auth-2 failed with read error: %v", errRead)
	}
	if got := ojson.GetBytesNoCopy(payload, "type").String(); got != wsEventTypeCompleted {
		t.Fatalf("type = %q, want %q; payload=%s", got, wsEventTypeCompleted, payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "response.id").String(); got != "resp-auth-2" {
		t.Fatalf("response.id = %q, want resp-auth-2; payload=%s", got, payload)
	}
}

func TestResponsesWebsocketExposesUpstreamDisconnectUsageLimitError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	executor := &websocketUpstreamDisconnectExecutor{provider: "codex", subscribed: make(chan string, 1)}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	h := NewOpenAIResponsesAPIHandler(base)

	router := gin.New()
	router.GET("/v1/responses/ws", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer func() { _ = conn.Close() }()

	var sessionID string
	select {
	case sessionID = <-executor.subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream disconnect subscription")
	}

	executor.TriggerDisconnect(sessionID, codexQuotaTestStatusErr{
		code:    http.StatusTooManyRequests,
		msg:     `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_at":1775008100,"resets_in_seconds":7200}}`,
		headers: http.Header{"Retry-After": []string{"7200"}},
	})

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	msgType, payload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("expected usage_limit_reached frame on disconnect, got %v", errRead)
	}
	if msgType != websocket.TextMessage {
		t.Fatalf("msgType = %d, want TextMessage", msgType)
	}
	if got := ojson.GetBytesNoCopy(payload, "type").String(); got != "error" {
		t.Fatalf("type = %q, want error; payload=%s", got, payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "status").Int(); got != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; payload=%s", got, payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached; payload=%s", got, payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "error.resets_at").Int(); got != 1775008100 {
		t.Fatalf("error.resets_at = %d, want 1775008100; payload=%s", got, payload)
	}
	if ojson.GetBytesNoCopy(payload, "headers.Retry-After").Exists() {
		t.Fatalf("headers.Retry-After must be stripped: %s", payload)
	}
}

func TestResponsesWebsocketStripsRetryAfterFromDataErrorUsageLimitPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = r

		data := make(chan []byte, 1)
		errCh := make(chan *interfaces.ErrorMessage)
		data <- []byte(`{"type":"error","status":429,"headers":{"Retry-After":"7200","X-Request-Id":"req-1"},"error":{"code":"usage_limit_reached","message":"The usage limit has been reached","resets_at":1775008100,"resets_in_seconds":7200}}`)
		close(data)
		close(errCh)

		_, _, _, _, _ = (*OpenAIResponsesAPIHandler)(nil).forwardResponsesWebsocket(
			ctx,
			newResponsesWebsocketWriter(conn),
			func(...interface{}) {},
			data,
			errCh,
			nil,
			"test-session",
		)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	_, payload, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read websocket payload: %v", errRead)
	}
	if got := ojson.GetBytesNoCopy(payload, "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached; payload=%s", got, payload)
	}
	if ojson.GetBytesNoCopy(payload, "headers.Retry-After").Exists() {
		t.Fatalf("headers.Retry-After must be stripped from data error payload: %s", payload)
	}
	if got := ojson.GetBytesNoCopy(payload, "headers.X-Request-Id").String(); got != "req-1" {
		t.Fatalf("non-Retry-After header X-Request-Id = %q, want req-1; payload=%s", got, payload)
	}
}
