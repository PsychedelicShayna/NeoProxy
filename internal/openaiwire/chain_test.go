package openaiwire

import (
	"encoding/json"
	"testing"
)

func completedTurn(id string) *chainOutput {
	output := &chainOutput{}
	output.reset()
	output.responseID = id
	output.items = []json.RawMessage{json.RawMessage(`{"id":"msg_` + id + `","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}`)}
	return output
}

// A turn the previous account started cannot publish its response as the
// baseline once the conversation has moved to another account: the new
// account's next turn replays in full instead of chaining onto a response it
// cannot resolve.
func TestChainIgnoresTurnsFromBeforeAnAccountReset(t *testing.T) {
	record := NewResponsesRecord()
	chain := record.Chain("https://api.openai.com/v1", "gpt-5.5", "session")
	first := []byte(`{"model":"gpt-5.5","input":[{"role":"user","content":"one"}]}`)
	params, _, _, epoch := chain.open(first)
	chain.complete(params, completedTurn("resp_a1"), false, true, epoch)

	// An account-A turn is in flight when the conversation moves to account B.
	second := []byte(`{"model":"gpt-5.5","input":[{"role":"user","content":"one"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]},{"role":"user","content":"two"}]}`)
	inflightParams, _, previous, inflightEpoch := chain.open(second)
	if previous != "resp_a1" {
		t.Fatalf("account A turn previous = %q, want resp_a1", previous)
	}
	record.ResetAccount()
	chain.complete(inflightParams, completedTurn("resp_a2"), true, true, inflightEpoch)

	if _, _, previous, _ = chain.open(second); previous != "" {
		t.Fatalf("account B chained onto account A's %q", previous)
	}
}
