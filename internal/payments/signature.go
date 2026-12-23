package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/tomato-live/tomato/internal/httpapi"
)

// ParsedSignature holds the timestamp and all v1 HMAC hex candidates from X-Signature.
type ParsedSignature struct {
	Timestamp int64
	V1        []string
}

// ParseSignatureHeader parses "t=<unix>,v1=<hex>[,v1=<hex2>...]".
func ParseSignatureHeader(header string) (ParsedSignature, *httpapi.APIError) {
	header = strings.TrimSpace(header)
	if header == "" {
		return ParsedSignature{}, httpapi.ErrBadRequest(httpapi.CodeInvalidSignatureHeader, "Missing X-Signature header", nil)
	}

	var parsed ParsedSignature
	hasT := false
	parts := strings.Split(header, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			return ParsedSignature{}, httpapi.ErrBadRequest(httpapi.CodeInvalidSignatureHeader, "Malformed X-Signature header", nil)
		}
		k := strings.TrimSpace(kv[0])
		v := strings.TrimSpace(kv[1])
		switch k {
		case "t":
			ts, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return ParsedSignature{}, httpapi.ErrBadRequest(httpapi.CodeInvalidSignatureHeader, "Invalid timestamp in X-Signature header", nil)
			}
			parsed.Timestamp = ts
			hasT = true
		case "v1":
			if v != "" {
				parsed.V1 = append(parsed.V1, strings.ToLower(v))
			}
		}
	}

	if !hasT || len(parsed.V1) == 0 {
		return ParsedSignature{}, httpapi.ErrBadRequest(httpapi.CodeInvalidSignatureHeader, "X-Signature must contain t and at least one v1 signature", nil)
	}
	return parsed, nil
}

// ComputeSignature calculates lowercase hex HMAC-SHA256(key=literal secret, msg=t+"."+rawBody).
func ComputeSignature(secret string, timestamp int64, rawBody []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(rawBody)
	return hex.EncodeToString(mac.Sum(nil))
}

// FormatSignatureHeader builds a valid X-Signature header value.
func FormatSignatureHeader(secret string, timestamp int64, rawBody []byte) string {
	sig := ComputeSignature(secret, timestamp, rawBody)
	return fmt.Sprintf("t=%d,v1=%s", timestamp, sig)
}

// VerifySignature checks header format, timestamp tolerance window, and constant-time HMAC match.
// Returns the verified Unix timestamp on success.
func VerifySignature(header, secret string, rawBody []byte, now time.Time, tolerance time.Duration) (int64, *httpapi.APIError) {
	parsed, apiErr := ParseSignatureHeader(header)
	if apiErr != nil {
		return 0, apiErr
	}

	diff := math.Abs(float64(now.UTC().Unix() - parsed.Timestamp))
	if diff > tolerance.Seconds() {
		return 0, httpapi.ErrUnauthorized(httpapi.CodeSignatureExpired, "Webhook signature timestamp is outside tolerance window")
	}

	expectedHex := ComputeSignature(secret, parsed.Timestamp, rawBody)
	expectedBytes, err := hex.DecodeString(expectedHex)
	if err != nil {
		return 0, httpapi.ErrInternal()
	}

	for _, candidate := range parsed.V1 {
		candBytes, err := hex.DecodeString(candidate)
		if err != nil {
			continue
		}
		if hmac.Equal(expectedBytes, candBytes) {
			return parsed.Timestamp, nil
		}
	}

	return 0, httpapi.ErrUnauthorized(httpapi.CodeInvalidSignature, "Webhook signature verification failed")
}
