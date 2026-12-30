package main

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
)

// runCatalog converts a models.dev catalogue to the file that is embedded in
// the binary. A scheduled workflow uses it to propose updates.
func runCatalog(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("catalog", flag.ContinueOnError)
	from := fs.String("from", config.Default().Catalog.URL, "URL or file to read")
	out := fs.String("out", "internal/catalog/seed.json", "file to write")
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
	// One model per line keeps diffs readable.
	var b bytes.Buffer
	b.WriteString("[\n")
	for i := range cards {
		line, err := json.Marshal(cards[i], json.Deterministic(true))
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
