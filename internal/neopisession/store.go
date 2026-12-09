// Package neopisession is NeoPi's auth-gateway session-state store
// (packages/ai/src/auth-gateway/session-state.ts): the provider state a
// provider keeps across turns of one conversation, owned by the server
// because a client cannot bring its own.
//
// It is an LRU with a hard ceiling that closes every record it drops, and it
// only ever drops an entry no request is holding: closing a live entry would
// tear down state an in-flight stream is still using.
package neopisession

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
)

// MaxSessions is AUTH_GATEWAY_MAX_SESSION_STATES.
const MaxSessions = 256

// Record is one provider's retained state (ProviderSessionState).
type Record interface {
	// Close drops everything the record holds; called when the entry is evicted.
	Close()
	// ResetAccount drops the account-dependent part of the record
	// (resetAccountScopedProviderSessionState) when the session's credential
	// now resolves to a different account.
	ResetAccount()
}

// States is the provider-session map one conversation hands its provider.
type States struct {
	mu      sync.Mutex
	records map[string]Record
}

// Get returns the record stored under key, creating it with create on first use.
func (s *States) Get(key string, create func() Record) Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	if record, ok := s.records[key]; ok {
		return record
	}
	if s.records == nil {
		s.records = map[string]Record{}
	}
	record := create()
	s.records[key] = record
	return record
}

func (s *States) each(fn func(Record)) {
	s.mu.Lock()
	records := make([]Record, 0, len(s.records))
	for _, record := range s.records {
		records = append(records, record)
	}
	s.mu.Unlock()
	for _, record := range records {
		fn(record)
	}
}

func (s *States) close() {
	s.each(Record.Close)
	s.mu.Lock()
	s.records = nil
	s.mu.Unlock()
}

// Request is AuthGatewaySessionStateRequest: everything the store needs to
// place one request on a retained session.
type Request struct {
	// ClientKey is the client's own session key (prompt_cache_key); empty when
	// it sent none. A supplied key is authoritative.
	ClientKey string
	Provider  string
	Model     string
	// SystemPrompt is context.systemPrompt joined with "\n\n"; ToolsJSON is
	// JSON.stringify(context.tools), empty without tools. Messages holds each
	// message's role + content (cursorwire.MessageJSON). All three are used
	// only without a client key, to place the request on the conversation it
	// continues.
	SystemPrompt string
	ToolsJSON    string
	Messages     []string
	// Account is the stable identity of the account the credential resolved to.
	Account string
	// Client scopes the session to one downstream caller: its conversations
	// never share retained state with another caller's, or with unscoped
	// traffic, even when their keys or histories match.
	Client string
}

type session struct {
	key        string
	states     *States
	account    string
	generation uint64
	leases     int
}

// Store is AuthGatewaySessionStateStore: bounded per-conversation provider
// state. The recency order is acquisition order.
type Store struct {
	mu       sync.Mutex
	max      int
	order    *list.List
	sessions map[string]*list.Element
}

// NewStore returns a store retaining at most max idle sessions.
func NewStore(max int) *Store {
	if max < 1 {
		max = MaxSessions
	}
	return &Store{max: max, order: list.New(), sessions: map[string]*list.Element{}}
}

// Len is the number of retained sessions.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Len()
}

// Lease is one request's claim on a retained session. Release must run for
// every outcome of the request; until then the entry cannot be evicted.
type Lease struct {
	store      *Store
	session    *session
	generation uint64
	released   bool
}

// WithCurrentAccount binds provider state while the lease still belongs to the
// current account generation. Bind must not perform I/O or call Store methods.
func (l *Lease) WithCurrentAccount(bind func(*States)) {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	if !l.released && l.generation == l.session.generation {
		bind(l.session.states)
	}
}

// UpdateAccount resets the account-scoped records when an in-request retry
// switches the session to a sibling credential. The reset happens with the
// store locked, so no request can claim the session for the new account and
// see the old account's state before it is gone.
func (l *Lease) UpdateAccount(account string) {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	if l.session.account != account {
		l.session.account = account
		l.session.generation++
		l.session.states.each(Record.ResetAccount)
	}
	l.generation = l.session.generation
}

// Release gives up this request's claim. It is idempotent.
func (l *Lease) Release() {
	l.store.mu.Lock()
	if l.released {
		l.store.mu.Unlock()
		return
	}
	l.released = true
	l.session.leases--
	var evicted []*session
	if l.session.leases == 0 {
		evicted = l.store.evictLocked()
	}
	l.store.mu.Unlock()
	closeAll(evicted)
}

// Acquire claims the session for one request, created on first use. A keyless
// conversation that grew is placed on the entry of its nearest ancestor,
// which moves forward onto this request's key.
func (s *Store) Acquire(request Request) *Lease {
	keys := sessionKeys(request)
	s.mu.Lock()
	claimed, reset := s.claimLocked(keys, request.Account)
	var evicted []*session
	if reset {
		// Under the store lock: a concurrent claim for the same account must
		// find the state already reset, not skip the reset because the
		// account field already matches.
		claimed.states.each(Record.ResetAccount)
	} else {
		evicted = s.evictLocked()
	}
	lease := &Lease{store: s, session: claimed, generation: claimed.generation}
	s.mu.Unlock()
	closeAll(evicted)
	return lease
}

// claimLocked resolves keys to an entry, reusing the nearest ancestor, marks it
// most recently used and takes the claim. reset reports a reused entry whose
// account changed; a new entry is reported with reset false so the caller
// enforces the ceiling (a new entry is never a candidate for its own room).
func (s *Store) claimLocked(keys []string, account string) (claimed *session, reset bool) {
	key := keys[0]
	for _, candidate := range keys {
		element, ok := s.sessions[candidate]
		if !ok {
			continue
		}
		existing := element.Value.(*session)
		s.order.Remove(element)
		delete(s.sessions, candidate)
		existing.key = key
		s.sessions[key] = s.order.PushBack(existing)
		existing.leases++
		if existing.account != account {
			existing.account = account
			existing.generation++
			return existing, true
		}
		return existing, false
	}
	created := &session{key: key, states: &States{}, account: account, leases: 1}
	s.sessions[key] = s.order.PushBack(created)
	return created, false
}

// evictLocked enforces the ceiling against entries no request holds, least
// recently acquired first. Live entries are skipped, so the store can sit
// above its bound until their requests release.
func (s *Store) evictLocked() []*session {
	var evicted []*session
	for element := s.order.Front(); element != nil && s.order.Len() > s.max; {
		next := element.Next()
		if victim := element.Value.(*session); victim.leases == 0 {
			s.order.Remove(element)
			delete(s.sessions, victim.key)
			evicted = append(evicted, victim)
		}
		element = next
	}
	return evicted
}

func closeAll(sessions []*session) {
	for _, victim := range sessions {
		victim.states.close()
	}
}

// sessionKeys is sessionKeys: the index keys this request may be placed on,
// most specific first. Scoped keys carry their own leading tag, so none can
// equal an unscoped one.
func sessionKeys(request Request) []string {
	keys := conversationKeys(request)
	if request.Client == "" {
		return keys
	}
	for i := range keys {
		keys[i] = "s\x00" + request.Client + "\x00" + keys[i]
	}
	return keys
}

// conversationKeys is conversationKeys: with a client key, provider + model +
// key; without one, a running hash over (provider, model, system, tools) and
// then every message, one key per message, newest first.
func conversationKeys(request Request) []string {
	scope := request.Provider + "\x00" + request.Model
	if request.ClientKey != "" {
		return []string{"c\x00" + scope + "\x00" + request.ClientKey}
	}
	// Each component is its own hash step over the previous digest, so no
	// component can forge another's boundary.
	hash := step(step(step(nil, scope), request.SystemPrompt), request.ToolsJSON)
	if len(request.Messages) == 0 {
		return []string{"h\x00" + scope + "\x00" + hex.EncodeToString(hash)}
	}
	keys := make([]string, len(request.Messages))
	for i, message := range request.Messages {
		hash = step(hash, message)
		keys[len(keys)-1-i] = "h\x00" + scope + "\x00" + hex.EncodeToString(hash)
	}
	return keys
}

func step(seed []byte, component string) []byte {
	h := sha256.New()
	h.Write(seed)
	h.Write([]byte(component))
	return h.Sum(nil)
}
