package wsaa

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	afipkit "github.com/lukcba-developers/go-afip-kit"
	"github.com/lukcba-developers/go-afip-kit/cert"
	"github.com/lukcba-developers/go-afip-kit/soap"
)

func renew(cc *CachedClient, rejected string) (*TokenAcceso, error) {
	return cc.Renew(context.Background(), fixtureCert, fixtureKey, testCUIT, "wsfe", true, &TokenAcceso{Token: rejected})
}

func wantToken(t *testing.T, what, want string, tok *TokenAcceso, err error) {
	t.Helper()
	if err != nil || tok == nil || tok.Token != want {
		t.Fatalf("%s: got %v, %v; want %s", what, tok, err, want)
	}
}

// AFIP rejected the stored token (600) and the renewed one could not be saved:
// the stored one still looks fresh, but the renewed one must win and survive.
func TestUnsavedToken_WinsOverRejectedStoredToken(t *testing.T) {
	fake := &seqAuthenticator{}
	store := newStrictStore()
	storeToken(t, store, "rechazado", 11*time.Hour)
	store.failSets = 5
	cc := NewCachedClient(nil, store)
	cc.client = fake

	tok, err := renew(cc, "rechazado")
	wantToken(t, "renew", "tok-1", tok, err)
	tok, err = authenticate(context.Background(), cc)
	wantToken(t, "authenticate after the renewal", "tok-1", tok, err)
	tok, err = renew(cc, "uno anterior")
	wantToken(t, "late renew with an older token", "tok-1", tok, err)

	waitFor(t, "the token to be saved once the store recovers", func() bool {
		tok, err := authenticate(context.Background(), cc)
		wantToken(t, "authenticate", "tok-1", tok, err)
		stored, _ := store.Get(context.Background(), testKey(t, testCUIT, true))
		return stored != nil && stored.Token == "tok-1"
	})
	if n := atomic.LoadInt32(&fake.calls); n != 1 {
		t.Errorf("expected 1 LoginCms, got %d", n)
	}
}

// Another replica stored a newer token meanwhile: the unsaved one must not
// replace it.
func TestUnsavedToken_DoesNotOverwriteNewerToken(t *testing.T) {
	store := newStrictStore()
	store.failSets = 1
	cc := NewCachedClient(nil, store, WithRenewalMargin(13*time.Hour)) // every token is due for renewal
	cc.client = &seqAuthenticator{}
	tok, err := authenticate(context.Background(), cc)
	wantToken(t, "first login", "tok-1", tok, err)

	storeToken(t, store.MemoryStore, "mas nuevo", 12*time.Hour+30*time.Minute)
	cc.client = &seqAuthenticator{err: &soap.Fault{Code: "ns1:coe.alreadyAuthenticated"}}
	tok, err = authenticate(context.Background(), cc)
	wantToken(t, "authenticate", "mas nuevo", tok, err)
	stored, _ := store.Get(context.Background(), testKey(t, testCUIT, true))
	wantToken(t, "store", "mas nuevo", stored, nil)
}

// flakyStore fails or panics on the Get calls listed in onGet (1-based).
type flakyStore struct {
	*MemoryStore
	gets  int32
	onGet map[int32]func() error
}

func (s *flakyStore) Get(ctx context.Context, key string) (*TokenAcceso, error) {
	if f := s.onGet[atomic.AddInt32(&s.gets, 1)]; f != nil {
		if err := f(); err != nil {
			return nil, err
		}
	}
	return s.MemoryStore.Get(ctx, key)
}

type panicOnceLocker struct {
	*MemoryLocker
	calls int32
}

func (l *panicOnceLocker) TryLock(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	if atomic.AddInt32(&l.calls, 1) == 1 {
		panic("driver bug")
	}
	return l.MemoryLocker.TryLock(ctx, key, owner, ttl)
}

// A panic in the app's store or locker, recovered by its HTTP middleware, must
// not leave the key taken forever.
func TestAuthenticate_PanicReleasesKey(t *testing.T) {
	boom := func() error { panic("driver bug") }
	cases := map[string]struct {
		store  TokenStore
		locker Locker
	}{
		"store":                  {&flakyStore{MemoryStore: NewMemoryStore(), onGet: map[int32]func() error{2: boom}}, nil},
		"store holding the lock": {&flakyStore{MemoryStore: NewMemoryStore(), onGet: map[int32]func() error{3: boom}}, NewMemoryLocker()},
		"locker":                 {NewMemoryStore(), &panicOnceLocker{MemoryLocker: NewMemoryLocker()}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cc := NewCachedClient(nil, tc.store, WithLocker(tc.locker))
			cc.client = &seqAuthenticator{}
			func() {
				defer func() {
					if recover() == nil {
						t.Error("expected the panic to reach the caller")
					}
				}()
				_, _ = authenticate(context.Background(), cc)
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			tok, err := authenticate(ctx, cc)
			wantToken(t, "after the panic", "tok-1", tok, err)
		})
	}
}

// The caller's deadline is shorter than the renewal, but its token is valid.
func TestAuthenticate_ShortDeadlineUsesValidToken(t *testing.T) {
	store := NewMemoryStore()
	cc := NewCachedClient(nil, store)
	cc.client = &seqAuthenticator{delay: 300 * time.Millisecond}
	storeToken(t, store, "vigente", 10*time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	tok, err := authenticate(ctx, cc)
	wantToken(t, "authenticate", "vigente", tok, err)
}

// The store fails after a valid token was read: that token is enough.
func TestAuthenticate_StoreFailureKeepsValidToken(t *testing.T) {
	store := &flakyStore{MemoryStore: NewMemoryStore(), onGet: map[int32]func() error{
		3: func() error { return errors.New("redis: down") }, // re-check holding the lock
	}}
	storeToken(t, store.MemoryStore, "vigente", 10*time.Minute)
	cc := NewCachedClient(nil, store, WithLocker(NewMemoryLocker()))
	cc.client = &seqAuthenticator{}
	tok, err := authenticate(context.Background(), cc)
	wantToken(t, "authenticate", "vigente", tok, err)
}

type downStore struct{ TokenStore }

func (downStore) Get(context.Context, string) (*TokenAcceso, error) {
	return nil, context.DeadlineExceeded
}

// Without a token nothing was sent to the business service, whatever failed:
// it must not look like a comprobante with an unknown outcome.
func TestAuthenticate_EveryErrorIsAuthenticationFailure(t *testing.T) {
	held := NewMemoryLocker()
	if ok, err := held.TryLock(context.Background(), testKey(t, testCUIT, true)+":lock", "otro", time.Minute); !ok || err != nil {
		t.Fatal(ok, err)
	}
	cases := map[string]*CachedClient{
		"store down":          NewCachedClient(nil, downStore{}),
		"locker down":         NewCachedClient(nil, NewMemoryStore(), WithLocker(failingLocker{})),
		"waiting for a lock":  NewCachedClient(nil, NewMemoryStore(), WithLocker(held)),
		"login never answers": NewCachedClient(nil, NewMemoryStore()),
	}
	for name, cc := range cases {
		t.Run(name, func(t *testing.T) {
			cc.client = &seqAuthenticator{delay: 300 * time.Millisecond}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if _, err := authenticate(ctx, cc); !afipkit.IsFallaAutenticacion(err) {
				t.Errorf("Authenticate: got %T: %v", err, err)
			}
			_, err := cc.Renew(ctx, fixtureCert, fixtureKey, testCUIT, "wsfe", true, nil)
			if !afipkit.IsFallaAutenticacion(err) {
				t.Errorf("Renew: got %T: %v", err, err)
			}
		})
	}
}

// A certificate is public: knowing it is not enough to get its cached token.
func TestCachedClient_CachedTokenRequiresPrivateKey(t *testing.T) {
	store := NewMemoryStore()
	cc := NewCachedClient(nil, store)
	cc.client = &seqAuthenticator{}
	storeToken(t, store, "de otro", 11*time.Hour)
	_, otherKey := testCertKey(t)
	ctx := context.Background()

	if tok, err := cc.Authenticate(ctx, fixtureCert, otherKey, testCUIT, "wsfe", true); !errors.Is(err, cert.ErrClaveNoCorresponde) {
		t.Errorf("Authenticate with another key: got %v, %v", tok, err)
	}
	if tok, err := cc.Renew(ctx, fixtureCert, otherKey, testCUIT, "wsfe", true, nil); !errors.Is(err, cert.ErrClaveNoCorresponde) {
		t.Errorf("Renew with another key: got %v, %v", tok, err)
	}
	if tok, err := cc.Authenticate(ctx, fixtureCert, nil, testCUIT, "wsfe", true); err == nil {
		t.Errorf("Authenticate without a key: got %v", tok)
	}
}
