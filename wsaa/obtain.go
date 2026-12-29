package wsaa

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"errors"
	"fmt"
	"sync"
	"time"

	afipkit "github.com/lukcba-developers/go-afip-kit"
)

const (
	// renewRetryInterval is how long to keep using the stored token after its
	// early renewal failed, before trying another LoginCms.
	renewRetryInterval = 5 * time.Minute

	// maxLoginDuration bounds a LoginCms that outlives its caller. The
	// timeout and retries of the soap.Client normally end it much earlier.
	maxLoginDuration = 5 * time.Minute

	// defaultRenewalWait is how long a caller that already has a valid token
	// waits for its early renewal before using the one it has.
	defaultRenewalWait = 5 * time.Second

	// storeTimeout bounds the TokenStore and Locker calls made after a
	// LoginCms, which do not depend on the caller's context.
	storeTimeout = 5 * time.Second
)

// keyState is the in-process state of one cache key. The map that holds them
// grows by one entry per certificate, service and environment in use, so it
// stays small.
type keyState struct {
	busy chan struct{} // capacity 1: taken by whoever is obtaining a token

	mu      sync.Mutex
	retryAt time.Time    // do not try another early renewal before this
	unsaved *TokenAcceso // issued by WSAA but rejected by the TokenStore
}

// state returns the state of a cache key, creating it on first use.
func (cc *CachedClient) state(k string) *keyState {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	st, ok := cc.states[k]
	if !ok {
		st = &keyState{busy: make(chan struct{}, 1)}
		cc.states[k] = st
	}
	return st
}

// reset forgets everything, including a token that was never saved.
func (st *keyState) reset() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.retryAt, st.unsaved = time.Time{}, nil
}

func (st *keyState) allowRenewal() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.retryAt = time.Time{}
}

func (st *keyState) setUnsaved(token *TokenAcceso) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.unsaved = token.clone()
}

func (st *keyState) getUnsaved() *TokenAcceso {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.unsaved.clone()
}

func (st *keyState) postponeRenewal() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.retryAt = time.Now().Add(renewRetryInterval)
}

func (st *keyState) renewalPostponed() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return time.Now().Before(st.retryAt)
}

// tokenRequest identifies the token to obtain. legacyKey is the key used up to
// v0.6.x (see legacyCacheKey). rejected, if set, is a token that the business
// service refused: it is never returned.
type tokenRequest struct {
	cert       *x509.Certificate
	key        *rsa.PrivateKey
	service    string
	production bool
	cacheKey   string
	legacyKey  string
	rejected   *TokenAcceso
}

// newTokenRequest checks that key is the private key of cert: the certificate
// is public, so on its own it must not give access to a cached token.
func newTokenRequest(cert *x509.Certificate, key *rsa.PrivateKey, cuit int64, service string, production bool, rejected *TokenAcceso) (tokenRequest, error) {
	k, err := CacheKey(cert, cuit, service, production)
	if err != nil {
		return tokenRequest{}, err
	}
	if err := checkKeyPair(cert, key); err != nil {
		return tokenRequest{}, err
	}
	return tokenRequest{
		cert: cert, key: key, service: service, production: production,
		cacheKey: k, legacyKey: legacyCacheKey(cuit, service, production),
		rejected: rejected,
	}, nil
}

// accepts reports whether token is complete, has not expired and is not the
// rejected one.
func (r tokenRequest) accepts(token *TokenAcceso) bool {
	return token.usable() && (r.rejected == nil || token.Token != r.rejected.Token)
}

// available returns the best token at hand: the stored one or the one that
// could not be saved (unsaved), whichever expires later; nil if neither
// serves. It may be inside the renewal margin: see fresh.
func (cc *CachedClient) available(ctx context.Context, st *keyState, r tokenRequest) (token *TokenAcceso, unsaved bool, err error) {
	pending := st.getUnsaved()
	if !r.accepts(pending) {
		pending = nil
	}
	stored, err := cc.store.Get(ctx, r.cacheKey)
	if err != nil {
		if pending != nil {
			return pending, true, nil
		}
		return nil, false, fmt.Errorf("token store get: %w", err)
	}
	if !r.accepts(stored) {
		stored = nil
	}
	if pending == nil || (stored != nil && stored.Expiration.After(pending.Expiration)) {
		return stored, false, nil
	}
	return pending, true, nil
}

// fresh reports whether token exists and is outside the renewal margin.
func (cc *CachedClient) fresh(token *TokenAcceso) bool {
	return token != nil && !token.IsExpired(cc.renewalMargin)
}

// loginError reports that the caller's context ended before getting a token.
func loginError(ctx context.Context) error {
	return fmt.Errorf("LoginCms: %w", ctx.Err())
}

// authError makes every failure to get a token an *afipkit.ErrWSAAAuth, also
// those of the TokenStore, the Locker or the context: nothing was sent to the
// business service (see afipkit.IsFallaAutenticacion).
func authError(err error) error {
	var authErr *afipkit.ErrWSAAAuth
	if err == nil || errors.As(err, &authErr) {
		return err
	}
	return &afipkit.ErrWSAAAuth{Err: err}
}

// orCurrent returns current, if it is still valid, instead of err.
func (cc *CachedClient) orCurrent(k string, current *TokenAcceso, err error) (*TokenAcceso, error) {
	if !current.usable() {
		return nil, err
	}
	cc.warn("wsaa: renewal failed, using the current token",
		"key", k, "expires", current.Expiration, "error", err)
	return current, nil
}

// obtain returns a usable token, calling LoginCms only when needed.
func (cc *CachedClient) obtain(ctx context.Context, r tokenRequest) (*TokenAcceso, error) {
	st := cc.state(r.cacheKey)
	if token, err := cc.acquire(ctx, st, r); err != nil || token != nil {
		return token, err
	}
	// Deferred so that a panic in the app's store or locker does not leave the
	// key taken. It becomes a no-op when the login goroutine takes over.
	release := func() { <-st.busy }
	defer func() { release() }()

	current, done, err := cc.reuse(ctx, st, r)
	if err != nil || done {
		return current, err
	}

	if cc.locker != nil {
		unlock, token, err := cc.lockDistributed(ctx, st, r)
		if err != nil {
			return cc.orCurrent(r.cacheKey, current, err)
		}
		if token != nil {
			return token, nil
		}
		free := release
		release = func() { defer free(); unlock() }
		// The previous holder may have stored a token right before releasing.
		again, done, err := cc.reuse(ctx, st, r)
		if err != nil {
			return cc.orCurrent(r.cacheKey, current, err)
		}
		if done {
			return again, nil
		}
		current = again
	}

	if ctx.Err() != nil {
		return cc.orCurrent(r.cacheKey, current, loginError(ctx))
	}
	atEnd := release
	release = func() {}
	return cc.loginDetached(ctx, st, r, current, atEnd)
}

// acquire takes st.busy, so only one goroutine hits WSAA per key. It returns a
// token, without taking it, when another goroutine is already renewing one
// that is still valid.
func (cc *CachedClient) acquire(ctx context.Context, st *keyState, r tokenRequest) (*TokenAcceso, error) {
	select {
	case st.busy <- struct{}{}:
		return nil, nil
	default:
	}
	if token, _, err := cc.available(ctx, st, r); err == nil && token != nil {
		return token, nil
	}
	select {
	case st.busy <- struct{}{}:
		return nil, nil
	case <-ctx.Done():
		return nil, loginError(ctx)
	}
}

// reuse looks for a token that makes the LoginCms unnecessary (done). When
// there is none, the returned token, if any, is valid but due for renewal.
func (cc *CachedClient) reuse(ctx context.Context, st *keyState, r tokenRequest) (token *TokenAcceso, done bool, err error) {
	token, unsaved, err := cc.available(ctx, st, r)
	if err != nil {
		return nil, false, err
	}
	if unsaved {
		cc.save(ctx, st, r.cacheKey, token)
	}
	if cc.fresh(token) {
		st.allowRenewal()
		return token, true, nil
	}
	return token, token != nil && st.renewalPostponed(), nil
}

// lockDistributed takes the distributed lock. While another process holds it,
// it polls for a valid token, whether stored by the holder or the current one;
// if there is one, it is returned and no lock is taken.
func (cc *CachedClient) lockDistributed(ctx context.Context, st *keyState, r tokenRequest) (unlock func(), token *TokenAcceso, err error) {
	lockKey := r.cacheKey + ":lock"
	owner, err := newLockOwner()
	if err != nil {
		return nil, nil, fmt.Errorf("wsaa: lock owner: %w", err)
	}

	for {
		acquired, err := cc.locker.TryLock(ctx, lockKey, owner, cc.lockTTL)
		if err != nil {
			return nil, nil, fmt.Errorf("wsaa: distributed lock %s: %w", lockKey, err)
		}
		if acquired {
			break
		}
		if token, _, err := cc.available(ctx, st, r); err != nil || token != nil {
			return nil, token, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("wsaa: waiting for distributed lock %s: %w", lockKey, ctx.Err())
		case <-time.After(cc.lockPoll):
		}
	}

	return func() {
		// Release even if ctx was canceled; the TTL covers a failed release.
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
		defer cancel()
		if err := cc.locker.Unlock(uctx, lockKey, owner); err != nil {
			cc.warn("wsaa: distributed unlock failed", "key", lockKey, "error", err)
		}
	}, nil, nil
}

type loginResult struct {
	token *TokenAcceso
	err   error
}

// loginDetached runs login in its own goroutine, so a LoginCms already in
// flight finishes and stores its token even if the caller's context ends: WSAA
// will not issue another TA until that one expires. release is called when the
// login is over, not when the caller leaves.
//
// A caller whose current token is still valid does not depend on the renewal:
// it waits a little for the new token and otherwise goes on with current.
func (cc *CachedClient) loginDetached(ctx context.Context, st *keyState, r tokenRequest, current *TokenAcceso, release func()) (*TokenAcceso, error) {
	result := make(chan loginResult, 1)
	go func() {
		var res loginResult
		defer func() { result <- res }()
		defer func() {
			// Outside the caller's goroutine nobody else would recover it.
			if rec := recover(); rec != nil {
				res = loginResult{err: &afipkit.ErrWSAAAuth{Err: fmt.Errorf("LoginCms: panic: %v", rec)}}
			}
		}()
		defer release()
		res.token, res.err = cc.login(context.WithoutCancel(ctx), st, r, current)
	}()

	var giveUp <-chan time.Time // nil (blocks forever) without a current token
	if current != nil {
		timer := time.NewTimer(cc.renewalWait)
		defer timer.Stop()
		giveUp = timer.C
	}
	select {
	case res := <-result:
		return res.token, res.err
	case <-giveUp:
		return current.clone(), nil
	case <-ctx.Done():
		if current.usable() {
			return current.clone(), nil
		}
		return nil, loginError(ctx)
	}
}

// login calls LoginCms and stores the token. If it fails but a valid token is
// still at hand (current, or one stored meanwhile), it returns that one.
func (cc *CachedClient) login(ctx context.Context, st *keyState, r tokenRequest, current *TokenAcceso) (*TokenAcceso, error) {
	loginCtx, cancel := context.WithTimeout(ctx, maxLoginDuration)
	defer cancel()
	token, err := cc.client.Authenticate(loginCtx, r.cert, r.key, r.service, r.production)
	if err == nil {
		st.allowRenewal()
		cc.save(ctx, st, r.cacheKey, token)
		return token, nil
	}

	storeCtx, cancelStore := context.WithTimeout(ctx, storeTimeout)
	defer cancelStore()
	// Another process (without the lock, e.g. an older deploy) may have just
	// logged in and stored its token.
	if token, _, aErr := cc.available(storeCtx, st, r); aErr == nil && token != nil {
		current = token
	}
	if cc.fresh(current) {
		return current, nil
	}
	if current.usable() {
		st.postponeRenewal()
		return cc.orCurrent(r.cacheKey, current, err)
	}
	if IsAlreadyAuthenticated(err) {
		// The valid TA may be stored under the pre-v0.7.0 key.
		if old := cc.legacyToken(storeCtx, r); old != nil {
			cc.save(ctx, st, r.cacheKey, old)
			if cc.logger != nil {
				cc.logger.Info("wsaa: TA migrado desde la clave anterior a v0.7.0", "key", r.cacheKey)
			}
			return old, nil
		}
	}
	return nil, err
}

// save stores a token issued by WSAA, regardless of the caller's context. If
// the write fails the token is kept in st, to be saved later.
func (cc *CachedClient) save(ctx context.Context, st *keyState, k string, token *TokenAcceso) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	if err := cc.store.Set(sctx, k, token); err != nil {
		st.setUnsaved(token)
		cc.warn("wsaa: token store set failed", "key", k, "error", err)
		return
	}
	st.setUnsaved(nil)
}
