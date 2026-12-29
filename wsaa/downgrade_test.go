package wsaa

import (
	"context"
	"errors"
	"testing"

	"github.com/lukcba-developers/go-afip-kit/cert"
)

// cms.sign.invalid also means "invalid signature". One bad login must not
// downgrade every other certificate of the process to SHA-1.
func TestAuthenticate_InvalidSignatureDoesNotDowngrade(t *testing.T) {
	f := &fakeWSAA{otherFault: FaultSignInvalid}
	c := newFakeWSAAClient(t, f)
	x509Cert, key := testCertKey(t)

	if _, err := c.Authenticate(context.Background(), x509Cert, key, "wsfe", true); !IsSignatureInvalid(err) {
		t.Fatalf("expected cms.sign.invalid, got %v", err)
	}
	if d := c.SignatureDigest(); d != "SHA-256" {
		t.Errorf("SHA-1 was also rejected: the client must stay on SHA-256, got %s", d)
	}
}

// Homologación accepting only SHA-1 must not downgrade producción.
func TestAuthenticate_DowngradeIsPerEnvironment(t *testing.T) {
	f := &fakeWSAA{acceptSHA256: false}
	c := newFakeWSAAClient(t, f)
	x509Cert, key := testCertKey(t)

	if _, err := c.Authenticate(context.Background(), x509Cert, key, "wsfe", false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Authenticate(context.Background(), x509Cert, key, "wsfe", true); err != nil {
		t.Fatal(err)
	}
	got := f.seen() // homo: SHA-256, SHA-1; prod: must start again with SHA-256
	if len(got) != 4 || got[2] != "SHA-256" {
		t.Errorf("producción must try SHA-256 first, got %v", got)
	}
}

func TestAuthenticate_KeyMismatchFailsLocally(t *testing.T) {
	f := &fakeWSAA{acceptSHA256: true}
	c := newFakeWSAAClient(t, f)
	x509Cert, _ := testCertKey(t)
	_, otherKey := testCertKey(t)

	_, err := c.Authenticate(context.Background(), x509Cert, otherKey, "wsfe", true)
	if !errors.Is(err, cert.ErrClaveNoCorresponde) {
		t.Fatalf("expected ErrClaveNoCorresponde, got %v", err)
	}
	if got := f.seen(); len(got) != 0 {
		t.Errorf("nothing should reach WSAA, got %v", got)
	}
}

func TestAuthenticate_NilCredentials(t *testing.T) {
	c := newFakeWSAAClient(t, &fakeWSAA{acceptSHA256: true})
	x509Cert, key := testCertKey(t)
	if _, err := c.Authenticate(context.Background(), nil, key, "wsfe", true); !errors.Is(err, ErrNilCertificate) {
		t.Errorf("nil certificate: got %v", err)
	}
	if _, err := c.Authenticate(context.Background(), x509Cert, nil, "wsfe", true); err == nil {
		t.Error("nil key: expected an error")
	}
}

func TestCachedClient_SignatureDigest(t *testing.T) {
	c := newFakeWSAAClient(t, &fakeWSAA{acceptSHA256: false})
	cc := NewCachedClient(c, NewMemoryStore())
	if d := cc.SignatureDigest(); d != "SHA-256" {
		t.Errorf("before any login: %s", d)
	}
	x509Cert, key := testCertKey(t)
	if _, err := cc.Authenticate(context.Background(), x509Cert, key, testCUIT, "wsfe", false); err != nil {
		t.Fatal(err)
	}
	if d := cc.SignatureDigest(); d != "SHA-1" {
		t.Errorf("after the fallback: %s", d)
	}
}

// SignatureDigest reports what the client will use; only a login whose
// signature WSAA verified confirms it.
func TestConfirmedSignatureDigest(t *testing.T) {
	x509Cert, key := testCertKey(t)
	ctx := context.Background()

	cases := []struct {
		name string
		f    *fakeWSAA
		want string
	}{
		{"SHA-256 accepted", &fakeWSAA{acceptSHA256: true}, "SHA-256"},
		{"SHA-1 accepted", &fakeWSAA{acceptSHA256: false}, "SHA-1"},
		{"signature verified, not authorized", &fakeWSAA{otherFault: FaultNotAuthorized}, "SHA-256"},
		{"signature rejected", &fakeWSAA{otherFault: FaultSignInvalid}, ""},
		{"wsaa down", &fakeWSAA{otherFault: FaultWSAAUnavailable}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newFakeWSAAClient(t, tc.f)
			cc := NewCachedClient(c, NewMemoryStore())
			if d := cc.ConfirmedSignatureDigest(true); d != "" {
				t.Errorf("before any login: %q", d)
			}
			_, _ = c.Authenticate(ctx, x509Cert, key, "wsfe", true)
			if d := cc.ConfirmedSignatureDigest(true); d != tc.want {
				t.Errorf("got %q, want %q", d, tc.want)
			}
			if d := cc.ConfirmedSignatureDigest(false); d != "" {
				t.Errorf("the other environment was never used: %q", d)
			}
		})
	}
}

// Once WSAA accepted SHA-256, cms.sign.invalid is about that signature, not
// about the algorithm: no retry with SHA-1.
func TestAuthenticate_NoFallbackAfterSHA256Confirmed(t *testing.T) {
	f := &fakeWSAA{acceptSHA256: true}
	c := newFakeWSAAClient(t, f)
	x509Cert, key := testCertKey(t)
	if _, err := c.Authenticate(context.Background(), x509Cert, key, "wsfe", true); err != nil {
		t.Fatal(err)
	}
	f.otherFault = FaultSignInvalid
	if _, err := c.Authenticate(context.Background(), x509Cert, key, "wsfe", true); !IsSignatureInvalid(err) {
		t.Fatalf("expected cms.sign.invalid, got %v", err)
	}
	if got := f.seen(); len(got) != 2 || got[1] != "SHA-256" {
		t.Errorf("expected no SHA-1 attempt, got %v", got)
	}
}
