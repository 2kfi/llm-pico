package modelcatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	openAIBase    = "https://api.openai.com/v1"
	anthropicBase = "https://api.anthropic.com/v1"
	geminiBase    = "https://generativelanguage.googleapis.com"
)

// List fetches model IDs from an upstream provider.
// adapter is one of openai, anthropic, gemini, openai-compat.
func List(ctx context.Context, adapter, baseURL, apiKey string) ([]string, error) {
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		switch adapter {
		case "anthropic":
			base = anthropicBase
		case "gemini":
			base = geminiBase
		default:
			base = openAIBase
		}
	}

	var (
		url     string
		headers map[string]string
	)
	switch adapter {
	case "gemini":
		url = base + "/v1beta/models"
		headers = map[string]string{"x-goog-api-key": apiKey}
	case "anthropic":
		url = base + "/models"
		headers = map[string]string{
			"x-api-key":         apiKey,
			"anthropic-version": "2023-06-01",
		}
	default: // openai, openai-compat
		url = base + "/models"
		headers = map[string]string{"Authorization": "Bearer " + apiKey}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		return nil, fmt.Errorf("upstream %s: %s", resp.Status, msg)
	}
	ids := parseModelIDs(body, adapter)
	if len(ids) == 0 {
		return nil, fmt.Errorf("no models found in response")
	}
	sort.Strings(ids)
	return ids, nil
}

func parseModelIDs(body []byte, adapter string) []string {
	// OpenAI/Anthropic shape: {"data":[{"id":"..."}]}
	var openAI struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &openAI); err == nil && len(openAI.Data) > 0 {
		return collect(openAI.Data, func(i int) string { return openAI.Data[i].ID })
	}
	// Gemini shape: {"models":[{"name":"models/gemini-...","baseModelId":"..."}]}
	var gem struct {
		Models []struct {
			Name        string `json:"name"`
			BaseModelID string `json:"baseModelId"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &gem); err == nil && len(gem.Models) > 0 {
		out := make([]string, 0, len(gem.Models))
		for _, m := range gem.Models {
			id := m.Name
			id = strings.TrimPrefix(id, "models/")
			if id == "" {
				id = m.BaseModelID
			}
			if id != "" {
				out = append(out, id)
			}
		}
		return uniq(out)
	}
	// Some relays return a plain array.
	var arr []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &arr); err == nil && len(arr) > 0 {
		out := make([]string, 0, len(arr))
		for _, m := range arr {
			if m.ID != "" {
				out = append(out, m.ID)
			} else if m.Name != "" {
				out = append(out, m.Name)
			}
		}
		return uniq(out)
	}
	return nil
}

func collect[T any](items []T, id func(int) string) []string {
	out := make([]string, 0, len(items))
	for i := range items {
		if v := strings.TrimSpace(id(i)); v != "" {
			out = append(out, v)
		}
	}
	return uniq(out)
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
