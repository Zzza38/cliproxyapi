package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// isResponsesQuotaExhaustedError reports whether errMsg represents an exhausted
// usage-limit or all-credentials model-cooldown failure where reconnecting cannot
// recover and the client must be told when usage resets.
func isResponsesQuotaExhaustedError(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil || errMsg.Error == nil {
		return false
	}
	if coreauth.IsModelCooldownError(errMsg.Error) {
		return true
	}
	if responsesWebsocketErrorStatus(errMsg) != http.StatusTooManyRequests {
		return false
	}
	return hasCodexUsageLimitErrorPayload(errMsg.Error)
}

func isCodexUsageLimitType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "usage_limit_reached", "usage_not_included", "insufficient_quota":
		return true
	default:
		return false
	}
}

func codexUsageLimitJSONPayload(err error) string {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		raw := strings.TrimSpace(cur.Error())
		if raw == "" || !json.Valid([]byte(raw)) {
			continue
		}
		for _, path := range []string{
			"error.type",
			"error.code",
			"type",
			"code",
			"detail.type",
			"detail.code",
			"body.error.type",
			"body.error.code",
			"response.error.type",
			"response.error.code",
		} {
			if isCodexUsageLimitType(ojson.Get(raw, path).String()) {
				return raw
			}
		}
	}
	return ""
}

func hasCodexUsageLimitErrorPayload(err error) bool {
	return codexUsageLimitJSONPayload(err) != ""
}

func isCodexQuotaCooldownTarget(c *gin.Context, modelName string, info coreauth.CooldownInfo) bool {
	if strings.EqualFold(strings.TrimSpace(info.Provider), "codex") {
		return true
	}
	if hasCodexUsageLimitErrorPayload(info.Cause) {
		return true
	}
	if isCodexResponsesClientRequest(c) {
		return true
	}
	if c != nil && c.Request != nil {
		if c.Request.URL != nil && strings.HasPrefix(strings.ToLower(c.Request.URL.Path), "/backend-api/codex/") {
			return true
		}
		ua := strings.ToLower(strings.TrimSpace(c.GetHeader("User-Agent")))
		if strings.HasPrefix(ua, "codex") {
			return true
		}
		originator := strings.ToLower(strings.TrimSpace(c.GetHeader("Originator")))
		if strings.HasPrefix(originator, "codex") {
			return true
		}
	}
	targetModel := strings.TrimSpace(info.Model)
	if targetModel == "" {
		targetModel = strings.TrimSpace(modelName)
	}
	provider := strings.TrimSpace(info.Provider)
	if (provider == "" || strings.EqualFold(provider, "mixed")) && targetModel != "" {
		for _, p := range registry.GetGlobalRegistry().GetModelProviders(targetModel) {
			if strings.EqualFold(strings.TrimSpace(p), "codex") {
				return true
			}
		}
	}
	return false
}

func extractCodexPlanType(err error) string {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		raw := strings.TrimSpace(cur.Error())
		if raw == "" || !json.Valid([]byte(raw)) {
			continue
		}
		for _, path := range []string{"error.plan_type", "plan_type", "body.error.plan_type", "detail.plan_type"} {
			if value := strings.TrimSpace(ojson.Get(raw, path).String()); value != "" {
				return value
			}
		}
	}
	return ""
}

// sanitizeCodexQuotaWebsocketPayload ensures a raw websocket `type: "error"`
// usage-limit payload carries a canonical error.type and omits Retry-After
// headers that would make Codex clients sleep instead of displaying reset time.
func sanitizeCodexQuotaWebsocketPayload(payload []byte) []byte {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return payload
	}
	out := trimmed
	if headers := ojson.GetBytesNoCopy(out, "headers"); headers.IsObject() {
		var keysToDelete []string
		headers.ForEach(func(key, _ ojson.Result) bool {
			if strings.EqualFold(strings.TrimSpace(key.String()), "Retry-After") {
				keysToDelete = append(keysToDelete, key.String())
			}
			return true
		})
		for _, key := range keysToDelete {
			escaped := strings.ReplaceAll(strings.ReplaceAll(key, `\`, `\\`), ".", `\.`)
			if updated, errDel := ojson.DeleteBytes(out, "headers."+escaped); errDel == nil {
				out = updated
			}
		}
		if remaining := ojson.GetBytesNoCopy(out, "headers"); remaining.IsObject() && len(remaining.Map()) == 0 {
			if updated, errDel := ojson.DeleteBytes(out, "headers"); errDel == nil {
				out = updated
			}
		}
	}
	if errObj := ojson.GetBytesNoCopy(out, "error"); errObj.IsObject() {
		if strings.TrimSpace(errObj.Get("type").String()) == "" {
			if code := strings.TrimSpace(errObj.Get("code").String()); isCodexUsageLimitType(code) {
				if updated, errSet := ojson.SetBytes(out, "error.type", strings.ToLower(code)); errSet == nil {
					out = updated
				}
			}
		}
	}
	return out
}

func stripCodexQuotaResponseHeaders(headers http.Header) http.Header {
	if len(headers) == 0 {
		return nil
	}
	cloned := make(http.Header, len(headers))
	for key, values := range headers {
		if strings.EqualFold(key, "Retry-After") || strings.EqualFold(key, "Content-Type") {
			continue
		}
		if len(values) == 0 {
			continue
		}
		cloned[key] = append([]string(nil), values...)
	}
	if len(cloned) == 0 {
		return nil
	}
	return cloned
}

// formatResponsesCodexQuotaError converts Codex model-cooldown errors into the
// structured usage_limit_reached format expected by Codex clients (including
// resets_at and resets_in_seconds) and strips Retry-After so clients do not
// sleep indefinitely on multi-hour cooldown headers instead of reporting reset time.
func formatResponsesCodexQuotaError(c *gin.Context, modelName string, errMsg *interfaces.ErrorMessage) (*interfaces.ErrorMessage, bool) {
	if errMsg == nil || errMsg.DirectResponse || errMsg.Error == nil {
		return nil, false
	}

	if info, ok := coreauth.ExtractCooldownInfo(errMsg.Error); ok {
		if !isCodexQuotaCooldownTarget(c, modelName, info) {
			return nil, false
		}
		model := strings.TrimSpace(info.Model)
		if model == "" {
			model = strings.TrimSpace(modelName)
		}
		message := ""
		if rawErr := strings.TrimSpace(errMsg.Error.Error()); rawErr != "" && json.Valid([]byte(rawErr)) {
			message = strings.TrimSpace(ojson.Get(rawErr, "error.message").String())
		}
		if message == "" {
			modelLabel := model
			if modelLabel == "" {
				modelLabel = "requested model"
			}
			message = fmt.Sprintf("All credentials for model %s are cooling down", modelLabel)
			if provider := strings.TrimSpace(info.Provider); provider != "" {
				message = fmt.Sprintf("%s via provider %s", message, provider)
			}
		}
		var lastUpstream string
		if info.Cause != nil {
			lastUpstream = redactResponsesStreamErrorText(coreauth.ExtractUpstreamErrorSummary(info.Cause.Error()))
			if lastUpstream != "" && !strings.Contains(message, lastUpstream) {
				message = fmt.Sprintf("%s (last error: %s)", message, lastUpstream)
			}
		}
		message = truncateResponsesStreamErrorText(redactResponsesStreamErrorText(message), responsesStreamErrorMessageLimit)

		errorObj := map[string]any{
			"type":    "usage_limit_reached",
			"code":    "model_cooldown",
			"message": message,
		}
		if model != "" {
			errorObj["model"] = model
		}
		if provider := strings.TrimSpace(info.Provider); provider != "" {
			errorObj["provider"] = provider
		}
		if planType := extractCodexPlanType(info.Cause); planType != "" {
			errorObj["plan_type"] = planType
		}

		resetIn := info.ResetIn
		if resetIn < 0 {
			resetIn = 0
		}
		resetAt := info.ResetAt
		if resetAt.IsZero() && resetIn > 0 {
			resetAt = time.Now().Add(resetIn)
		}
		if resetIn > 0 {
			resetSeconds := int64(math.Ceil(resetIn.Seconds()))
			if resetSeconds > 0 {
				errorObj["resets_in_seconds"] = resetSeconds
				errorObj["reset_seconds"] = resetSeconds
			}
			displayDuration := resetIn
			if displayDuration < time.Second {
				displayDuration = time.Second
			} else {
				displayDuration = displayDuration.Round(time.Second)
			}
			errorObj["reset_time"] = displayDuration.String()
		}
		if !resetAt.IsZero() && resetAt.Unix() > 0 {
			errorObj["resets_at"] = resetAt.Unix()
		}
		if lastUpstream != "" {
			errorObj["last_upstream_error"] = lastUpstream
		}

		data, errMarshal := json.Marshal(map[string]any{"error": errorObj})
		if errMarshal != nil {
			return nil, false
		}
		formatted := *errMsg
		formatted.StatusCode = http.StatusTooManyRequests
		formatted.Error = errors.New(string(data))
		formatted.Addon = stripCodexQuotaResponseHeaders(errMsg.Addon)
		return &formatted, true
	}

	if responsesWebsocketErrorStatus(errMsg) != http.StatusTooManyRequests {
		return nil, false
	}
	rawJSON := codexUsageLimitJSONPayload(errMsg.Error)
	if rawJSON == "" {
		return nil, false
	}
	raw := []byte(rawJSON)

	normalized := raw
	if !ojson.GetBytesNoCopy(raw, "error").IsObject() {
		if bodyErr := ojson.GetBytesNoCopy(raw, "body.error"); bodyErr.IsObject() {
			normalized, _ = ojson.SetRawBytes([]byte(`{}`), "error", []byte(bodyErr.Raw))
		} else if detail := ojson.GetBytesNoCopy(raw, "detail"); detail.IsObject() && (isCodexUsageLimitType(detail.Get("type").String()) || isCodexUsageLimitType(detail.Get("code").String())) {
			normalized, _ = ojson.SetRawBytes([]byte(`{}`), "error", []byte(detail.Raw))
		} else if isCodexUsageLimitType(ojson.GetBytesNoCopy(raw, "type").String()) || isCodexUsageLimitType(ojson.GetBytesNoCopy(raw, "code").String()) {
			normalized, _ = ojson.SetRawBytes([]byte(`{}`), "error", raw)
		}
	}
	if errObj := ojson.GetBytesNoCopy(normalized, "error"); errObj.IsObject() {
		if strings.TrimSpace(errObj.Get("type").String()) == "" {
			if code := strings.TrimSpace(errObj.Get("code").String()); isCodexUsageLimitType(code) {
				normalized, _ = ojson.SetBytes(normalized, "error.type", strings.ToLower(code))
			}
		}
	}

	cleanedAddon := stripCodexQuotaResponseHeaders(errMsg.Addon)
	if bytes.Equal(normalized, raw) && len(cleanedAddon) == len(errMsg.Addon) && coreauth.SafeResponseHeaders(errMsg.Error).Get("Retry-After") == "" {
		return nil, false
	}
	formatted := *errMsg
	formatted.StatusCode = http.StatusTooManyRequests
	formatted.Error = errors.New(string(normalized))
	formatted.Addon = cleanedAddon
	return &formatted, true
}
