package wsaa

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	afipkit "github.com/lukcba-developers/go-afip-kit"
)

// DefaultRenewalMargin is how early to renew a token before it expires.
const DefaultRenewalMargin = 30 * time.Minute

// authenticator is the minimal surface of Client that CachedClient needs.
// It exists so tests can substitute a fake without hitting WSAA.
type authenticator interface {
	Authenticate(ctx context.Context, cert *x509.Certificate, key *rsa.PrivateKey, service string, production bool) (*TokenAcceso, error)
}

// CachedClient wraps a WSAA Client with a TokenStore for automatic caching.
// It avoids redundant LoginCms calls by reusing valid tokens.
//
// Tokens are cached per (environment, cuit, service, certificate):
// homologacion and produccion use different WSAA servers and their tokens are
// not interchangeable, and a token is only reused by the certificate that
// obtained it (the key includes the SHA-256 fingerprint of the certificate).
//
// Concurrent Authenticate calls for the same key are coalesced:
// only one goroutine performs the LoginCms while the rest wait and reuse the
// resulting token. This matters because WSAA rejects a new LoginCms while a
// previous TA is still valid (fault coe.alreadyAuthenticated) — without
// coalescing, concurrent callers on a cache miss would race and all but the
// first would fail.
//
// That coalescing is per process. With several replicas sharing the
// TokenStore, configure WithLocker so only one replica calls LoginCms.
//
// A TA must never be lost: until it expires WSAA will not issue another one
// for that certificate. Therefore:
//   - inside the renewal margin the stored token is still valid, so if the
//     early renewal fails (WSAA usually answers coe.alreadyAuthenticated) the
//     stored token is returned instead of the error;
//   - once started, a LoginCms finishes and its token is stored even if the
//     caller's context ends;
//   - if the TokenStore rejects the write, the token is kept in the process
//     and saved on a later call.
//
// The cuit taken by its methods is part of the cache key: it is the CUIT
// whose certificate logs in to WSAA. It is independent of the Auth.Cuit sent
// to WSFE. Under delegation, where a platform invoices on behalf of taxpayers
// who authorized its CUIT, pass the platform's CUIT here and the represented
// taxpayer's CUIT to the wsfev1 calls:
//
//	err := cc.CallWithAuthRetry(ctx, cert, key, cuitPlataforma, "wsfe", prod, func(tok *wsaa.TokenAcceso) error {
//	    res, err = fe.SolicitarCAEConReproceso(ctx, tok, cuitRepresentado, sol)
//	    return err
//	})
type CachedClient struct {
	client        authenticator
	store         TokenStore
	renewalMargin time.Duration
	logger        *slog.Logger

	mu     sync.Mutex
	states map[string]*keyState // one per cache key

	locker   Locker        // optional, coalesces logins across processes
	lockTTL  time.Duration // 0 until NewCachedClient resolves it
	lockPoll time.Duration

	renewalWait time.Duration // see defaultRenewalWait
}

// CachedOption configures the CachedClient.
type CachedOption func(*CachedClient)

// WithRenewalMargin sets how early to renew tokens before expiration.
func WithRenewalMargin(d time.Duration) CachedOption {
	return func(cc *CachedClient) {
		cc.renewalMargin = d
	}
}

// WithCacheLogger sets a logger for non-fatal cache events (e.g. a TokenStore
// write that fails). Without it, those events are silently ignored.
func WithCacheLogger(l *slog.Logger) CachedOption {
	return func(cc *CachedClient) {
		cc.logger = l
	}
}

// WithLocker enables a distributed lock so that only one process at a time
// calls LoginCms for a given (environment, cuit, service, certificate). The others wait,
// polling the TokenStore, and reuse the token the winner stored. Use it when
// several replicas share the TokenStore.
func WithLocker(l Locker) CachedOption {
	return func(cc *CachedClient) {
		cc.locker = l
	}
}

// WithLockTTL sets how long the distributed lock is held at most. It must
// exceed the LoginCms duration, retries included; a shorter value is respected
// but logged (see WithCacheLogger). Without this option the TTL is derived from
// the timeout and retries of the Client, and is at least DefaultLockTTL.
func WithLockTTL(d time.Duration) CachedOption {
	return func(cc *CachedClient) {
		cc.lockTTL = d
	}
}

// NewCachedClient creates a CachedClient that caches tokens in the given store.
func NewCachedClient(client *Client, store TokenStore, opts ...CachedOption) *CachedClient {
	cc := &CachedClient{
		client:        client,
		store:         store,
		renewalMargin: DefaultRenewalMargin,
		states:        make(map[string]*keyState),
		lockPoll:      defaultLockPoll,
		renewalWait:   defaultRenewalWait,
	}
	for _, o := range opts {
		o(cc)
	}
	cc.resolveLockTTL(client)
	return cc
}

// resolveLockTTL derives the lock TTL from the worst-case LoginCms of client,
// or checks the one set with WithLockTTL against it.
func (cc *CachedClient) resolveLockTTL(client *Client) {
	var worst time.Duration
	if client != nil {
		worst = maxLoginDuration
		if d := client.soap.MaxCallDuration(); d > 0 {
			worst = min(d, maxLoginDuration)
		}
	}
	if cc.lockTTL <= 0 {
		cc.lockTTL = DefaultLockTTL
		if worst > 0 {
			cc.lockTTL = max(DefaultLockTTL, worst+lockTTLMargin)
		}
		return
	}
	if cc.locker != nil && cc.lockTTL < worst {
		cc.warn("wsaa: el TTL del lock es menor que la duración máxima de un LoginCms",
			"ttl", cc.lockTTL, "max_login", worst)
	}
}

// SignatureDigest returns the digest used to sign the TRA (see
// Client.SignatureDigest).
func (cc *CachedClient) SignatureDigest() string {
	if c, ok := cc.client.(*Client); ok && c != nil {
		return c.SignatureDigest()
	}
	return ""
}

// ConfirmedSignatureDigest returns the digest that WSAA has accepted in that
// environment, or "" (see Client.ConfirmedSignatureDigest).
func (cc *CachedClient) ConfirmedSignatureDigest(production bool) string {
	if c, ok := cc.client.(*Client); ok && c != nil {
		return c.ConfirmedSignatureDigest(production)
	}
	return ""
}

func (cc *CachedClient) warn(msg string, args ...any) {
	if cc.logger != nil {
		cc.logger.Warn(msg, args...)
	}
}

// ErrNilCertificate is returned when a CachedClient method gets a nil
// certificate: the cache key depends on it.
var ErrNilCertificate = errors.New("wsaa: certificado nil")

// CacheKey returns the key under which CachedClient stores a token:
// "wsaa:{homo|prod}:{cuit}:{service}:{fingerprint}", where fingerprint is the
// hex SHA-256 of the certificate DER. Including the certificate means a token
// is only returned to the certificate that obtained it.
func CacheKey(cert *x509.Certificate, cuit int64, service string, production bool) (string, error) {
	if cert == nil {
		return "", ErrNilCertificate
	}
	env := "homo"
	if production {
		env = "prod"
	}
	fp := sha256.Sum256(cert.Raw)
	return fmt.Sprintf("wsaa:%s:%d:%s:%s", env, cuit, service, hex.EncodeToString(fp[:])), nil
}

// Authenticate returns a cached token if still valid, otherwise obtains a new
// one from WSAA and caches it. Concurrent calls for the same cache key
// (environment, cuit, service, certificate) share a single LoginCms request: within the
// process always, and across processes when WithLocker is configured.
//
// key must be the private key of cert, also when the token is cached. Every
// error is an *afipkit.ErrWSAAAuth. If ctx ends during the LoginCms it wraps
// ctx.Err(), and the login goes on in the background so its token is stored.
func (cc *CachedClient) Authenticate(ctx context.Context, cert *x509.Certificate, key *rsa.PrivateKey, cuit int64, service string, production bool) (*TokenAcceso, error) {
	r, err := newTokenRequest(cert, key, cuit, service, production, nil)
	if err != nil {
		return nil, authError(err)
	}

	// Fast path: valid stored token, no lock needed.
	token, unsaved, err := cc.available(ctx, cc.state(r.cacheKey), r)
	if err != nil {
		return nil, authError(err)
	}
	if !unsaved && cc.fresh(token) {
		return token, nil
	}
	token, err = cc.obtain(ctx, r)
	return token, authError(err)
}

// Renew obtains a new token after a business service rejected `rejected`
// (AFIP error 600, see afipkit.IsTokenRechazado). It never deletes the stored
// token:
//   - if the store already holds a different valid token (another goroutine or
//     replica renewed first), that one is returned;
//   - otherwise it calls LoginCms and, only on success, replaces the stored
//     token.
//
// If WSAA still considers the rejected TA valid it answers
// coe.alreadyAuthenticated: the error is returned and the stored token is left
// in place, so a transient 600 does not leave the CUIT without a token. With
// several replicas, configure WithLocker so the check and the renewal are
// atomic across them.
func (cc *CachedClient) Renew(ctx context.Context, cert *x509.Certificate, key *rsa.PrivateKey, cuit int64, service string, production bool, rejected *TokenAcceso) (*TokenAcceso, error) {
	r, err := newTokenRequest(cert, key, cuit, service, production, rejected)
	if err != nil {
		return nil, authError(err)
	}
	token, err := cc.obtain(ctx, r)
	return token, authError(err)
}

// CallWithAuthRetry runs call with a valid token. If call fails with AFIP
// error 600 (token rejected), it gets a fresh token with Renew and runs call
// exactly once more. Any other result of call is returned as is.
//
//	err := cc.CallWithAuthRetry(ctx, cert, key, cuit, "wsfe", prod, func(tok *wsaa.TokenAcceso) error {
//	    var err error
//	    res, err = wsfe.SolicitarCAEConReproceso(ctx, tok, cuit, sol)
//	    return err
//	})
//
// A 600 on FECAESolicitar comes in the header Errors: the comprobante was not
// processed, so the retry is safe.
func (cc *CachedClient) CallWithAuthRetry(ctx context.Context, cert *x509.Certificate, key *rsa.PrivateKey, cuit int64, service string, production bool, call func(*TokenAcceso) error) error {
	token, err := cc.Authenticate(ctx, cert, key, cuit, service, production)
	if err != nil {
		return err
	}
	err = call(token)
	if !afipkit.IsTokenRechazado(err) {
		return err
	}
	fresh, rErr := cc.Renew(ctx, cert, key, cuit, service, production, token)
	if rErr != nil {
		return fmt.Errorf("%w (renovar token: %w)", err, rErr)
	}
	retryErr := call(fresh)
	if errors.Is(err, afipkit.ErrResultadoSinConfirmar) && afipkit.IsFallaAutenticacion(retryErr) {
		// Failing to authenticate again does not settle that comprobante.
		return fmt.Errorf("%w: %w", afipkit.ErrResultadoSinConfirmar, retryErr)
	}
	return retryErr
}

// Invalidate removes the cached token of that certificate for the given
// environment, forcing re-authentication on the next call. Tokens of other
// certificates and of the other environment are left untouched.
//
// Do NOT use it to react to AFIP error 600: the delete is unconditional and,
// with concurrent callers, can wipe the token another caller just renewed,
// leaving the CUIT with coe.alreadyAuthenticated for up to 12 h. Use Renew or
// CallWithAuthRetry, which never delete the stored token. Invalidate is meant
// for deliberate resets.
func (cc *CachedClient) Invalidate(ctx context.Context, cert *x509.Certificate, cuit int64, service string, production bool) error {
	k, err := CacheKey(cert, cuit, service, production)
	if err != nil {
		return err
	}
	cc.state(k).reset()
	return cc.store.Delete(ctx, k)
}
