package neopisession

import "testing"

// lockProbe is a record whose account reset reports whether the store was
// locked while it ran.
type lockProbe struct {
	store         *Store
	unlockedReset bool
}

func (p *lockProbe) Close() {}

func (p *lockProbe) ResetAccount() {
	if p.store.mu.TryLock() {
		p.unlockedReset = true
		p.store.mu.Unlock()
	}
}

// An account change resets the retained records with the store locked, both
// on acquire and on an in-request credential switch: a concurrent claim for
// the new account cannot reach the old account's state before it is gone,
// nor skip the reset because the session's account already matches.
func TestStoreResetsAccountStateUnderTheStoreLock(t *testing.T) {
	store := NewStore(MaxSessions)
	probe := &lockProbe{store: store}
	request := Request{Provider: "openai", Model: "gpt-5.5", ClientKey: "conv", Account: "a"}
	lease := store.Acquire(request)
	lease.WithCurrentAccount(func(states *States) {
		states.Get("provider", func() Record { return probe })
	})
	lease.Release()

	request.Account = "b"
	lease = store.Acquire(request)
	if probe.unlockedReset {
		t.Fatal("acquire reset the account state after releasing the store lock")
	}
	lease.UpdateAccount("c")
	lease.Release()
	if probe.unlockedReset {
		t.Fatal("an in-request account switch reset the state without the store lock")
	}
}

// record counts what the store does to one provider record.
type record struct{ closed, resets int }

func (r *record) Close()        { r.closed++ }
func (r *record) ResetAccount() { r.resets++ }

func claim(store *Store, request Request) (*Lease, *record) {
	lease := store.Acquire(request)
	var state *record
	lease.WithCurrentAccount(func(states *States) {
		state = states.Get("provider", func() Record { return &record{} }).(*record)
	})
	return lease, state
}

func conversation(messages ...string) Request {
	return Request{Provider: "openai", Model: "gpt-5.5", SystemPrompt: "terse", Messages: messages, Account: "a"}
}

// A keyless conversation's next turn extends its history and lands on the
// same retained state; a sibling branch of the same ancestor starts clean
// once the first branch has moved the entry forward.
func TestStoreFollowsConversationAndSeparatesBranches(t *testing.T) {
	store := NewStore(MaxSessions)
	first, state := claim(store, conversation("u1"))
	first.Release()

	second, continued := claim(store, conversation("u1", "a1", "u2"))
	second.Release()
	if continued != state {
		t.Fatal("the next turn did not continue the conversation's state")
	}

	branch, other := claim(store, conversation("u1", "a1", "other"))
	branch.Release()
	if other == state {
		t.Fatal("a sibling branch shared the first branch's state")
	}

	third, again := claim(store, conversation("u1", "a1", "u2", "a2", "u3"))
	third.Release()
	if again != state {
		t.Fatal("the first branch lost its state to the sibling")
	}
}

// Eviction takes the least recently used idle entry and closes it, never one
// a request still holds; the store sits above its ceiling until that
// request releases.
func TestStoreNeverEvictsLeasedEntries(t *testing.T) {
	store := NewStore(2)
	held, heldState := claim(store, conversation("held"))
	idle, idleState := claim(store, conversation("idle"))
	idle.Release()

	third, _ := claim(store, conversation("third"))
	defer third.Release()
	if idleState.closed != 1 {
		t.Fatalf("idle entry closed %d times, want 1", idleState.closed)
	}
	if heldState.closed != 0 {
		t.Fatal("a leased entry was evicted")
	}

	// With every entry held the store sits above its ceiling; the first
	// release makes the least recently used entry the victim.
	fourth, fourthState := claim(store, conversation("fourth"))
	if heldState.closed != 0 || store.Len() != 3 {
		t.Fatalf("held entries: closed=%d size=%d; want 0 and 3", heldState.closed, store.Len())
	}
	held.Release()
	if heldState.closed != 1 || store.Len() != 2 {
		t.Fatalf("after release: closed=%d size=%d, want 1 and 2", heldState.closed, store.Len())
	}
	fourth.Release()
	if fourthState.closed != 0 {
		t.Fatal("the most recently used entry was evicted")
	}
}

// A different account on a retained conversation resets its account-scoped
// state, on acquire and on an in-request credential switch, and only then.
func TestStoreResetsAccountScopedStateOnAccountChange(t *testing.T) {
	store := NewStore(MaxSessions)
	request := Request{Provider: "openai", Model: "gpt-5.5", ClientKey: "conv", Account: "a"}
	lease, state := claim(store, request)
	lease.UpdateAccount("a")
	lease.UpdateAccount("b")
	lease.Release()
	if state.resets != 1 {
		t.Fatalf("resets after in-request switch = %d, want 1", state.resets)
	}

	request.Account = "a"
	lease, _ = claim(store, request)
	lease.Release()
	if state.resets != 2 {
		t.Fatalf("resets after acquiring with the other account = %d, want 2", state.resets)
	}
	lease, _ = claim(store, request)
	lease.Release()
	if state.resets != 2 {
		t.Fatalf("same account reset the state again: %d", state.resets)
	}
}

// Conversations are scoped by client key, by model and by downstream caller:
// none of them share retained state even when their histories match.
func TestStoreScopesConversations(t *testing.T) {
	store := NewStore(MaxSessions)
	base := conversation("u1")
	_, state := claim(store, base)
	for name, request := range map[string]Request{
		"client key": func() Request { r := base; r.ClientKey = "conv"; return r }(),
		"model":      func() Request { r := base; r.Model = "gpt-4.1"; return r }(),
		"caller":     func() Request { r := base; r.Client = "caller-b"; return r }(),
	} {
		if _, other := claim(store, request); other == state {
			t.Errorf("%s: shared another conversation's state", name)
		}
	}
	if _, same := claim(store, base); same != state {
		t.Error("the same conversation did not find its state")
	}
}

func TestLeaseCannotBindAfterAccountChanges(t *testing.T) {
	store := NewStore(MaxSessions)
	request := Request{Provider: "openai", Model: "gpt-5.5", ClientKey: "conv", Account: "a"}
	first := store.Acquire(request)
	defer first.Release()

	request.Account = "b"
	second := store.Acquire(request)
	defer second.Release()
	first.WithCurrentAccount(func(*States) {
		t.Fatal("an older lease bound retained state after the account changed")
	})

	request.Account = "a"
	third := store.Acquire(request)
	defer third.Release()
	first.WithCurrentAccount(func(*States) {
		t.Fatal("an older lease bound retained state after switching back")
	})
	bound := false
	third.WithCurrentAccount(func(*States) { bound = true })
	if !bound {
		t.Fatal("the current lease could not bind retained state")
	}
}
