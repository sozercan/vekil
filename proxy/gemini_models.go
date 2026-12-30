package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

func (h *ProxyHandler) HandleGeminiListModels(w http.ResponseWriter, r *http.Request) {
	catalog, handled, err := h.geminiModels(w, r)
	if handled {
		return
	}
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		h.writeGeminiUpstreamFailure(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(catalog.listJSON())
}

func (h *ProxyHandler) HandleGeminiGetModel(w http.ResponseWriter, r *http.Request) {
	modelID, ok := parseGeminiModelGetPath(r.URL.Path)
	if !ok {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "missing Gemini model name in path")
		return
	}

	catalog, handled, err := h.geminiModels(w, r)
	if handled {
		return
	}
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		h.writeGeminiUpstreamFailure(w, err)
		return
	}

	normalizedTarget := normalizeGeminiModelName(modelID)
	for _, m := range catalog.models {
		bare := strings.TrimPrefix(m.Name, "models/")
		if bare == modelID || m.Name == modelID || normalizeGeminiModelName(bare) == normalizedTarget {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(m)
			return
		}
	}

	writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", "model not found: "+modelID)
}

func parseGeminiModelGetPath(path string) (string, bool) {
	for _, prefix := range []string{"/v1beta/models/", "/v1/models/", "/models/"} {
		if strings.HasPrefix(path, prefix) {
			id := strings.Trim(strings.TrimPrefix(path, prefix), "/")
			if id == "" {
				return "", false
			}
			return id, true
		}
	}
	return "", false
}

type geminiModelCatalog struct {
	models   []models.GeminiModel
	listJSON func() []byte
}

func (h *ProxyHandler) geminiModels(w http.ResponseWriter, r *http.Request) (*geminiModelCatalog, bool, error) {
	ctx, cancel := h.newLifecycleUpstreamContext(modelsUpstreamTimeout)
	defer cancel()

	entry, hasEntry, err := h.ensureCanonicalModelsCacheEntry(ctx, r.Context())
	if err != nil {
		if r.Context().Err() != nil {
			return nil, true, nil
		}
		if h.handleShutdownError(w, r, ctx, err) {
			return nil, true, nil
		}
		if !hasEntry {
			h.log.Error("upstream request failed", logger.F("endpoint", "gemini_models"), logger.Err(err))
			return nil, false, err
		}
	}

	return entry.gemini(), false, nil
}

func (h *ProxyHandler) lazyGeminiModels(body []byte) func() *geminiModelCatalog {
	return sync.OnceValue(func() *geminiModelCatalog {
		items := h.projectGeminiModels(body)
		return &geminiModelCatalog{
			models: items,
			listJSON: sync.OnceValue(func() []byte {
				var buf bytes.Buffer
				_ = json.NewEncoder(&buf).Encode(models.GeminiModelListResponse{Models: items})
				return buf.Bytes()
			}),
		}
	})
}

func (h *ProxyHandler) projectGeminiModels(body []byte) []models.GeminiModel {
	var parsed struct {
		Data []struct {
			ID                 string   `json:"id"`
			Name               string   `json:"name"`
			SupportedEndpoints []string `json:"supported_endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return []models.GeminiModel{}
	}

	result := make([]models.GeminiModel, 0, len(parsed.Data))
	methods := []string{"generateContent", "streamGenerateContent", "countTokens"}
	for _, item := range parsed.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if !h.supportsGeminiGenerationModel(id, item.SupportedEndpoints) {
			continue
		}
		name := id
		if !strings.HasPrefix(name, "models/") {
			name = "models/" + name
		}
		displayName := strings.TrimSpace(item.Name)
		if displayName == "" {
			displayName = id
		}
		result = append(result, models.GeminiModel{
			Name:                       name,
			DisplayName:                displayName,
			Description:                displayName,
			SupportedGenerationMethods: methods,
		})
	}
	return result
}

func (h *ProxyHandler) supportsGeminiGenerationModel(modelID string, supportedEndpoints []string) bool {
	if h != nil {
		if ps := h.providerSetup(); ps != nil {
			if entry, ok := ps.lookupPublicModelEntry(modelID); ok && entry != nil && entry.kind == publicEntryPolicy {
				return false
			}
			if registry := ps.routeRegistry(); registry != nil && registry.publicEntries != nil {
				if entry, ok := registry.publicEntries.lookupPolicyID(modelID); ok && entry != nil {
					return false
				}
			}
		}
	}
	if len(supportedEndpoints) == 0 {
		return true
	}
	return supportsEndpoint(supportedEndpoints, providerEndpointChatCompletions) ||
		supportsEndpoint(supportedEndpoints, providerEndpointResponses)
}
