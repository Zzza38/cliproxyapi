package executor

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCodexQuotaErrorCredentialScope(t *testing.T) {
	quota := `{"type":"usage_limit_reached","message":"You've hit your usage limit.","resets_in_seconds":3600}`
	for _, test := range []struct {
		name string
		path string
		body string
		want bool
	}{
		{name: "http usage limit", path: "http", body: `{"error":` + quota + `}`, want: true},
		{name: "http top-level usage limit", path: "http", body: quota, want: true},
		{name: "http usage limit without reset", path: "http", body: `{"error":{"type":"usage_limit_reached"}}`, want: true},
		{name: "sse error", path: "terminal", body: `{"type":"error","error":` + quota + `}`, want: true},
		{name: "sse response failed", path: "terminal", body: `{"type":"response.failed","response":{"error":` + quota + `}}`, want: true},
		{name: "websocket error", path: "websocket", body: `{"type":"error","status":429,"error":` + quota + `}`, want: true},
		{name: "websocket body error", path: "websocket", body: `{"type":"error","status":429,"body":{"error":` + quota + `}}`, want: true},
		{name: "model capacity", path: "http", body: `{"error":{"message":"Selected model is at capacity. Please try a different model."}}`},
		{name: "transient rate limit", path: "http", body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`},
		{name: "websocket connection limit", path: "websocket", body: `{"type":"error","status":429,"error":{"code":"websocket_connection_limit_reached"}}`},
		{name: "generic provider error", path: "generic", body: `{"error":` + quota + `}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var err error
			switch test.path {
			case "http":
				err = newCodexStatusErr(http.StatusTooManyRequests, []byte(test.body))
			case "terminal":
				terminalErr, _, ok := codexTerminalStreamErr([]byte(test.body))
				if !ok {
					t.Fatal("terminal error was not recognized")
				}
				err = terminalErr
			case "websocket":
				var ok bool
				err, ok = parseCodexWebsocketError([]byte(test.body))
				if !ok {
					t.Fatal("websocket error was not recognized")
				}
			default:
				err = statusErr{code: http.StatusTooManyRequests, msg: test.body}
			}
			var scoped interface{ IsCredentialScoped() bool }
			got := errors.As(err, &scoped) && scoped.IsCredentialScoped()
			if got != test.want {
				t.Errorf("credential scope = %t, want %t; actual error type %T", got, test.want, err)
			}
			if test.want && strings.Contains(test.body, "resets_in_seconds") {
				var retry interface{ RetryAfter() *time.Duration }
				if !errors.As(err, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != time.Hour {
					t.Errorf("real Codex quota error must preserve its one-hour reset: %v", err)
				}
			}
		})
	}
}

func TestCodexQuotaErrorModelLevelCooling(t *testing.T) {
	quota := `{"type":"usage_limit_reached","message":"You've hit your usage limit.","resets_in_seconds":3600}`
	for _, test := range []struct {
		name string
		path string
		body string
	}{
		{name: "http usage limit", path: "http", body: `{"error":` + quota + `}`},
		{name: "http top-level usage limit", path: "http", body: quota},
		{name: "http usage limit without reset", path: "http", body: `{"error":{"type":"usage_limit_reached"}}`},
		{name: "sse error", path: "terminal", body: `{"type":"error","error":` + quota + `}`},
		{name: "sse response failed", path: "terminal", body: `{"type":"response.failed","response":{"error":` + quota + `}}`},
		{name: "websocket error", path: "websocket", body: `{"type":"error","status":429,"error":` + quota + `}`},
		{name: "websocket body error", path: "websocket", body: `{"type":"error","status":429,"body":{"error":` + quota + `}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var err error
			switch test.path {
			case "http":
				err = newCodexStatusErrWithCooling(http.StatusTooManyRequests, []byte(test.body), true)
			case "terminal":
				terminalErr, _, ok := codexTerminalStreamErrWithCooling([]byte(test.body), true)
				if !ok {
					t.Fatal("terminal error was not recognized")
				}
				err = terminalErr
			case "websocket":
				var ok bool
				err, ok = parseCodexWebsocketErrorWithCooling([]byte(test.body), true)
				if !ok {
					t.Fatal("websocket error was not recognized")
				}
			}
			var scoped interface{ IsCredentialScoped() bool }
			if errors.As(err, &scoped) && scoped.IsCredentialScoped() {
				t.Errorf("expected credential scope = false for model-level cooling, got true; err = %v", err)
			}
			if strings.Contains(test.body, "resets_in_seconds") {
				var retry interface{ RetryAfter() *time.Duration }
				if !errors.As(err, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != time.Hour {
					t.Errorf("model-level quota error must still preserve its retry reset: %v", err)
				}
			}
		})
	}
}

func TestParseCodexRetryAfterQuotaLayouts(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, layout := range []string{"nested", "top-level"} {
		for _, test := range []struct {
			name string
			body string
			want time.Duration
		}{
			{name: "relative reset", body: `{"type":"usage_limit_reached","resets_in_seconds":3600}`, want: time.Hour},
			{name: "absolute reset wins", body: `{"type":"usage_limit_reached","resets_at":1700000300,"resets_in_seconds":1}`, want: 5 * time.Minute},
			{name: "expired absolute reset falls back", body: `{"type":"usage_limit_reached","resets_at":1699999940,"resets_in_seconds":77}`, want: 77 * time.Second},
			{name: "type matching agrees with quota classification", body: `{"type":" USAGE_LIMIT_REACHED ","resets_in_seconds":30}`, want: 30 * time.Second},
			{name: "missing reset", body: `{"type":"usage_limit_reached"}`},
			{name: "expired reset", body: `{"type":"usage_limit_reached","resets_at":1699999940}`},
			{name: "nonpositive reset", body: `{"type":"usage_limit_reached","resets_at":0,"resets_in_seconds":-1}`},
			{name: "transient limit", body: `{"type":"rate_limit_error","resets_in_seconds":30}`},
		} {
			t.Run(layout+"/"+test.name, func(t *testing.T) {
				body := []byte(test.body)
				if layout == "nested" {
					body = []byte(`{"error":` + test.body + `}`)
				}
				got := parseCodexRetryAfter(http.StatusTooManyRequests, body, now)
				if test.want == 0 {
					if got != nil {
						t.Fatalf("retryAfter = %v, want nil", *got)
					}
					return
				}
				if got == nil || *got != test.want {
					t.Fatalf("retryAfter = %v, want %v", got, test.want)
				}
			})
		}
	}
}

func TestParseCodexRetryAfter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	t.Run("resets_in_seconds", func(t *testing.T) {
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_in_seconds":123}}`)
		retryAfter := parseCodexRetryAfter(http.StatusTooManyRequests, body, now)
		if retryAfter == nil {
			t.Fatalf("expected retryAfter, got nil")
		}
		if *retryAfter != 123*time.Second {
			t.Fatalf("retryAfter = %v, want %v", *retryAfter, 123*time.Second)
		}
	})

	t.Run("prefers resets_at", func(t *testing.T) {
		resetAt := now.Add(5 * time.Minute).Unix()
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_at":` + itoa(resetAt) + `,"resets_in_seconds":1}}`)
		retryAfter := parseCodexRetryAfter(http.StatusTooManyRequests, body, now)
		if retryAfter == nil {
			t.Fatalf("expected retryAfter, got nil")
		}
		if *retryAfter != 5*time.Minute {
			t.Fatalf("retryAfter = %v, want %v", *retryAfter, 5*time.Minute)
		}
	})

	t.Run("fallback when resets_at is past", func(t *testing.T) {
		resetAt := now.Add(-1 * time.Minute).Unix()
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_at":` + itoa(resetAt) + `,"resets_in_seconds":77}}`)
		retryAfter := parseCodexRetryAfter(http.StatusTooManyRequests, body, now)
		if retryAfter == nil {
			t.Fatalf("expected retryAfter, got nil")
		}
		if *retryAfter != 77*time.Second {
			t.Fatalf("retryAfter = %v, want %v", *retryAfter, 77*time.Second)
		}
	})

	t.Run("non-429 status code", func(t *testing.T) {
		body := []byte(`{"error":{"type":"usage_limit_reached","resets_in_seconds":30}}`)
		if got := parseCodexRetryAfter(http.StatusBadRequest, body, now); got != nil {
			t.Fatalf("expected nil for non-429, got %v", *got)
		}
	})

	t.Run("non usage_limit_reached error type", func(t *testing.T) {
		body := []byte(`{"error":{"type":"server_error","resets_in_seconds":30}}`)
		if got := parseCodexRetryAfter(http.StatusTooManyRequests, body, now); got != nil {
			t.Fatalf("expected nil for non-usage_limit_reached, got %v", *got)
		}
	})
}

func TestNewCodexStatusErrTreatsCapacityAsRetryableRateLimit(t *testing.T) {
	body := []byte(`{"error":{"message":"Selected model is at capacity. Please try a different model."}}`)

	err := newCodexStatusErr(http.StatusBadRequest, body)

	if got := err.StatusCode(); got != http.StatusTooManyRequests {
		t.Fatalf("status code = %d, want %d", got, http.StatusTooManyRequests)
	}
	if err.RetryAfter() != nil {
		t.Fatalf("expected nil explicit retryAfter for capacity fallback, got %v", *err.RetryAfter())
	}
}

func TestNewCodexStatusErrTreatsUsageLimitAsRetryableRateLimit(t *testing.T) {
	body := []byte(`{"error":{"type":"usage_limit_reached","message":"You've hit your usage limit.","resets_in_seconds":120}}`)

	err := newCodexStatusErr(http.StatusBadRequest, body)

	if got := err.StatusCode(); got != http.StatusTooManyRequests {
		t.Fatalf("status code = %d, want %d", got, http.StatusTooManyRequests)
	}
	retryAfter := err.RetryAfter()
	if retryAfter == nil {
		t.Fatalf("expected retryAfter from usage_limit_reached, got nil")
	}
	if *retryAfter != 120*time.Second {
		t.Fatalf("retryAfter = %v, want %v", *retryAfter, 120*time.Second)
	}
}

func TestIsCodexUsageLimitError(t *testing.T) {
	tests := []struct {
		name string
		body []byte
		want bool
	}{
		{
			name: "nested usage_limit_reached",
			body: []byte(`{"error":{"type":"usage_limit_reached","resets_in_seconds":30}}`),
			want: true,
		},
		{
			name: "top-level usage_limit_reached",
			body: []byte(`{"type":"usage_limit_reached"}`),
			want: true,
		},
		{
			name: "transient rate limit is excluded",
			body: []byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`),
			want: false,
		},
		{
			name: "empty body",
			body: nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCodexUsageLimitError(tc.body); got != tc.want {
				t.Fatalf("isCodexUsageLimitError = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewCodexStatusErrClassifiesKnownCodexFailures(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       []byte
		wantStatus int
		wantType   string
		wantCode   string
	}{
		{
			name:       "context length status",
			statusCode: http.StatusRequestEntityTooLarge,
			body:       []byte(`{"error":{"message":"context length exceeded","type":"invalid_request_error","code":"context_length_exceeded"}}`),
			wantStatus: http.StatusRequestEntityTooLarge,
			wantType:   "invalid_request_error",
			wantCode:   "context_too_large",
		},
		{
			name:       "thinking signature",
			statusCode: http.StatusBadRequest,
			body:       []byte(`{"error":{"message":"Invalid signature in thinking block","type":"invalid_request_error","code":"invalid_request_error"}}`),
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "thinking_signature_invalid",
		},
		{
			name:       "previous response missing",
			statusCode: http.StatusBadRequest,
			body:       []byte(`{"error":{"message":"No response found for previous_response_id resp_123","type":"invalid_request_error","code":"previous_response_not_found"}}`),
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "previous_response_not_found",
		},
		{
			name:       "auth unavailable",
			statusCode: http.StatusUnauthorized,
			body:       []byte(`{"error":{"message":"invalid or expired token","type":"authentication_error","code":"invalid_api_key"}}`),
			wantStatus: http.StatusUnauthorized,
			wantType:   "authentication_error",
			wantCode:   "auth_unavailable",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := newCodexStatusErr(tc.statusCode, tc.body)

			if got := err.StatusCode(); got != tc.wantStatus {
				t.Fatalf("status code = %d, want %d", got, tc.wantStatus)
			}
			assertCodexErrorCode(t, err.Error(), tc.wantType, tc.wantCode)
		})
	}
}

func TestNewCodexStatusErrPreservesUnclassifiedErrors(t *testing.T) {
	body := []byte(`{"error":{"message":"documentation mentions too many tokens, but this is a billing configuration failure","type":"server_error","code":"billing_config_error"}}`)

	err := newCodexStatusErr(http.StatusBadGateway, body)

	if got := err.StatusCode(); got != http.StatusBadGateway {
		t.Fatalf("status code = %d, want %d", got, http.StatusBadGateway)
	}
	if got := err.Error(); got != string(body) {
		t.Fatalf("error body = %s, want original %s", got, string(body))
	}
}

func TestCodexUsageLimitHeaderEnrichmentAndAlternateLayouts(t *testing.T) {
	t.Run("http 429 with exhausted headers enriches missing reset metadata", func(t *testing.T) {
		headers := http.Header{
			"X-Codex-Primary-Used-Percent":        []string{"100"},
			"X-Codex-Primary-Reset-After-Seconds": []string{"7200"},
			"X-Codex-Plan-Type":                   []string{"plus"},
		}
		err := newCodexStatusErrWithHeadersAndCooling(
			http.StatusTooManyRequests,
			headers,
			[]byte(`{"error":{"type":"rate_limit_error","message":"Too many requests"}}`),
			false,
		)
		if err.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", err.StatusCode())
		}
		if !err.IsCredentialScoped() {
			t.Fatal("expected credential-scoped error for header-indicated usage limit")
		}
		if err.RetryAfter() == nil || *err.RetryAfter() < 7198*time.Second || *err.RetryAfter() > 7202*time.Second {
			t.Fatalf("retryAfter = %v, want ~2h", err.RetryAfter())
		}
		var payload struct {
			Error struct {
				Type            string `json:"type"`
				PlanType        string `json:"plan_type"`
				ResetsAt        int64  `json:"resets_at"`
				ResetsInSeconds int64  `json:"resets_in_seconds"`
			} `json:"error"`
		}
		if errUnmarshal := json.Unmarshal([]byte(err.Error()), &payload); errUnmarshal != nil {
			t.Fatalf("unmarshal enriched body: %v (body=%s)", errUnmarshal, err.Error())
		}
		if payload.Error.Type != "usage_limit_reached" {
			t.Fatalf("error.type = %q, want usage_limit_reached", payload.Error.Type)
		}
		if payload.Error.PlanType != "plus" {
			t.Fatalf("error.plan_type = %q, want plus", payload.Error.PlanType)
		}
		if payload.Error.ResetsAt <= 0 || payload.Error.ResetsInSeconds != 7200 {
			t.Fatalf("unexpected reset fields: %+v", payload.Error)
		}
	})

	t.Run("websocket 429 error frame with only X-Codex quota headers enriches body and cooldown", func(t *testing.T) {
		frame := []byte(`{
			"type":"error",
			"status_code":429,
			"headers":{
				"X-Codex-Primary-Used-Percent":"100",
				"X-Codex-Primary-Reset-After-Seconds":"437380",
				"X-Codex-Plan-Type":"pro"
			}
		}`)
		wsErr, ok := parseCodexWebsocketErrorWithCooling(frame, false)
		if !ok || wsErr == nil {
			t.Fatalf("parseCodexWebsocketErrorWithCooling = (%v, %t), want error", wsErr, ok)
		}
		var scoped interface{ IsCredentialScoped() bool }
		if !errors.As(wsErr, &scoped) || !scoped.IsCredentialScoped() {
			t.Fatalf("expected credential-scoped websocket quota error, got %T", wsErr)
		}
		var retry interface{ RetryAfter() *time.Duration }
		if !errors.As(wsErr, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != 437380*time.Second {
			t.Fatalf("retryAfter = %v, want 437380s", retry.RetryAfter())
		}
		var payload struct {
			Error struct {
				Type            string `json:"type"`
				PlanType        string `json:"plan_type"`
				ResetsAt        int64  `json:"resets_at"`
				ResetsInSeconds int64  `json:"resets_in_seconds"`
			} `json:"error"`
		}
		if errUnmarshal := json.Unmarshal([]byte(wsErr.Error()), &payload); errUnmarshal != nil {
			t.Fatalf("unmarshal websocket error: %v (body=%s)", errUnmarshal, wsErr.Error())
		}
		if payload.Error.Type != "usage_limit_reached" || payload.Error.PlanType != "pro" || payload.Error.ResetsInSeconds != 437380 || payload.Error.ResetsAt <= 0 {
			t.Fatalf("unexpected enriched websocket error: %+v", payload.Error)
		}
	})

	t.Run("usage_not_included and detail layouts are recognized", func(t *testing.T) {
		now := time.Unix(1_775_000_000, 0)
		for _, body := range []string{
			`{"error":{"type":"usage_not_included","resets_in_seconds":1800}}`,
			`{"error":{"code":"usage_limit_reached","resets_in_seconds":1800}}`,
			`{"detail":{"type":"usage_limit_reached","resets_in_seconds":1800}}`,
		} {
			if !isCodexUsageLimitError([]byte(body)) {
				t.Fatalf("isCodexUsageLimitError(%s) = false, want true", body)
			}
			got := parseCodexRetryAfter(http.StatusTooManyRequests, []byte(body), now)
			if got == nil || *got != 30*time.Minute {
				t.Fatalf("parseCodexRetryAfter(%s) = %v, want 30m", body, got)
			}
		}
	})
}

func assertCodexErrorCode(t *testing.T, raw string, wantType string, wantCode string) {
	t.Helper()

	var payload struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("error body is not valid JSON: %v; body=%s", err, raw)
	}
	if payload.Error.Type != wantType {
		t.Fatalf("error.type = %q, want %q; body=%s", payload.Error.Type, wantType, raw)
	}
	if payload.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q; body=%s", payload.Error.Code, wantCode, raw)
	}
}

func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}
