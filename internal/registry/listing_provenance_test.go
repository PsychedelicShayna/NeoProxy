package registry

import (
	"testing"

	"github.com/tidwall/gjson"
)

// A listed row keeps what its listing stated and yields to the live
// reference only what its mapper took from the bundled row: a limit the
// listing reports is the listing's; a limit it omits, and a price it does
// not report, are the bundle's.
func TestListingSpecsRecordWhatTheBundleSupplied(t *testing.T) {
	neopiCompletionsOnce.Do(loadNeoPiCompletionsCatalogs)
	rows := neopiCompletionsRows["groq"]
	if len(rows) == 0 {
		t.Fatal("no bundled groq rows")
	}
	id := rows[0].ID
	entry := gjson.Parse(`{"id":"` + id + `","context_length":64000,"max_completion_tokens":16000}`)
	specs, _ := neoPiListingSpecs("groq", "https://api.groq.com/openai/v1", []gjson.Result{entry}, nil)
	if len(specs) != 1 {
		t.Fatalf("specs = %d", len(specs))
	}
	got := specs[0]
	if got.contextWindow != 64000 || got.inherited.contextWindow || got.inherited.maxTokens {
		t.Errorf("listed limits %d/%d marked inherited: %+v", got.contextWindow, got.maxTokens, got.inherited)
	}
	if !got.inherited.input || !got.inherited.output {
		t.Errorf("bundled price not marked inherited: %+v", got.inherited)
	}

	bare := gjson.Parse(`{"id":"` + id + `"}`)
	specs, _ = neoPiListingSpecs("groq", "https://api.groq.com/openai/v1", []gjson.Result{bare}, nil)
	if !specs[0].inherited.contextWindow || !specs[0].inherited.maxTokens {
		t.Errorf("bundled limits of a bare listing not marked inherited: %+v", specs[0].inherited)
	}
}
