package soap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWithHTTPClient_DoesNotFollowRedirectsByDefault(t *testing.T) {
	var targetCalls int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetCalls, 1)
		_, _ = w.Write([]byte(okEnvelope))
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	var resp pingResponse
	c := NewClient(WithHTTPClient(&http.Client{}))
	if err := c.Call(context.Background(), redirector.URL, "", &pingRequest{}, &resp); err == nil {
		t.Fatal("expected error on redirect")
	}
	if n := atomic.LoadInt32(&targetCalls); n != 0 {
		t.Fatalf("credentials forwarded to the redirect target %d time(s)", n)
	}

	// An explicit policy is respected.
	follow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	if err := NewClient(WithHTTPClient(follow)).Call(context.Background(), redirector.URL, "", &pingRequest{}, &resp); err != nil {
		t.Fatalf("explicit redirect policy ignored: %v", err)
	}
}

func TestWithTimeout_DoesNotModifyCallersClient(t *testing.T) {
	shared := &http.Client{Timeout: time.Minute}
	c := NewClient(WithHTTPClient(shared), WithTimeout(time.Second))
	if shared.Timeout != time.Minute || shared.CheckRedirect != nil {
		t.Error("the caller's http.Client was modified")
	}
	if c.httpClient.Timeout != time.Second {
		t.Errorf("timeout = %v, want 1s", c.httpClient.Timeout)
	}
}

func TestWithHTTPClient_NilKeepsDefault(t *testing.T) {
	if c := NewClient(WithHTTPClient(nil)); c.httpClient == nil {
		t.Fatal("nil http.Client must keep the default")
	}
}

// The WSAA response carries credentials: errors quote part of the body, and
// those errors end up in logs.
func TestCall_ErrorsDoNotLeakCredentials(t *testing.T) {
	bodies := map[string]struct {
		status int
		body   string
	}{
		"malformed 200, escaped": {200, "<Envelope><loginCmsReturn>&lt;token&gt;SECRETO1&lt;/token&gt;&lt;sign&gt;SECRETO2&lt;/sign&gt;"},
		"malformed 200, plain":   {200, "<Envelope><token>SECRETO1</token><sign>SECRETO2"},
		"echoed request on 400":  {400, "<ar:Token>SECRETO1</ar:Token><ar:Sign>SECRETO2</ar:Sign>"},
		"attributes":             {400, `<Token xmlns="x">SECRETO1</Token><Sign a="b">SECRETO2</Sign>`},
		"cms request echoed":     {400, "<in0>SECRETO1</in0>"},
	}
	for name, tc := range bodies {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			var resp pingResponse
			err := NewClient().Call(context.Background(), srv.URL, "", &pingRequest{}, &resp)
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), "SECRETO") {
				t.Errorf("credentials in the error: %v", err)
			}
		})
	}
}

func TestWithRetry_InvalidValues(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(okEnvelope))
	}))
	defer srv.Close()
	var resp pingResponse
	if err := NewClient(WithRetry(-1, time.Second)).Call(context.Background(), srv.URL, "", &pingRequest{}, &resp); err != nil {
		t.Fatalf("negative retries must mean no retries, got %v", err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("expected 1 attempt, got %d", n)
	}
}

func TestRetryDelay_IsCapped(t *testing.T) {
	for _, attempt := range []int{10, 40, 64, 200} {
		if d := retryDelay(time.Second, attempt); d != maxRetryDelay {
			t.Errorf("attempt %d: delay %v, want %v", attempt, d, maxRetryDelay)
		}
	}
	if d := retryDelay(time.Second, 2); d != 2*time.Second {
		t.Errorf("attempt 2: %v, want 2s", d)
	}
}

func TestMaxCallDuration(t *testing.T) {
	c := NewClient(WithTimeout(30*time.Second), WithRetry(2, time.Second))
	if d := c.MaxCallDuration(); d != 93*time.Second {
		t.Errorf("got %v, want 93s", d)
	}
	if d := NewClient(WithTimeout(0)).MaxCallDuration(); d != 0 {
		t.Errorf("without a timeout there is no bound, got %v", d)
	}
}
