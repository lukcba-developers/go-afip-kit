package wsaa

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	afipkit "github.com/lukcba-developers/go-afip-kit"
	"github.com/lukcba-developers/go-afip-kit/soap"
)

const testCUIT = 20111111112

// strictStore behaves like a networked store: it fails when the context is
// done, and its writes fail while failSets > 0.
type strictStore struct {
	*MemoryStore
	mu       sync.Mutex
	failSets int
}

func newStrictStore() *strictStore { return &strictStore{MemoryStore: NewMemoryStore()} }

func (s *strictStore) Set(ctx context.Context, key string, token *TokenAcceso) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failSets > 0 {
		s.failSets--
		return errors.New("redis: write failed")
	}
	return s.MemoryStore.Set(ctx, key, token)
}

func storeToken(t *testing.T, store TokenStore, token string, ttl time.Duration) {
	t.Helper()
	if err := store.Set(context.Background(), testKey(t, testCUIT, true),
		&TokenAcceso{Token: token, Sign: "s", Expiration: time.Now().Add(ttl)}); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func authenticate(ctx context.Context, cc *CachedClient) (*TokenAcceso, error) {
	return cc.Authenticate(ctx, fixtureCert, fixtureKey, testCUIT, "wsfe", true)
}

// WSAA refuses a new TA while the current one is valid, so inside the renewal
// margin the early renewal can fail. The stored token still works and must be
// used, without calling LoginCms again on every request.
func TestAuthenticate_FailedEarlyRenewalKeepsValidToken(t *testing.T) {
	cases := map[string]error{
		"already authenticated": &soap.Fault{Code: "ns1:coe.alreadyAuthenticated", String: "El CEE ya posee un TA valido"},
		"wsaa unavailable":      &soap.Fault{Code: "ns1:wsaa.unavailable", String: "fuera de servicio"},
		"network":               &afipkit.ErrWSAAAuth{Err: errors.New("dial tcp: connection refused")},
	}
	for name, loginErr := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &seqAuthenticator{err: loginErr}
			store := NewMemoryStore()
			cc := NewCachedClient(nil, store)
			cc.client = fake
			storeToken(t, store, "vigente", 10*time.Minute)

			for i := 0; i < 5; i++ {
				tok, err := authenticate(context.Background(), cc)
				if err != nil {
					t.Fatalf("call %d: the stored token is still valid, got error %v", i, err)
				}
				if tok.Token != "vigente" {
					t.Fatalf("call %d: got token %q", i, tok.Token)
				}
			}
			if n := atomic.LoadInt32(&fake.calls); n != 1 {
				t.Errorf("expected 1 LoginCms (then back off), got %d", n)
			}
		})
	}
}

func TestAuthenticate_EarlyRenewalReplacesToken(t *testing.T) {
	fake := &seqAuthenticator{}
	store := NewMemoryStore()
	cc := NewCachedClient(nil, store)
	cc.client = fake
	storeToken(t, store, "por-vencer", 10*time.Minute)

	tok, err := authenticate(context.Background(), cc)
	if err != nil {
		t.Fatal(err)
	}
	if tok.Token != "tok-1" {
		t.Errorf("expected the renewed token, got %q", tok.Token)
	}
}

func TestAuthenticate_ExpiredTokenIsNeverReturned(t *testing.T) {
	fake := &seqAuthenticator{err: &soap.Fault{Code: "ns1:coe.alreadyAuthenticated"}}
	cc := NewCachedClient(nil, expiredStore{})
	cc.client = fake
	if tok, err := authenticate(context.Background(), cc); err == nil {
		t.Fatalf("expected an error, got token %q", tok.Token)
	}
}

// expiredStore returns a token that already expired (a store without TTL).
type expiredStore struct{}

func (expiredStore) Get(context.Context, string) (*TokenAcceso, error) {
	return &TokenAcceso{Token: "vencido", Sign: "s", Expiration: time.Now().Add(-time.Second)}, nil
}
func (expiredStore) Set(context.Context, string, *TokenAcceso) error { return nil }
func (expiredStore) Delete(context.Context, string) error            { return nil }

// A caller with a still valid token must not wait for a slow renewal started
// by another goroutine.
func TestAuthenticate_ValidTokenDoesNotWaitForRenewal(t *testing.T) {
	fake := &seqAuthenticator{delay: 500 * time.Millisecond}
	store := NewMemoryStore()
	cc := NewCachedClient(nil, store)
	cc.client = fake
	storeToken(t, store, "vigente", 10*time.Minute)

	first := make(chan struct{})
	go func() {
		defer close(first)
		_, _ = authenticate(context.Background(), cc)
	}()
	waitFor(t, "the renewal to start", func() bool { return atomic.LoadInt32(&fake.calls) == 1 })

	start := time.Now()
	tok, err := authenticate(context.Background(), cc)
	if err != nil || tok.Token != "vigente" {
		t.Fatalf("got %v, %v", tok, err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("waited %v for a renewal it did not need", d)
	}
	<-first
}

// Same, when the renewal runs in another replica that holds the lock.
func TestAuthenticate_ValidTokenDoesNotWaitForDistributedLock(t *testing.T) {
	fake := &seqAuthenticator{}
	store, locker := NewMemoryStore(), NewMemoryLocker()
	storeToken(t, store, "vigente", 10*time.Minute)
	_, _ = locker.TryLock(context.Background(), testKey(t, testCUIT, true)+":lock", "other-pod", time.Minute)

	cc := newReplica(fake, store, locker)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tok, err := authenticate(ctx, cc)
	if err != nil || tok.Token != "vigente" {
		t.Fatalf("got %v, %v", tok, err)
	}
	if n := atomic.LoadInt32(&fake.calls); n != 0 {
		t.Errorf("must not log in without the lock, got %d calls", n)
	}
}

func TestAuthenticate_LockFailureKeepsValidToken(t *testing.T) {
	fake := &seqAuthenticator{}
	store := NewMemoryStore()
	storeToken(t, store, "vigente", 10*time.Minute)
	cc := newReplica(fake, store, failingLocker{})
	tok, err := authenticate(context.Background(), cc)
	if err != nil || tok.Token != "vigente" {
		t.Fatalf("got %v, %v", tok, err)
	}
	if n := atomic.LoadInt32(&fake.calls); n != 0 {
		t.Errorf("must not log in without the lock, got %d calls", n)
	}
}

// WSAA issues the TA even if the caller gives up. Losing it would block the
// certificate with coe.alreadyAuthenticated until it expires, so the login
// finishes and the token is stored anyway.
func TestAuthenticate_CallerGivesUpButTokenIsStored(t *testing.T) {
	for name, opts := range map[string][]CachedOption{
		"in process":  nil,
		"with locker": {WithLocker(NewMemoryLocker())},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &seqAuthenticator{delay: 500 * time.Millisecond}
			store := newStrictStore()
			cc := NewCachedClient(nil, store, opts...)
			cc.client = fake

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := authenticate(ctx, cc)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline exceeded, got %v", err)
			}
			var authErr *afipkit.ErrWSAAAuth
			if !errors.As(err, &authErr) {
				t.Errorf("expected *ErrWSAAAuth (nothing reached the business service), got %T", err)
			}
			if d := time.Since(start); d > 400*time.Millisecond {
				t.Errorf("the caller waited %v past its deadline", d)
			}

			waitFor(t, "the token to be stored", func() bool {
				tok, _ := store.Get(context.Background(), testKey(t, testCUIT, true))
				return tok != nil
			})
			tok, err := authenticate(context.Background(), cc)
			if err != nil || tok.Token != "tok-1" {
				t.Fatalf("got %v, %v", tok, err)
			}
			if n := atomic.LoadInt32(&fake.calls); n != 1 {
				t.Errorf("expected 1 LoginCms, got %d", n)
			}
		})
	}
}

func TestAuthenticate_CanceledContextDoesNotLogIn(t *testing.T) {
	fake := &seqAuthenticator{}
	cc := NewCachedClient(nil, NewMemoryStore())
	cc.client = fake
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := authenticate(ctx, cc); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context canceled, got %v", err)
	}
	if n := atomic.LoadInt32(&fake.calls); n != 0 {
		t.Errorf("expected no LoginCms, got %d", n)
	}
}

// Waiting for another goroutine's login must respect the caller's context.
func TestAuthenticate_WaiterRespectsContext(t *testing.T) {
	fake := &seqAuthenticator{delay: 500 * time.Millisecond}
	cc := NewCachedClient(nil, NewMemoryStore())
	cc.client = fake
	first := make(chan struct{})
	go func() {
		defer close(first)
		_, _ = authenticate(context.Background(), cc)
	}()
	waitFor(t, "the login to start", func() bool { return atomic.LoadInt32(&fake.calls) == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := authenticate(ctx, cc)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("waited %v past the deadline", d)
	}
	<-first
}

// If the store rejects the write, the token is kept in the process and saved
// on the next call, instead of being lost.
func TestAuthenticate_FailedStoreWriteKeepsToken(t *testing.T) {
	fake := &seqAuthenticator{}
	store := newStrictStore()
	store.failSets = 2
	cc := NewCachedClient(nil, store)
	cc.client = fake

	for i := 0; i < 4; i++ {
		tok, err := authenticate(context.Background(), cc)
		if err != nil || tok.Token != "tok-1" {
			t.Fatalf("call %d: got %v, %v", i, tok, err)
		}
	}
	if n := atomic.LoadInt32(&fake.calls); n != 1 {
		t.Errorf("expected 1 LoginCms, got %d", n)
	}
	if tok, _ := store.Get(context.Background(), testKey(t, testCUIT, true)); tok == nil {
		t.Error("the token should have been stored once the store recovered")
	}
}

// The unsaved token also works inside its renewal margin.
func TestAuthenticate_UnsavedTokenInsideMargin(t *testing.T) {
	store := newStrictStore()
	store.failSets = 1000
	cc := NewCachedClient(nil, store, WithRenewalMargin(13*time.Hour)) // every 12 h token is due for renewal
	cc.client = &seqAuthenticator{}
	if _, err := authenticate(context.Background(), cc); err != nil {
		t.Fatal(err)
	}
	failing := &seqAuthenticator{err: &soap.Fault{Code: "ns1:coe.alreadyAuthenticated"}}
	cc.client = failing
	for i := 0; i < 3; i++ {
		tok, err := authenticate(context.Background(), cc)
		if err != nil || tok.Token != "tok-1" {
			t.Fatalf("call %d: got %v, %v", i, tok, err)
		}
	}
	if n := atomic.LoadInt32(&failing.calls); n != 1 {
		t.Errorf("expected 1 failed renewal (then back off), got %d", n)
	}
}

// With WSAA hanging, a caller that already has a valid token goes on with it
// and the renewal finishes in the background.
func TestAuthenticate_SlowRenewalDoesNotBlock(t *testing.T) {
	fake := &seqAuthenticator{delay: 200 * time.Millisecond}
	store := NewMemoryStore()
	cc := NewCachedClient(nil, store)
	cc.client = fake
	cc.renewalWait = 10 * time.Millisecond
	storeToken(t, store, "vigente", 10*time.Minute)

	start := time.Now()
	tok, err := authenticate(context.Background(), cc)
	if err != nil || tok.Token != "vigente" {
		t.Fatalf("got %v, %v", tok, err)
	}
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Errorf("waited %v for a renewal it did not need", d)
	}
	waitFor(t, "the renewed token", func() bool {
		tok, err := authenticate(context.Background(), cc)
		return err == nil && tok.Token == "tok-1"
	})
	if n := atomic.LoadInt32(&fake.calls); n != 1 {
		t.Errorf("expected 1 LoginCms, got %d", n)
	}
}

func TestInvalidate_DropsUnsavedToken(t *testing.T) {
	fake := &seqAuthenticator{}
	store := newStrictStore()
	store.failSets = 1
	cc := NewCachedClient(nil, store)
	cc.client = fake
	if _, err := authenticate(context.Background(), cc); err != nil {
		t.Fatal(err)
	}
	if err := cc.Invalidate(context.Background(), fixtureCert, testCUIT, "wsfe", true); err != nil {
		t.Fatal(err)
	}
	tok, err := authenticate(context.Background(), cc)
	if err != nil || tok.Token != "tok-2" {
		t.Fatalf("expected a new login after Invalidate, got %v, %v", tok, err)
	}
}

type panicAuthenticator struct{}

func (panicAuthenticator) Authenticate(context.Context, *x509.Certificate, *rsa.PrivateKey, string, bool) (*TokenAcceso, error) {
	panic("boom")
}

// The login runs in its own goroutine: a panic there must become an error, not
// crash the process, and must release the key.
func TestAuthenticate_PanicBecomesError(t *testing.T) {
	cc := NewCachedClient(nil, NewMemoryStore(), WithLocker(NewMemoryLocker()))
	cc.client = panicAuthenticator{}
	if _, err := authenticate(context.Background(), cc); err == nil {
		t.Fatal("expected an error")
	}
	cc.client = &seqAuthenticator{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := authenticate(ctx, cc); err != nil {
		t.Fatalf("the key must be released after a panic, got %v", err)
	}
}

// A stored entry without token or sign is useless: treat it as missing.
func TestAuthenticate_IncompleteStoredTokenIsMissing(t *testing.T) {
	for name, tok := range map[string]*TokenAcceso{
		"without token": {Sign: "s", Expiration: time.Now().Add(12 * time.Hour)},
		"without sign":  {Token: "t", Expiration: time.Now().Add(12 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			store := NewMemoryStore()
			_ = store.Set(context.Background(), testKey(t, testCUIT, true), tok)
			cc := NewCachedClient(nil, store)
			cc.client = &seqAuthenticator{}
			got, err := authenticate(context.Background(), cc)
			if err != nil || got.Token != "tok-1" {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}

func TestLockTTL_CoversWorstCaseLogin(t *testing.T) {
	// 3 attempts of 30 s plus 1 s and 2 s of backoff: 93 s.
	client := NewClient(soap.WithTimeout(30*time.Second), soap.WithRetry(2, time.Second))
	if cc := NewCachedClient(client, NewMemoryStore()); cc.lockTTL <= 93*time.Second {
		t.Errorf("default lock TTL %v does not cover a 93 s login", cc.lockTTL)
	}
	if cc := NewCachedClient(NewClient(soap.WithTimeout(time.Second)), NewMemoryStore()); cc.lockTTL != DefaultLockTTL {
		t.Errorf("lock TTL = %v, want the default", cc.lockTTL)
	}
	// Without an HTTP timeout only maxLoginDuration bounds the login.
	if cc := NewCachedClient(NewClient(soap.WithTimeout(0)), NewMemoryStore()); cc.lockTTL <= maxLoginDuration {
		t.Errorf("lock TTL %v does not cover a login of %v", cc.lockTTL, maxLoginDuration)
	}
	if cc := NewCachedClient(client, NewMemoryStore(), WithLockTTL(40*time.Second)); cc.lockTTL != 40*time.Second {
		t.Errorf("an explicit TTL must be respected, got %v", cc.lockTTL)
	}
}
