package match

import (
	"slices"
	"testing"
)

func TestTerms(t *testing.T) {
	for text, want := range map[string][]string{
		"getUserInvoices":                 {"get", "user", "invoice"},
		"get_user_invoice":                {"get", "user", "invoice"},
		"HTTPServer parses the replies":   {"http", "server", "parse", "reply"},
		"Searches boxes, status & access": {"search", "box", "status", "access"},
		"Große Übersicht":                 {"große", "übersicht"},
	} {
		if got := Terms(text); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

func TestSearch(t *testing.T) {
	x := NewIndex([][]string{
		Terms("create_issue Opens an issue in the bug tracker"),
		Terms("get_weather Returns the weather forecast for a city"),
		Terms("list_issues Lists the open issues of a repository"),
	})
	hits := x.Search(Terms("list open issues"), 5)
	if len(hits) != 2 || hits[0].Doc != 2 || hits[1].Doc != 0 {
		t.Errorf("got %+v", hits)
	}
	if got := x.Search(Terms("calendar"), 5); len(got) != 0 {
		t.Errorf("got %+v", got)
	}
}

func TestSimilarity(t *testing.T) {
	x := NewIndex([][]string{
		Terms("Answers customer questions about invoices and refunds"),
		Terms("Answers questions of customers on refunds and invoices by mail"),
		Terms("Reviews pull requests in the payment repository"),
		nil,
	})
	if same, other := x.Similarity(0, 1), x.Similarity(0, 2); same < 0.6 || other > 0.1 {
		t.Errorf("got %.2f and %.2f", same, other)
	}
	if got := x.Similarity(0, 0); got < 0.999 {
		t.Errorf("a text must be equal to itself, got %v", got)
	}
	if got := x.Similarity(0, 3); got != 0 {
		t.Errorf("got %v", got)
	}
}
