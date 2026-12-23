package payments

import (
	"net/http"
	"testing"
	"time"

	"github.com/tomato-live/tomato/internal/httpapi"
)

func TestVerifySignature(t *testing.T) {
	secret := "whsec_aiopen_r2_test"
	now := time.Unix(1700000000, 0).UTC()
	body := []byte(`{"id":"evt_1","type":"payment.succeeded","data":{"order_id":"abc","amount":240}}`)

	t.Run("valid signature", func(t *testing.T) {
		hdr := FormatSignatureHeader(secret, now.Unix(), body)
		ts, err := VerifySignature(hdr, secret, body, now, 300*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ts != now.Unix() {
			t.Fatalf("got ts=%d want %d", ts, now.Unix())
		}
	})

	t.Run("key rotation multiple v1", func(t *testing.T) {
		good := ComputeSignature(secret, now.Unix(), body)
		hdr := "t=1700000000,v1=0000deadbeef,v1=" + good
		if _, err := VerifySignature(hdr, secret, body, now, 300*time.Second); err != nil {
			t.Fatalf("expected second v1 to pass: %v", err)
		}
	})

	t.Run("tampered body rejected", func(t *testing.T) {
		hdr := FormatSignatureHeader(secret, now.Unix(), body)
		tampered := append([]byte{}, body...)
		tampered = append(tampered, ' ')
		_, err := VerifySignature(hdr, secret, tampered, now, 300*time.Second)
		if err == nil || err.GetStatus() != http.StatusUnauthorized || err.Err.Code != httpapi.CodeInvalidSignature {
			t.Fatalf("expected 401 INVALID_SIGNATURE, got %v", err)
		}
	})

	t.Run("stale timestamp rejected", func(t *testing.T) {
		oldTS := now.Unix() - 301
		hdr := FormatSignatureHeader(secret, oldTS, body)
		_, err := VerifySignature(hdr, secret, body, now, 300*time.Second)
		if err == nil || err.GetStatus() != http.StatusUnauthorized || err.Err.Code != httpapi.CodeSignatureExpired {
			t.Fatalf("expected 401 SIGNATURE_EXPIRED, got %v", err)
		}
	})

	t.Run("malformed header rejected", func(t *testing.T) {
		_, err := VerifySignature("bad-header", secret, body, now, 300*time.Second)
		if err == nil || err.GetStatus() != http.StatusBadRequest || err.Err.Code != httpapi.CodeInvalidSignatureHeader {
			t.Fatalf("expected 400 INVALID_SIGNATURE_HEADER, got %v", err)
		}
	})
}

func TestParseRupeesToPaise(t *testing.T) {
	p, err := httpapi.ParseRupeesToPaise("159.50")
	if err != nil || p != 15950 {
		t.Fatalf("got %d err=%v", p, err)
	}
	if _, err := httpapi.ParseRupeesToPaise("10.123"); err == nil {
		t.Fatalf("expected error for >2 decimals")
	}
	if _, err := httpapi.ParseRupeesToPaise("0"); err == nil {
		t.Fatalf("expected error for zero amount")
	}
}
