package app

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// modelCatalogs holds one raw (unprefixed) catalog per gateway, keyed by
// gateway name, so the gateways never overwrite each other.
// modelCatalog is the unified view served by GET /v1/models: every entry
// carries its gateway prefix (cmdcode/<id>, opencode/<id>). It is rebuilt
// from the buckets on every update — fetch paths never write it directly.
// catalogETag/catalogBaseURL track the cmdcode /provider/v1/models fetch.
var (
	modelCatalogMu sync.RWMutex
	modelCatalogs  = map[string][]ModelInfo{}
	modelCatalog   []ModelInfo
	catalogETag    string
	catalogBaseURL string
)

// setGatewayCatalog replaces one gateway's raw catalog and rebuilds the
// unified prefixed view. A nil slice clears the bucket (empty contribution)
// without touching the other gateway.
func setGatewayCatalog(gateway string, models []ModelInfo) {
	modelCatalogMu.Lock()
	defer modelCatalogMu.Unlock()
	setGatewayCatalogLocked(gateway, models)
}

func setGatewayCatalogLocked(gateway string, models []ModelInfo) {
	if modelCatalogs == nil {
		modelCatalogs = map[string][]ModelInfo{}
	}
	modelCatalogs[gateway] = cloneModelCatalog(models)
	refreshUnifiedCatalogLocked()
}

// refreshUnifiedCatalogLocked rebuilds modelCatalog as the union of the
// per-gateway buckets with the gateway prefix applied. Gateway order is fixed
// so the listing is deterministic; a gateway without accounts contributes nothing.
func refreshUnifiedCatalogLocked() {
	unified := make([]ModelInfo, 0)
	for _, gateway := range []string{GatewayCmdcode, GatewayOpencode} {
		for _, m := range modelCatalogs[gateway] {
			m = cloneModelInfo(m)
			m.ID = gateway + "/" + m.ID
			unified = append(unified, m)
		}
	}
	modelCatalog = unified
}

// modelCatalogSnapshot returns a copy of the unified (gateway-prefixed) view.
func modelCatalogSnapshot() []ModelInfo {
	modelCatalogMu.RLock()
	defer modelCatalogMu.RUnlock()
	return cloneModelCatalog(modelCatalog)
}

func gatewayCatalogSnapshot(gateway string) []ModelInfo {
	modelCatalogMu.RLock()
	defer modelCatalogMu.RUnlock()
	return cloneModelCatalog(modelCatalogs[gateway])
}

func cloneModelInfo(m ModelInfo) ModelInfo {
	out := m
	if m.Aliases != nil {
		out.Aliases = append([]string(nil), m.Aliases...)
	}
	if m.InputModalities != nil {
		out.InputModalities = append([]string(nil), m.InputModalities...)
	}
	if m.ReasoningEfforts != nil {
		out.ReasoningEfforts = append([]string(nil), m.ReasoningEfforts...)
	}
	if m.ZDR != nil {
		zdr := *m.ZDR
		out.ZDR = &zdr
	}
	if m.MinimumPlan != nil {
		plan := *m.MinimumPlan
		out.MinimumPlan = &plan
	}
	return out
}

func cloneModelCatalog(models []ModelInfo) []ModelInfo {
	if models == nil {
		return nil
	}
	out := make([]ModelInfo, len(models))
	for i, m := range models {
		out[i] = cloneModelInfo(m)
	}
	return out
}

// getModelCatalog returns a thread-safe copy of the cached model catalog.
// (the raw cmdcode bucket, without gateway prefixes).
func getModelCatalog() []ModelInfo {
	return gatewayCatalogSnapshot(GatewayCmdcode)
}

// setModelCatalog replaces the cached model catalog and clears ETag state.
func setModelCatalog(models []ModelInfo) {
	modelCatalogMu.Lock()
	defer modelCatalogMu.Unlock()
	setGatewayCatalogLocked(GatewayCmdcode, models)
	catalogETag = ""
	catalogBaseURL = ""
}

func updateModelCatalog(models []ModelInfo, etag, baseURL string) {
	modelCatalogMu.Lock()
	defer modelCatalogMu.Unlock()
	setGatewayCatalogLocked(GatewayCmdcode, models)
	catalogETag = etag
	catalogBaseURL = baseURL
}

// lookupModelInfo finds a catalog model by exact ID, alias, or unprefixed /id suffix.
func lookupModelInfo(id string) (ModelInfo, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ModelInfo{}, false
	}
	modelCatalogMu.RLock()
	defer modelCatalogMu.RUnlock()
	catalog := modelCatalogs[GatewayCmdcode]

	for _, m := range catalog {
		if m.ID == id {
			return cloneModelInfo(m), true
		}
	}
	for _, m := range catalog {
		for _, a := range m.Aliases {
			if a == id {
				return cloneModelInfo(m), true
			}
		}
	}
	if !strings.Contains(id, "/") {
		suffix := "/" + id
		for _, m := range catalog {
			if strings.HasSuffix(m.ID, suffix) {
				return cloneModelInfo(m), true
			}
		}
		for _, m := range catalog {
			for _, a := range m.Aliases {
				if strings.HasSuffix(a, suffix) {
					return cloneModelInfo(m), true
				}
			}
		}
	}
	return ModelInfo{}, false
}

// resolveCanonicalModelID resolves an ID or alias to its canonical catalog ID,
// preserving unprefixed catalog IDs and only inferring provider prefixes when
// the model is absent from the catalog.
func resolveCanonicalModelID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if m, ok := lookupModelInfo(id); ok {
		return m.ID
	}
	if strings.Contains(id, "/") {
		return id
	}
	switch {
	case strings.HasPrefix(id, "gemini-"):
		return "google/" + id
	case strings.HasPrefix(id, "claude-"):
		return "anthropic/" + id
	case strings.HasPrefix(id, "gpt-"):
		return "openai/" + id
	default:
		return id
	}
}

func modelInfoFromProvider(m CCProviderModel) ModelInfo {
	out := ModelInfo{
		ID:               m.ID,
		Object:           "model",
		Created:          1700000000,
		OwnedBy:          "commandcode",
		ContextWindow:    m.ContextLength,
		Name:             m.Name,
		Aliases:          append([]string(nil), m.Aliases...),
		Hidden:           m.Hidden,
		MaxOutputTokens:  m.MaxOutputTokens,
		InputModalities:  append([]string(nil), m.InputModalities...),
		ReasoningEfforts: append([]string(nil), m.ReasoningEfforts...),
		Category:         m.Category,
		MinimumPlanSet:   m.MinimumPlanSet,
	}
	if m.ZDR != nil {
		zdr := *m.ZDR
		out.ZDR = &zdr
	}
	if m.MinimumPlan != nil {
		plan := *m.MinimumPlan
		out.MinimumPlan = &plan
	}
	return out
}

func doProviderModelsRequest(client *http.Client, url, apiKey, etag string) (*http.Response, string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, url, err
	}
	setCCHeaders(req.Header, apiKey)
	req.Header.Set("Accept", "application/json")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := client.Do(req)
	return resp, url, err
}

// FetchProviderModels 从 CC API 拉取模型列表，填充 cmdcode gateway 的 bucket。
// 拉取失败只记 [WARN] 并保持已有 catalog，其它 gateway 不受影响。
// 优先请求 /provider/v1/models?view=client 并携带 If-None-Match，支持 304 Not Modified
// 与旧版 {object, data: [...]} 格式回退。
func FetchProviderModels(baseURL, apiKey string) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return
	}

	modelCatalogMu.RLock()
	etag := ""
	if catalogBaseURL == base && len(modelCatalogs[GatewayCmdcode]) > 0 {
		etag = catalogETag
	}
	modelCatalogMu.RUnlock()

	client := &http.Client{Timeout: 15 * time.Second}
	clientURL := base + "/provider/v1/models?view=client"
	resp, usedURL, err := doProviderModelsRequest(client, clientURL, apiKey, etag)
	if err != nil {
		log.Printf("[WARN] fetch models: request failed: %v (using existing catalog)", err)
		return
	}

	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		legacyURL := base + "/provider/v1/models"
		resp, usedURL, err = doProviderModelsRequest(client, legacyURL, apiKey, etag)
		if err != nil {
			log.Printf("[WARN] fetch models: fallback request failed: %v (using existing catalog)", err)
			return
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		if newETag := strings.TrimSpace(resp.Header.Get("ETag")); newETag != "" {
			modelCatalogMu.Lock()
			if catalogBaseURL == base {
				catalogETag = newETag
			}
			modelCatalogMu.Unlock()
		}
		return
	}

	if resp.StatusCode != http.StatusOK {
		log.Printf("[WARN] fetch models: unexpected status %d (using existing catalog)", resp.StatusCode)
		return
	}

	var list CCProviderModelList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		log.Printf("[WARN] fetch models: decode response failed: %v (using existing catalog)", err)
		return
	}

	items := list.Items()
	catalog := make([]ModelInfo, 0, len(items))
	for _, m := range items {
		catalog = append(catalog, modelInfoFromProvider(m))
	}
	newETag := strings.TrimSpace(resp.Header.Get("ETag"))
	updateModelCatalog(catalog, newETag, base)
	log.Printf("models: %d loaded from %s", len(catalog), usedURL)
}

// refreshGatewayCatalog updates one gateway after its account configuration
// changes. Failed fetches keep the last successful catalog; no enabled account
// clears only that gateway's contribution.
func refreshGatewayCatalog(gateway string, cfg *Config, pool *AccountPool) {
	if pool == nil || pool.EnabledCount() == 0 {
		catalogGateway := gateway
		if gateway == GatewayZen {
			catalogGateway = GatewayOpencode
		}
		if catalogGateway == GatewayCmdcode {
			setModelCatalog(nil)
			return
		}
		setGatewayCatalog(catalogGateway, nil)
		return
	}

	switch gateway {
	case GatewayCmdcode:
		FetchProviderModels(cfg.UpstreamBaseURL(), pool.Primary().APIKey)
	case GatewayZen:
		models := NewZenClientWithPool(pool, cfg.GatewayBaseURL(GatewayZen)).FetchModels()
		if len(models) == 0 {
			log.Printf("[WARN] fetch zen models failed; keeping existing zen catalog")
			return
		}
		setGatewayCatalog(GatewayOpencode, models)
	}
}

func availableModels() []string {
	models := modelCatalogSnapshot()
	out := make([]string, 0, len(models))
	for _, model := range models {
		out = append(out, model.ID)
	}
	return out
}

func isModelExcluded(model string, excludes []string) bool {
	if len(excludes) == 0 {
		return false
	}
	candidates := []string{model}
	if idx := strings.LastIndex(model, "/"); idx >= 0 {
		candidates = append(candidates, model[idx+1:])
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		for _, e := range excludes {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			if strings.HasPrefix(c, e) {
				return true
			}
		}
	}
	return false
}

func isModelIncluded(model string, allowed []string) bool {
	model = strings.TrimSpace(model)
	if model == "" || len(allowed) == 0 {
		return false
	}
	resolved := resolveCanonicalModelID(model)
	info, hasInfo := lookupModelInfo(model)
	for _, a := range allowed {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if a == model || a == resolved {
			return true
		}
		if !strings.Contains(a, "/") && (strings.HasSuffix(model, "/"+a) || strings.HasSuffix(resolved, "/"+a)) {
			return true
		}
		if resolved != "" && resolveCanonicalModelID(a) == resolved {
			return true
		}
		if hasInfo {
			for _, alias := range info.Aliases {
				if a == alias || (!strings.Contains(a, "/") && strings.HasSuffix(alias, "/"+a)) {
					return true
				}
			}
		}
	}
	return false
}
