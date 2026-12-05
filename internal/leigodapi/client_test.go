package leigodapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPauseHostFailoverAndCodes(t *testing.T) {
	// Primary fails with 418 WAF, fallback succeeds with 400803 (already paused) or 0.
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("CloudWAF blocked"))
	}))
	defer primary.Close()

	mode := "ok"
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "ok":
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case "already":
			_, _ = w.Write([]byte(`{"code":400803,"msg":"already paused","data":{}}`))
		case "expired":
			_, _ = w.Write([]byte(`{"code":400007,"msg":"expired","data":{}}`))
		}
	}))
	defer fallback.Close()

	c := NewClient(2*time.Second, primary.URL, fallback.URL)
	ctx := context.Background()

	res, err := c.Pause(ctx, "tok_valid_1234567890")
	if err != nil {
		t.Fatalf("Pause ok: %v", err)
	}
	if !res.Changed || res.AlreadyPaused || res.HostUsed != fallback.URL {
		t.Fatalf("unexpected PauseResult: %+v", res)
	}

	mode = "already"
	res2, err := c.Pause(ctx, "tok_valid_1234567890")
	if err != nil {
		t.Fatalf("Pause already: %v", err)
	}
	if res2.Changed || !res2.AlreadyPaused {
		t.Fatalf("expected AlreadyPaused=true Changed=false, got %+v", res2)
	}

	mode = "expired"
	_, err = c.Pause(ctx, "tok_expired")
	if !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expected ErrSessionExpired, got %v", err)
	}
}
