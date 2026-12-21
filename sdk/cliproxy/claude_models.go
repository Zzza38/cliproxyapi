package cliproxy

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Only probe for versioned Claude IDs. The request itself always goes to the
// fixed list endpoint and never includes the caller's model or prompt.
var claudeReleaseID = regexp.MustCompile(`^claude-[a-z]+-[0-9]+(-[0-9]+)*$`)

type claudeCatalog struct {
	mu         sync.Mutex
	epoch      uint64
	models     []*ModelInfo
	retryAfter time.Time
	pending    chan struct{}
}

func nativeClaudeAccount(a *coreauth.Auth) bool {
	if a == nil || a.Disabled || a.Status == coreauth.StatusDisabled || !strings.EqualFold(a.Provider, "claude") {
		return false
	}
	kind := a.AuthKind()
	return isAnthropicBase(a.Attributes["base_url"]) && (kind == coreauth.AuthKindOAuth || kind == coreauth.AuthKindAPIKey)
}

func isAnthropicBase(base string) bool {
	base = strings.TrimSpace(base)
	return base == "" || strings.TrimSuffix(base, "/") == "https://api.anthropic.com"
}

func (s *Service) claudeModelsForAuth(a *coreauth.Auth) []*ModelInfo {
	models := registry.GetClaudeModels()
	cached, ok := s.claudeCatalogs.Load(a.ID)
	if !ok || !nativeClaudeAccount(a) || registry.LocalModelCatalogs() {
		return models
	}
	catalog := cached.(*claudeCatalog)
	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	if catalog.epoch != a.RegistrationEpoch {
		return models
	}
	// Always prefer configured metadata once the regular catalog catches up.
	known := make(map[string]bool, len(models))
	for _, model := range models {
		known[model.ID] = true
	}
	for _, model := range catalog.models {
		if !known[model.ID] {
			models = append(models, model)
		}
	}
	return models
}

func (s *Service) discoverClaudeModels(ctx context.Context, model string) {
	prefix, id, prefixed := strings.Cut(model, "/")
	if !prefixed {
		id = model
	}
	if !claudeReleaseID.MatchString(id) || registry.LocalModelCatalogs() || registry.LookupStaticModelInfoByChannel(id, "claude") != nil {
		return
	}
	cfg := s.currentConfig()
	if cfg == nil || cfg.Home.Enabled || s.coreManager == nil {
		return
	}
	for _, a := range s.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if !nativeClaudeAccount(a) {
			continue
		}
		if (prefixed && prefix != a.Prefix) || (!prefixed && cfg.ForceModelPrefix && a.Prefix != "") {
			continue
		}
		if entry := resolveConfigClaudeKeyForConfig(cfg, a); entry != nil && (len(entry.Models) > 0 || !isAnthropicBase(entry.BaseURL)) {
			continue
		}
		cached, _ := s.claudeCatalogs.LoadOrStore(a.ID, &claudeCatalog{})
		s.refreshClaudeCatalog(ctx, a, cached.(*claudeCatalog))
	}
}

// Coalesce simultaneous misses per credential and bound retries for unknown
// IDs. Waiters must see the updated scheduler before retrying provider lookup.
func (s *Service) refreshClaudeCatalog(ctx context.Context, a *coreauth.Auth, catalog *claudeCatalog) {
	catalog.mu.Lock()
	if done := catalog.pending; done != nil {
		catalog.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		return
	}
	if catalog.epoch == a.RegistrationEpoch && time.Now().Before(catalog.retryAfter) {
		catalog.mu.Unlock()
		return
	}
	catalog.pending = make(chan struct{})
	catalog.mu.Unlock()
	defer func() {
		catalog.mu.Lock()
		close(catalog.pending)
		catalog.pending = nil
		catalog.mu.Unlock()
	}()

	models := s.fetchClaudeModels(ctx, a)
	if ctx.Err() != nil {
		return
	}
	catalog.mu.Lock()
	if catalog.epoch != a.RegistrationEpoch {
		catalog.models = nil
		catalog.epoch = a.RegistrationEpoch
	}
	catalog.retryAfter = time.Now().Add(time.Minute)
	if len(models) == 0 || reflect.DeepEqual(catalog.models, models) {
		catalog.mu.Unlock()
		return
	}
	catalog.models = models
	catalog.mu.Unlock()

	// Use the same exclusions, aliases, prefixes and publication fence as
	// startup, including a fresh check of the credential after network I/O.
	current, ok := s.coreManager.GetByID(a.ID)
	if !ok || current.RegistrationEpoch != a.RegistrationEpoch || !nativeClaudeAccount(current) {
		return
	}
	if !s.registerModelsForAuth(ctx, current) {
		s.refreshModelRegistrationForAuthWithContext(ctx, current, nil)
		return
	}
	s.reconcileRegisteredModelStates(ctx, current)
	s.coreManager.RefreshSchedulerEntry(a.ID)
}

func (s *Service) fetchClaudeModels(ctx context.Context, a *coreauth.Auth) []*ModelInfo {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/v1/models?limit=100", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Anthropic-Version", "2023-06-01")
	if a.AuthKind() == coreauth.AuthKindOAuth {
		req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	}
	resp, errRequest := s.coreManager.HttpRequest(ctx, a, req)
	if errRequest != nil || resp == nil || resp.Body == nil {
		return nil
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("closing Claude models response")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil || !ojson.ValidBytes(data) {
		return nil
	}
	return newClaudeReleases(data, registry.GetClaudeModels())
}

// A custom catalog may omit older releases deliberately. Only supplement it
// with active releases newer than its last entry in the same Claude line.
func newClaudeReleases(data []byte, known []*ModelInfo) []*ModelInfo {
	latest := make(map[string]int64)
	seen := make(map[string]bool)
	for _, m := range known {
		seen[m.ID] = true
		line, _, _ := strings.Cut(strings.TrimPrefix(m.ID, "claude-"), "-")
		latest[line] = max(latest[line], m.Created)
	}
	var models []*ModelInfo
	for _, entry := range ojson.GetBytesNoCopy(data, "data").Array() {
		id := entry.Get("id").String()
		if seen[id] || !claudeReleaseID.MatchString(id) || entry.Get("lifecycle").String() != "active" {
			continue
		}
		line, _, _ := strings.Cut(strings.TrimPrefix(id, "claude-"), "-")
		created, err := time.Parse(time.RFC3339, entry.Get("created_at").String())
		if err != nil || latest[line] == 0 || created.Unix() <= latest[line] {
			continue
		}
		m := &ModelInfo{
			ID: id, Type: "claude", Object: "model", OwnedBy: "anthropic",
			DisplayName:               entry.Get("display_name").String(),
			Created:                   created.Unix(),
			ContextLength:             int(entry.Get("max_input_tokens").Int()),
			MaxCompletionTokens:       int(entry.Get("max_tokens").Int()),
			SupportedInputModalities:  []string{"text"},
			SupportedOutputModalities: []string{"text"},
		}
		caps := entry.Get("capabilities")
		if caps.Get("image_input.supported").Bool() {
			m.SupportedInputModalities = append(m.SupportedInputModalities, "image")
		}
		if search := caps.Get("server_tools.web_search.supported"); search.Exists() {
			supported := search.Bool()
			m.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &supported}
		}
		if caps.Get("thinking.types.adaptive.supported").Bool() {
			thinking := &registry.ThinkingSupport{DynamicAllowed: true, ZeroAllowed: caps.Get("thinking.types.disabled.supported").Bool()}
			if !thinking.ZeroAllowed && caps.Get("thinking.types.between_tools.supported").Bool() {
				thinking.ZeroAllowed = true
				thinking.DisableType = "between_tools"
			}
			for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
				if caps.Get("effort." + level + ".supported").Bool() {
					thinking.Levels = append(thinking.Levels, level)
				}
			}
			m.Thinking = thinking
		}
		seen[id] = true
		models = append(models, m)
	}
	return models
}
