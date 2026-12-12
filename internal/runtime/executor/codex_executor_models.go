package executor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	codexmodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// CodexUltrafastTiers reads the model catalog using this credential's upstream account.
func (e *CodexExecutor) CodexUltrafastTiers(ctx context.Context, auth *cliproxyauth.Auth, clientVersion string) map[string]map[string]any {
	token, baseURL := codexCreds(auth)
	if strings.TrimSpace(token) == "" {
		return nil
	}
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}
	if clientVersion == "" || clientVersion == "cpa" {
		clientVersion = codexClientVersion
	}
	target := strings.TrimRight(baseURL, "/") + "/models"
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if errRequest != nil {
		return nil
	}
	query := url.Values{"client_version": {clientVersion}}
	req.URL.RawQuery = query.Encode()
	applyCodexHeadersFromSources(req, auth, token, false, e.cfg, nil)
	resp, errRequest := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0).Do(req)
	if errRequest != nil {
		return nil
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("close Codex models response: %v", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	const catalogLimit = 8 << 20
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, catalogLimit+1))
	if errRead != nil || len(body) > catalogLimit {
		return nil
	}
	var catalog struct {
		Models []map[string]any `json:"models"`
	}
	if errDecode := json.Unmarshal(body, &catalog); errDecode != nil {
		return nil
	}
	tiers := make(map[string]map[string]any)
	for _, model := range catalog.Models {
		slug, _ := model["slug"].(string)
		if tier := codexmodels.UltrafastTier(model); slug != "" && tier != nil {
			tiers[slug] = tier
		}
	}
	return tiers
}

func (e *CodexAutoExecutor) CodexUltrafastTiers(ctx context.Context, auth *cliproxyauth.Auth, clientVersion string) map[string]map[string]any {
	if e == nil || e.httpExec == nil {
		return nil
	}
	return e.httpExec.CodexUltrafastTiers(ctx, auth, clientVersion)
}
