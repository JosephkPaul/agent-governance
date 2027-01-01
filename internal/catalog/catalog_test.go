package catalog

import (
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func TestClassify(t *testing.T) {
	for license, want := range map[string]Class{
		"MIT": OpenSource, "Apache 2.0": OpenSource, "apache-2.0": OpenSource, "MIT License": OpenSource, "MIT AND Apache-2.0": OpenSource,
		"AGPL-3.0": OpenSource, "OpenMDW-1.1": Permissive, "MIT AND CC-BY-4.0": Permissive,
		"CC-BY-NC-4.0": Restricted, "Modified MIT": Restricted, "Kimi K3 License": Restricted, "Llama 4 Community License": Restricted,
		"MIT AND Custom": Restricted, "": Unknown, " ": Unknown,
	} {
		if got := Classify(license); got != want {
			t.Errorf("Classify(%q) = %s, want %s", license, got, want)
		}
	}
}

func TestMatchFindsServerNames(t *testing.T) {
	cards, err := Seed()
	if err != nil {
		t.Fatal(err)
	}
	ix := NewIndex(cards)
	for name, want := range map[string]string{
		"gemma4:e4b-it-qat":                   "google/gemma-4-e4b-it",
		"bge-m3:latest":                       "baai/bge-m3",
		"nomic-embed-text:v1.5":               "nomic-ai/nomic-embed-text-v1.5",
		"qwen3-embedding:0.6b":                "alibaba/qwen3-embedding-0.6b",
		"gpt-oss:20b":                         "openai/gpt-oss-20b",
		"openai/gpt-oss-120b":                 "openai/gpt-oss-120b",
		"qwen3:8b-q4_K_M":                     "alibaba/qwen3-8b",
		"Qwen/Qwen3-30B-A3B-Instruct-2507":    "alibaba/qwen3-30b-a3b-instruct-2507",
		"deepseek-ai/DeepSeek-V4.1-Flash-FP8": "deepseek/deepseek-v4.1-flash",
		"Qwen4-35B-A3B-Q4_K_M.gguf":           "alibaba/qwen4-35b-a3b",
		"llama3.2:3b":                         "meta/llama-3.2-3b-instruct",
	} {
		got := ix.Match(name)
		if got == nil || got.ID != want {
			t.Errorf("Match(%q) = %v, want %s", name, got, want)
		}
	}
	for _, name := range []string{"qwen3.8:b", "my-finetune", ""} {
		if got := ix.Match(name); got != nil {
			t.Errorf("Match(%q) = %s, want no match", name, got.ID)
		}
	}
}

func TestPriorsRankModelsPlausibly(t *testing.T) {
	cards, err := Seed()
	if err != nil {
		t.Fatal(err)
	}
	priors := Priors(cards)
	for _, pair := range [][2]string{
		{"deepseek/deepseek-v4.1-flash-1214", "openai/gpt-oss-20b"},
		{"openai/gpt-oss-120b", "openai/gpt-oss-20b"},
		{"google/gemma-4-31b-it", "google/gemma-4-e4b-it"},
		{"alibaba/qwen3.5-4b", "alibaba/qwen3.5-2b"},
		{"alibaba/qwen3.5-2b", "alibaba/qwen3.5-0.8b"},
		{"google/gemma-4-e4b-it", "google/gemma-4-e2b-it"},
	} {
		strong, weak := priors[pair[0]], priors[pair[1]]
		if strong.Skill[Coding] <= weak.Skill[Coding] {
			t.Errorf("coding: %s (%.2f) must rank above %s (%.2f)", pair[0], strong.Skill[Coding], pair[1], weak.Skill[Coding])
		}
	}
	for id, p := range priors {
		for skill, v := range p.Skill {
			if !(v >= 0.35 && v <= 0.85) {
				t.Fatalf("%s %s: prior %v is out of range", id, skill, v)
			}
		}
	}
	if len(priors) != len(cards) {
		t.Errorf("got %d priors for %d cards", len(priors), len(cards))
	}
}

func TestParseKeepsOnlyOpenModels(t *testing.T) {
	cards, err := Parse([]byte(`{
		"models": {
			"Lab/Open": {"name":"Open","open_weights":true,"license":"MIT","release_date":"2026-01-02","tool_call":true,
				"modalities":{"input":["text","image/png","image/webp"],"output":["text"]},"limit":{"context":1000,"output":10},
				"benchmarks":[{"name":"SWE","version":"2","score":50},{"name":"IQ","version":3,"score":1}]},
			"lab/closed": {"name":"Closed","open_weights":false,"modalities":{"input":["text"],"output":["text"]}},
			"lab/image": {"name":"Image","open_weights":true,"modalities":{"input":["text"],"output":["image"]}}
		},
		"providers": {
			"a": {"models":{"x":{"canonical_model_id":"Lab/Open","cost":{"input":1,"output":4,"cache_read":0.1}}}},
			"b": {"models":{"y":{"canonical_model_id":"Lab/Open","cost":{"input":3,"output":8}}}}
		}}`))
	if err != nil || len(cards) != 1 {
		t.Fatalf("got %+v, %v", cards, err)
	}
	c := cards[0]
	if c.ID != "lab/open" || c.Price != (Price{In: 2, Cached: 1.55, Out: 6}) || len(c.Inputs) != 2 || c.Benchmarks[0].Name != "SWE 2" || c.Benchmarks[1].Name != "IQ 3" {
		t.Errorf("got %+v", c)
	}
	if _, err := Parse([]byte(`{"models":{}}`)); err == nil {
		t.Error("an empty catalogue must be refused, so that a bad download never clears the database")
	}
}

func TestSyncAddsUpdatesAndKeepsDecisions(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		c, ctx := New(db), t.Context()
		card := Card{ID: "lab/a", Name: "A", Kind: Chat, License: "MIT", Released: "2026-01-01"}
		added, err := c.Sync(ctx, "test", []Card{card})
		if err != nil || len(added) != 1 {
			t.Fatalf("got %v, %v", added, err)
		}
		if err := c.Decide(ctx, "user:a", "lab/a", Approved, "good"); err != nil {
			t.Fatal(err)
		}
		if err := c.PutCustom(ctx, "user:a", Card{ID: "Us/Tuned", Kind: Chat, License: "Apache-2.0"}); err != nil {
			t.Fatal(err)
		}
		card.License = "Custom"
		added, err = c.Sync(ctx, "test", []Card{card, {ID: "us/tuned", Name: "Impostor"}, {ID: "lab/b", Released: "2026-02-01"}})
		if err != nil || len(added) != 1 || added[0] != "lab/b" {
			t.Fatalf("got %v, %v", added, err)
		}
		models, err := c.List(ctx)
		if err != nil || len(models) != 3 {
			t.Fatalf("got %d models, %v", len(models), err)
		}
		byID := make(map[string]Model)
		for _, m := range models {
			byID[m.ID] = m
		}
		if m := byID["lab/a"]; m.Lifecycle != Approved || m.Card.V.Class() != Restricted {
			t.Errorf("a refresh must update the card and keep the decision, got %+v", m)
		}
		if m := byID["us/tuned"]; m.Card.V.Name != "us/tuned" {
			t.Errorf("a refresh must not replace a custom card, got %+v", m)
		}
	})
}

func TestUpgradesStayInFamilyAndLicence(t *testing.T) {
	cards := []Card{
		{ID: "lab/one", Family: "f", Kind: Chat, License: "MIT", Released: "2026-01-01"},
		{ID: "lab/two", Family: "f", Kind: Chat, License: "MIT", Released: "2026-06-01"},
		{ID: "lab/three", Family: "f", Kind: Chat, License: "Custom", Released: "2026-09-01"},
		{ID: "lab/other", Family: "g", Kind: Chat, License: "MIT", Released: "2026-09-01"},
	}
	priors := map[string]Prior{}
	for i, c := range cards {
		priors[c.ID] = Prior{Skill: map[string]float64{General: 0.5 + 0.1*float64(i)}}
	}
	got := Upgrades(cards, priors, []string{"lab/one"}, []Class{OpenSource})
	if len(got) != 1 || got[0].To != "lab/two" {
		t.Fatalf("got %+v, want lab/two", got)
	}
}
