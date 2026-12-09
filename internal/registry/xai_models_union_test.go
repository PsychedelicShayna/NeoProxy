package registry

import "testing"

// An xAI sign-in's catalog keeps its known models whatever the listing says:
// an empty or forgetful /v1/models roster still serves every curated chat
// model, and a newly announced id joins them.
func TestXaiOAuthModelsKeepTheKnownCatalogBesideTheListing(t *testing.T) {
	seeded := XaiOAuthModels(nil)
	if len(seeded) == 0 {
		t.Fatal("no curated xAI models")
	}
	if got := XaiOAuthModels([]string{}); len(got) != len(seeded) {
		t.Fatalf("empty listing served %d models, want the %d known ones", len(got), len(seeded))
	}
	got := XaiOAuthModels([]string{"grok-next-preview"})
	if len(got) != len(seeded)+1 || got[len(got)-1].ID != "grok-next-preview" {
		t.Fatalf("listing with a new id served %d models (last %s), want the known ones plus it", len(got), got[len(got)-1].ID)
	}
}
