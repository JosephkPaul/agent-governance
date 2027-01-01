package main

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
)

// runCatalog converts a models.dev catalogue to the file that is embedded in
// the binary. Models that the file already lists stay in it. A scheduled
// workflow uses this to keep the list current.
func runCatalog(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("catalog", flag.ContinueOnError)
	from := fs.String("from", config.Default().Catalog.URL, "URL or file to read")
	out := fs.String("out", "internal/catalog/seed.json", "file to update")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var cards []catalog.Card
	raw, err := os.ReadFile(*from)
	if err == nil {
		cards, err = catalog.Parse(raw)
	} else {
		cards, err = catalog.Fetch(ctx, &http.Client{Timeout: 2 * time.Minute}, *from)
	}
	if err != nil {
		return err
	}
	if raw, err = os.ReadFile(*out); err == nil {
		var old []catalog.Card
		if err := json.Unmarshal(raw, &old); err != nil {
			return fmt.Errorf("%s is not a catalogue: %w", *out, err)
		}
		cards = catalog.Merge(old, cards)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// One model per line keeps diffs readable.
	var b bytes.Buffer
	b.WriteString("[\n")
	for i := range cards {
		line, err := json.Marshal(cards[i])
		if err != nil {
			return err
		}
		b.Write(line)
		if i < len(cards)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("]\n")
	if err := os.WriteFile(*out, b.Bytes(), 0o644); err != nil { //nolint:gosec // a public file
		return err
	}
	fmt.Printf("wrote %d open-weight models to %s\n", len(cards), *out)
	return nil
}
