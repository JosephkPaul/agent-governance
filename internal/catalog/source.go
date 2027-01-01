package catalog

import (
	"context"
	_ "embed" // for the seed
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
)

// The seed lets a new installation work without internet access. A workflow in
// the repository refreshes it; a running server refreshes its database.
//
//go:embed seed.json
var seed []byte

// Seed returns the models that ship with this build.
func Seed() ([]Card, error) {
	var cards []Card
	if err := json.Unmarshal(seed, &cards); err != nil {
		return nil, fmt.Errorf("catalog: embedded seed: %w", err)
	}
	return cards, nil
}

// maxCatalogBytes bounds a download; the real file is a few megabytes.
const maxCatalogBytes = 64 << 20

// Fetch downloads and converts a catalogue in the models.dev format.
func Fetch(ctx context.Context, client *http.Client, url string) ([]Card, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "agentgov")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("catalog: download: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // read errors surface below
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog: download: the server answered %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return nil, fmt.Errorf("catalog: download: %w", err)
	}
	if len(body) > maxCatalogBytes {
		return nil, errors.New("catalog: the download is too large")
	}
	return Parse(body)
}

// sourceFile holds the parts of models.dev/catalog.json that are used here.
type sourceFile struct {
	Models    map[string]sourceModel `json:"models"`
	Providers map[string]struct {
		Models map[string]struct {
			Canonical string `json:"canonical_model_id"`
			Cost      struct {
				Input     float64  `json:"input"`
				Output    float64  `json:"output"`
				CacheRead *float64 `json:"cache_read"`
			} `json:"cost"`
		} `json:"models"`
	} `json:"providers"`
}

type sourceModel struct {
	Type       string `json:"type"`
	Name       string `json:"name"`
	Family     string `json:"family"`
	Reasoning  bool   `json:"reasoning"`
	ToolCall   bool   `json:"tool_call"`
	Released   string `json:"release_date"`
	Modalities struct {
		Input  []string `json:"input"`
		Output []string `json:"output"`
	} `json:"modalities"`
	OpenWeights bool `json:"open_weights"`
	Limit       struct {
		Context int64 `json:"context"`
		Output  int64 `json:"output"`
	} `json:"limit"`
	License string `json:"license"`
	Weights []struct {
		URL string `json:"url"`
	} `json:"weights"`
	Benchmarks []struct {
		Name    string         `json:"name"`
		Version jsontext.Value `json:"version"`
		Score   float64        `json:"score"`
		Source  string         `json:"source"`
	} `json:"benchmarks"`
}

// Parse converts a models.dev catalogue. It keeps open-weight chat and
// embedding models and drops everything else.
func Parse(raw []byte) ([]Card, error) {
	var src sourceFile
	if err := json.Unmarshal(raw, &src); err != nil {
		return nil, fmt.Errorf("catalog: parse: %w", err)
	}
	prices := make(map[string][]Price)
	for _, p := range src.Providers {
		for _, m := range p.Models {
			if m.Canonical != "" && m.Cost.Input > 0 && m.Cost.Output > 0 {
				cached := m.Cost.Input
				if m.Cost.CacheRead != nil {
					cached = *m.Cost.CacheRead
				}
				prices[m.Canonical] = append(prices[m.Canonical], Price{m.Cost.Input, cached, m.Cost.Output})
			}
		}
	}
	cards := []Card{}
	for id, m := range src.Models {
		kind := kindOf(m)
		if !m.OpenWeights || kind == "" {
			continue
		}
		c := Card{
			ID: strings.ToLower(id), Name: m.Name, Family: m.Family, Kind: kind, License: strings.TrimSpace(m.License),
			Released: m.Released, Context: m.Limit.Context, MaxOutput: m.Limit.Output, Inputs: inputsOf(m.Modalities.Input),
			Tools: m.ToolCall, Reasoning: m.Reasoning, Price: median(prices[id]),
		}
		if len(m.Weights) > 0 {
			c.Weights = m.Weights[0].URL
		}
		for _, b := range m.Benchmarks {
			name := b.Name
			if v := strings.Trim(string(b.Version), `"`); v != "" && v != "null" {
				name += " " + v
			}
			c.Benchmarks = append(c.Benchmarks, Benchmark{name, b.Score, b.Source})
		}
		cards = append(cards, c)
	}
	if len(cards) == 0 {
		return nil, errors.New("catalog: the file lists no open-weight models")
	}
	slices.SortFunc(cards, func(a, b Card) int { return strings.Compare(a.ID, b.ID) })
	return slices.CompactFunc(cards, func(a, b Card) bool { return a.ID == b.ID }), nil
}

// Merge returns the new cards and those of the old ones that are missing among
// them. A source can stop listing a model that people still use: the public
// file of models.dev leaves out most embedding models.
func Merge(old, cards []Card) []Card {
	merged := slices.Concat(cards, old)
	slices.SortStableFunc(merged, func(a, b Card) int { return strings.Compare(a.ID, b.ID) })
	return slices.CompactFunc(merged, func(a, b Card) bool { return a.ID == b.ID })
}

func kindOf(m sourceModel) string {
	switch {
	case m.Type == Embedding || slices.Contains(m.Modalities.Output, "embedding"):
		return Embedding
	case (m.Type == "" || m.Type == Chat) && slices.Contains(m.Modalities.Output, "text") && slices.Contains(m.Modalities.Input, "text"):
		return Chat
	}
	return ""
}

// inputsOf reduces media types such as "image/png" to their general kind.
func inputsOf(in []string) []string {
	out := []string{}
	for _, m := range in {
		general, _, _ := strings.Cut(m, "/")
		if general == "application" {
			general = "file"
		}
		if !slices.Contains(out, general) {
			out = append(out, general)
		}
	}
	slices.Sort(out)
	return out
}

func median(prices []Price) Price {
	if len(prices) == 0 {
		return Price{}
	}
	mid := func(get func(Price) float64) float64 {
		v := make([]float64, len(prices))
		for i, p := range prices {
			v[i] = get(p)
		}
		slices.Sort(v)
		m := (v[(len(v)-1)/2] + v[len(v)/2]) / 2
		return math.Round(m*1e4) / 1e4
	}
	return Price{
		In:     mid(func(p Price) float64 { return p.In }),
		Cached: mid(func(p Price) float64 { return p.Cached }),
		Out:    mid(func(p Price) float64 { return p.Out }),
	}
}
