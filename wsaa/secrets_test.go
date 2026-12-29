package wsaa

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestTokenAcceso_IsRedactedWhenPrinted(t *testing.T) {
	tok := TokenAcceso{Token: "TOKEN-SECRETO", Sign: "SIGN-SECRETO", Expiration: time.Now().Add(time.Hour)}
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "ptr", &tok, "val", tok)
	slog.New(slog.NewTextHandler(&logs, nil)).Info("x", "ptr", &tok, "val", tok)

	outputs := []string{logs.String()}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		outputs = append(outputs, fmt.Sprintf(format, tok), fmt.Sprintf(format, &tok))
	}
	for _, out := range outputs {
		if strings.Contains(out, "SECRETO") {
			t.Errorf("credential printed: %s", out)
		}
	}
}

// Stores serialize the token as JSON: redaction must not affect it.
func TestTokenAcceso_JSONKeepsCredentials(t *testing.T) {
	in := TokenAcceso{Token: "t", Sign: "s", Expiration: time.Now().Add(time.Hour).UTC().Truncate(time.Second)}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out TokenAcceso
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.Token != in.Token || out.Sign != in.Sign || !out.Expiration.Equal(in.Expiration) {
		t.Errorf("round trip changed the token")
	}
}

func TestParseLoginTicketResponseXML_RequiresCredentials(t *testing.T) {
	const ta = `<loginTicketResponse version="1.0"><header><expirationTime>2099-01-01T00:00:00-03:00</expirationTime></header><credentials><token>%s</token><sign>%s</sign></credentials></loginTicketResponse>`
	for name, xml := range map[string]string{
		"without token": fmt.Sprintf(ta, "", "S"),
		"without sign":  fmt.Sprintf(ta, "T", " "),
	} {
		if _, err := parseLoginTicketResponseXML(xml); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestMemoryStore_IsolatesStoredToken(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	in := &TokenAcceso{Token: "t", Sign: "s", Expiration: time.Now().Add(time.Hour)}
	if err := store.Set(ctx, "k", in); err != nil {
		t.Fatal(err)
	}
	in.Token = "changed-after-set"
	got, _ := store.Get(ctx, "k")
	if got.Token != "t" {
		t.Errorf("mutating the token passed to Set changed the stored one: %q", got.Token)
	}
	got.Token = "changed-after-get"
	if again, _ := store.Get(ctx, "k"); again.Token != "t" {
		t.Errorf("mutating the token returned by Get changed the stored one: %q", again.Token)
	}
	if err := store.Set(ctx, "nil", nil); err == nil {
		t.Error("storing a nil token must be an error")
	}
}
