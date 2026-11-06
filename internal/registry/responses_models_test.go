package registry

import (
	"encoding/json"
	"os"
	"testing"
)

type responsesProfilesFixture struct {
	Seeds     map[string][]NeoPiModel `json:"seeds"`
	Excluded  map[string]map[string]bool
	Discovery []struct {
		Provider string `json:"provider"`
		Name     string `json:"name"`
		// Source is the model manager's result source: "provider" when it
		// fetched the roster, otherwise discovery was skipped (Bedrock Mantle
		// without a bearer) and the seed is the result.
		Source    string `json:"source"`
		RosterRaw []struct {
			ID                  string `json:"id"`
			Name                string `json:"name"`
			ContextLength       int    `json:"context_length"`
			MaxCompletionTokens int    `json:"max_completion_tokens"`
		} `json:"rosterRaw"`
		Models []NeoPiModel `json:"models"`
	} `json:"discovery"`
}

func loadResponsesProfiles(t *testing.T) responsesProfilesFixture {
	t.Helper()
	raw, err := os.ReadFile("../runtime/executor/testdata/responses_npi_profiles.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture responsesProfilesFixture
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func marshalRow(t *testing.T, row NeoPiModel) string {
	t.Helper()
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The embedded seeds are the rows NeoPi's catalog resolves.
func TestResponsesSeedsMatchNeoPi(t *testing.T) {
	fixture := loadResponsesProfiles(t)
	for provider, want := range fixture.Seeds {
		got := ResponsesSeed(provider)
		if len(got) != len(want) {
			t.Fatalf("%s: %d seeds, NeoPi %d", provider, len(got), len(want))
		}
		for i := range want {
			if marshalRow(t, got[i]) != marshalRow(t, want[i]) {
				t.Errorf("%s/%s seed differs", provider, want[i].ID)
			}
		}
	}
}

// Every scripted roster resolves to the rows NeoPi's own model manager returns.
func TestResponsesDiscoveryMatchesNeoPi(t *testing.T) {
	fixture := loadResponsesProfiles(t)
	if len(fixture.Discovery) == 0 {
		t.Fatal("no discovery scenarios")
	}
	for _, scenario := range fixture.Discovery {
		t.Run(scenario.Provider+"/"+scenario.Name, func(t *testing.T) {
			var listed []DiscoveredResponsesModel
			if scenario.Source == "provider" {
				listed = []DiscoveredResponsesModel{}
				for _, entry := range scenario.RosterRaw {
					listed = append(listed, DiscoveredResponsesModel{ID: entry.ID, Name: entry.Name, ContextLength: entry.ContextLength, MaxCompletionTokens: entry.MaxCompletionTokens})
				}
			}
			got := ResponsesNeoPiModels(scenario.Provider, listed)
			if len(got) != len(scenario.Models) {
				ids := func(rows []NeoPiModel) (out []string) {
					for _, row := range rows {
						out = append(out, row.ID)
					}
					return
				}
				t.Fatalf("got %v, NeoPi %v", ids(got), ids(scenario.Models))
			}
			for i := range got {
				if g, w := marshalRow(t, got[i]), marshalRow(t, scenario.Models[i]); g != w {
					t.Errorf("row %d (%s)\ngot  %s\nwant %s", i, scenario.Models[i].ID, g, w)
				}
			}
		})
	}
}

func TestResponsesExclusionMatchesNeoPi(t *testing.T) {
	fixture := loadResponsesProfiles(t)
	for provider, probes := range fixture.Excluded {
		for id, want := range probes {
			if got := IsResponsesExcluded(provider, id); got != want {
				t.Errorf("%s/%s excluded = %v, NeoPi %v", provider, id, got, want)
			}
		}
	}
}

// OpenAI's catalog is the union of every id the API announces and every known
// model: a known model the listing leaves out (pulled from discoverability,
// or never announced) stays servable, and an id no catalog knows yet is
// offered too, keeping the listing's limits.
func TestOpenAIDiscoveryIsTheUnionOfListingAndCatalog(t *testing.T) {
	seeds := ResponsesSeed(ResponsesOpenAI)
	if len(seeds) == 0 {
		t.Fatal("no OpenAI catalog rows")
	}
	omitted := seeds[len(seeds)-1].ID
	listed := []DiscoveredResponsesModel{{ID: seeds[0].ID}, {ID: "gpt-unannounced-preview", ContextLength: 512000, MaxCompletionTokens: 64000}}
	rows := ResponsesNeoPiModels(ResponsesOpenAI, listed)
	byID := map[string]NeoPiModel{}
	for _, row := range rows {
		byID[row.ID] = row
	}
	if len(rows) != len(seeds)+1 {
		t.Fatalf("rows = %d, want every known model plus the new one (%d)", len(rows), len(seeds)+1)
	}
	if _, ok := byID[omitted]; !ok {
		t.Errorf("known model %s left out of the listing was dropped", omitted)
	}
	added, ok := byID["gpt-unannounced-preview"]
	if !ok {
		t.Fatal("announced id missing from the catalog")
	}
	if added.ContextWindow != 512000 || added.MaxTokens != 64000 || added.Provider != ResponsesOpenAI || added.API != "openai-responses" {
		t.Errorf("announced row = %+v", added)
	}
	if row := ResponsesNeoPiModel(ResponsesOpenAI, omitted, listed); row == nil {
		t.Errorf("known model %s does not resolve for a request", omitted)
	}
}

// The Responses catalog carries each row's token tariff, so usage on an
// OpenAI key is priced, discovered rows built on a known row included.
func TestResponsesRowsCarryTheirTariff(t *testing.T) {
	row := ResponsesNeoPiModel(ResponsesOpenAI, "gpt-5.5", []DiscoveredResponsesModel{{ID: "gpt-5.5"}})
	cost, ok := row.TokenCost()
	if !ok || cost != (NeoPiCost{Input: 5, Output: 30, CacheRead: 0.5}) {
		t.Fatalf("gpt-5.5 tariff = %+v (priced %v)", cost, ok)
	}
}
