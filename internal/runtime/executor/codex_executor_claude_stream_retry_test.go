package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexClaudeStreamRetriesServerErrorOnce(t *testing.T) {
	const (
		retryableError = `{"type":"error","sequence_number":9,"error":{"type":"server_error","code":"server_error","message":"An error occurred. You can retry your request."}}`
		thinkingStart  = `{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":""}}`
		thinkingDelta  = `{"type":"response.reasoning_summary_text.delta","delta":"discarded first attempt"}`
		toolStart      = `{"type":"response.output_item.added","item":{"id":"search_1","type":"web_search_call","status":"in_progress"},"output_index":0}`
	)
	tests := []struct {
		name         string
		commitEvent  string
		retryFails   bool
		wantAttempts int32
	}{
		{name: "recovers after thinking", wantAttempts: 2},
		{name: "returns the second error", retryFails: true, wantAttempts: 2},
		{name: "text commits the stream", commitEvent: codexOutputDeltaEvent, wantAttempts: 1},
		{name: "tool activity commits the stream", commitEvent: toolStart, wantAttempts: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempt := attempts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				events := []string{codexCreatedEvent}
				if attempt == 1 || tc.retryFails {
					events = append(events, thinkingStart, thinkingDelta)
					if tc.commitEvent != "" {
						events = append(events, tc.commitEvent)
					}
					events = append(events, retryableError)
				} else {
					events = append(events, codexOutputAddedEvent, codexOutputDeltaEvent, codexCompletedEventBody)
				}
				for _, event := range events {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
				}
			}))
			defer server.Close()

			req, opts := codexTestRequest()
			req.Payload = []byte(`{"model":"gpt-5.6-terra","messages":[{"role":"user","content":"hello"}]}`)
			opts.SourceFormat = sdktranslator.FormatClaude
			result, err := NewCodexExecutor(codexBufferingConfig(true)).ExecuteStream(context.Background(), codexTestAuth(server.URL), req, opts)
			if tc.retryFails {
				var scoped cliproxyexecutor.RequestScopedError
				if result != nil || !errors.As(err, &scoped) || !scoped.IsRequestScoped() {
					t.Fatalf("expected request-scoped final error, got result=%v err=%v", result, err)
				}
				if status := statusCodeFromTestError(t, err); status != http.StatusBadGateway {
					t.Fatalf("status = %d, want %d", status, http.StatusBadGateway)
				}
			} else {
				if err != nil || result == nil {
					t.Fatalf("expected stream result, got result=%v err=%v", result, err)
				}
				payload, streamErr := drainChunks(result)
				if tc.commitEvent != "" {
					if streamErr == nil {
						t.Fatal("expected in-stream error after committing")
					}
				} else if streamErr != nil || !strings.Contains(payload, "message_stop") || strings.Contains(payload, "discarded first attempt") {
					t.Fatalf("unexpected downstream stream: %s, error: %v", payload, streamErr)
				}
			}
			if got := attempts.Load(); got != tc.wantAttempts {
				t.Fatalf("upstream request count = %d, want %d", got, tc.wantAttempts)
			}
		})
	}
}
