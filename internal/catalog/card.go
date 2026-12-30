// Package catalog knows the open-weight models: their licences, limits,
// reference prices, and published benchmark results. It is refreshed from
// models.dev, so new releases appear without a software update.
package catalog

import (
	"regexp"
	"slices"
	"strings"
)

// Class groups licences by what they allow. The default policy admits
// OpenSource and Permissive only.
type Class string

// Licence classes.
const (
	OpenSource Class = "open_source" // approved by the Open Source Initiative
	Permissive Class = "permissive"  // free for any use, but not OSI approved
	Restricted Class = "restricted"  // weights are public, use is limited
	Unknown    Class = "unknown"     // no licence is known; treat as restricted
)

// Classes lists every licence class.
var Classes = []Class{OpenSource, Permissive, Restricted, Unknown}

// Kinds of model that the gateway can serve.
const (
	Chat      = "chat"
	Embedding = "embedding"
)

// Card describes one model.
type Card struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Family     string      `json:"family,omitzero"`
	Kind       string      `json:"kind"`
	License    string      `json:"license,omitzero"`
	Released   string      `json:"released,omitzero"` // YYYY-MM-DD
	Context    int64       `json:"context,omitzero"`
	MaxOutput  int64       `json:"max_output,omitzero"`
	Inputs     []string    `json:"inputs,omitzero"`
	Tools      bool        `json:"tools,omitzero"`
	Reasoning  bool        `json:"reasoning,omitzero"`
	Weights    string      `json:"weights,omitzero"`
	Price      Price       `json:"price,omitzero"`
	Benchmarks []Benchmark `json:"benchmarks,omitzero"`
	Custom     bool        `json:"custom,omitzero"` // added by an administrator, never overwritten by a refresh
}

// Price is in US dollars per million tokens. For catalogue cards it is the
// median over the providers that sell the model, and serves as the reference
// price for models that run on own hardware.
type Price struct {
	In     float64 `json:"in"`
	Cached float64 `json:"cached"`
	Out    float64 `json:"out"`
}

// Benchmark is one published result, in percent.
type Benchmark struct {
	Name   string  `json:"name"`
	Score  float64 `json:"score"`
	Source string  `json:"source,omitzero"`
}

// Class returns the licence class of the card.
func (c *Card) Class() Class { return Classify(c.License) }

// Lab returns the publisher part of the model ID.
func (c *Card) Lab() string {
	lab, _, _ := strings.Cut(c.ID, "/")
	return lab
}

// spdx maps licence spellings to classes. Everything that is not listed here
// counts as restricted, because custom licences usually add conditions.
var spdx = map[string]Class{
	"mit": OpenSource, "mit-0": OpenSource, "apache-2.0": OpenSource, "bsd-2-clause": OpenSource, "bsd-3-clause": OpenSource,
	"isc": OpenSource, "mpl-2.0": OpenSource, "unlicense": OpenSource, "bsl-1.0": OpenSource, "zlib": OpenSource,
	"gpl-2.0": OpenSource, "gpl-3.0": OpenSource, "lgpl-2.1": OpenSource, "lgpl-3.0": OpenSource, "agpl-3.0": OpenSource,
	"openmdw-1.0": Permissive, "openmdw-1.1": Permissive, "cc0-1.0": Permissive, "cc-by-4.0": Permissive, "cc-by-sa-4.0": Permissive,
	"cdla-permissive-2.0": Permissive,
}

var andRE = regexp.MustCompile(`(?i)\s+and\s+`)

// Classify returns the class of a licence expression. An expression with AND
// is as strict as its strictest part.
func Classify(license string) Class {
	license = strings.TrimSpace(license)
	if license == "" {
		return Unknown
	}
	result := OpenSource
	for _, part := range andRE.Split(license, -1) {
		class, ok := spdx[normaliseLicence(part)]
		if !ok {
			return Restricted
		}
		if class == Permissive {
			result = Permissive
		}
	}
	return result
}

func normaliseLicence(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(strings.TrimSuffix(s, " license"), "-only")
	s = strings.TrimSuffix(s, "-or-later")
	return strings.ReplaceAll(s, " ", "-")
}

// noise lists name parts that describe packaging, not the model itself.
var noise = map[string]bool{
	"it": true, "instruct": true, "chat": true, "latest": true, "cloud": true, "gguf": true, "awq": true, "gptq": true,
	"hf": true, "mlx": true, "qat": true, "bnb": true, "4bit": true, "8bit": true, "fp4": true, "fp8": true, "fp16": true, "bf16": true,
	"int4": true, "int8": true, "nvfp4": true, "dynamic": true, "free": true, "turbo": true,
}

var (
	quantTail = regexp.MustCompile(`[-_:.]i?q\d(_[a-z0-9]+)*(\.gguf)?$`)
	wordDigit = regexp.MustCompile(`([a-z]{2,})(\d)`)
	digitWord = regexp.MustCompile(`(\d)([a-z]{2,})`)
	separator = regexp.MustCompile(`[^a-z0-9.]+`)
)

// matchKey reduces a model name to the parts that identify the model, so that
// "gemma4:e4b-it-qat" and "google/gemma-4-E4B-it" compare as equal.
func matchKey(name string) string {
	name = strings.ToLower(name)
	name = name[strings.LastIndexByte(name, '/')+1:]
	name = quantTail.ReplaceAllString(name, "")
	parts := slices.DeleteFunc(separator.Split(name, -1), func(p string) bool { return p == "" || noise[p] })
	name = strings.Join(parts, "-")
	return digitWord.ReplaceAllString(wordDigit.ReplaceAllString(name, "$1-$2"), "$1-$2")
}

// Index finds cards by ID or by the name a server uses for them.
type Index struct {
	byID  map[string]*Card
	byKey map[string]*Card
}

// NewIndex indexes cards. Where two cards reduce to the same name, the one
// tuned to follow instructions wins, then the newer one.
func NewIndex(cards []Card) *Index {
	ix := &Index{byID: make(map[string]*Card, len(cards)), byKey: make(map[string]*Card, len(cards))}
	for i := range cards {
		c := &cards[i]
		ix.byID[c.ID] = c
		key := matchKey(c.ID)
		if old := ix.byKey[key]; old == nil || rank(c) > rank(old) {
			ix.byKey[key] = c
		}
	}
	return ix
}

func rank(c *Card) string {
	parts := separator.Split(strings.ToLower(c.ID), -1)
	if c.Custom {
		return "2" + c.Released
	}
	if slices.Contains(parts, "it") || slices.Contains(parts, "instruct") {
		return "1" + c.Released
	}
	return "0" + c.Released
}

// Get returns a card by its exact ID, or nil.
func (ix *Index) Get(id string) *Card { return ix.byID[id] }

// Match returns the card for a name used by a model server, or nil.
func (ix *Index) Match(name string) *Card {
	if c := ix.byID[strings.ToLower(name)]; c != nil {
		return c
	}
	return ix.byKey[matchKey(name)]
}
