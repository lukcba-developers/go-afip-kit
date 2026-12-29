package cert

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	afipkit "github.com/lukcba-developers/go-afip-kit"
)

func TestValidate_TypedErrors(t *testing.T) {
	const cuit = "20111111112"
	now := time.Now()
	gen := func(from, to time.Time) (certPEM, keyPEM []byte) {
		t.Helper()
		c, k, err := generateTestCertAndKey("CUIT "+cuit, from, to)
		if err != nil {
			t.Fatal(err)
		}
		return c, k
	}
	okCert, okKey := gen(now.Add(-time.Hour), now.Add(time.Hour))
	oldCert, oldKey := gen(now.Add(-2*time.Hour), now.Add(-time.Hour))
	newCert, newKey := gen(now.Add(time.Hour), now.Add(2*time.Hour))

	cases := []struct {
		name      string
		cert, key []byte
		cuit      string
		want      error
	}{
		{"expired", oldCert, oldKey, cuit, ErrVencido},
		{"not yet valid", newCert, newKey, cuit, ErrAunNoValido},
		{"another CUIT", okCert, okKey, "20222222223", ErrCUITNoCoincide},
		{"another key", okCert, oldKey, cuit, ErrClaveNoCorresponde},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Validate(tc.cert, tc.key, tc.cuit)
			if !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
			var certErr *afipkit.ErrCertificate
			if !errors.As(err, &certErr) {
				t.Errorf("expected *ErrCertificate, got %T", err)
			}
			for _, other := range cases {
				if !errors.Is(other.want, tc.want) && errors.Is(err, other.want) {
					t.Errorf("also matches %v", other.want)
				}
			}
		})
	}
}

// A key that cannot be read is not the same problem as a key of another
// certificate.
func TestValidate_UnreadableKeyIsNotAMismatch(t *testing.T) {
	certPEM, _, err := generateTestCertAndKey("CUIT 20123456786", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	_, err = Validate(certPEM, []byte("no es una clave"), "")
	var certErr *afipkit.ErrCertificate
	if !errors.As(err, &certErr) || errors.Is(err, ErrClaveNoCorresponde) {
		t.Errorf("got %v", err)
	}
}

func TestKeyVault_HidesMasterKey(t *testing.T) {
	kv, err := NewKeyVaultFromBytes(bytes.Repeat([]byte{0xAB}, 32))
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "vault", kv)
	for _, s := range []string{fmt.Sprintf("%v", kv), fmt.Sprintf("%+v", *kv), fmt.Sprintf("%#v", kv), logged.String()} {
		if strings.Contains(s, "171") || strings.Contains(strings.ToLower(s), "0xab") || strings.Contains(s, "abab") {
			t.Errorf("master key printed: %s", s)
		}
	}
}
