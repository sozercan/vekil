package proxy

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/sozercan/vekil/logger"
	"github.com/sozercan/vekil/models"
)

func (h *ProxyHandler) HandleGeminiListModels(w http.ResponseWriter, r *http.Request) {
	modelsList, err := h.listGeminiModels(r)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		h.writeGeminiUpstreamFailure(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(models.GeminiModelListResponse{Models: modelsList})
}

func (h *ProxyHandler) HandleGeminiGetModel(w http.ResponseWriter, r *http.Request) {
	modelID, ok := parseGeminiModelGetPath(r.URL.Path)
	if !ok {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "missing Gemini model name in path")
		return
	}

	modelsList, err := h.listGeminiModels(r)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		h.writeGeminiUpstreamFailure(w, err)
		return
	}

	normalizedTarget := normalizeGeminiModelName(modelID)
	for _, m := range modelsList {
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

func (h *ProxyHandler) listGeminiModels(r *http.Request) ([]models.GeminiModel, error) {
	ctx, cancel := h.newLifecycleUpstreamContext(modelsUpstreamTimeout)
	defer cancel()

	entry, hasEntry, err := h.ensureCanonicalModelsCacheEntry(ctx, r.Context())
	if err != nil {
		if !hasEntry {
			h.log.Error("upstream request failed", logger.F("endpoint", "gemini_models"), logger.Err(err))
			return nil, err
		}
	}

	var parsed struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(entry.body, &parsed); err != nil {
		return []models.GeminiModel{}, nil
	}

	result := make([]models.GeminiModel, 0, len(parsed.Data))
	for _, item := range parsed.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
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
			SupportedGenerationMethods: []string{"generateContent", "streamGenerateContent", "countTokens"},
		})
	}
	return result, nil
}
