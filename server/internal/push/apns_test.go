package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAPNsPayloadIsGenericAndResponseIsClassified(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	p8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	provider, err := NewAPNs(p8, "ABC1234567", "ABC7654321", "test.morde.ios", app.IOSPushSandbox)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 10, 1, 2, 3, 0, time.UTC)
	provider.now = func() time.Time { return now }
	envelope := app.IOSPushEnvelope{
		Token: strings.Repeat("ab", 32), ServiceInstanceID: "0802ad8b-ca55-47fa-bd44-554e8bc3d9b0",
		OwnerID: "u1234567", NotificationID: "n1234567", ExpiresAt: now.Add(time.Hour),
	}
	lastJWT := ""
	for _, tc := range []struct {
		name, response string
		code           int
		want           app.IOSPushDisposition
	}{
		{"accepted", "", 200, app.IOSPushAccepted},
		{"inactive token", "", 410, app.IOSPushInvalidToken},
		{"invalid topic token", `{"reason":"DeviceTokenNotForTopic"}`, 400, app.IOSPushInvalidToken},
		{"malformed request", `{"reason":"BadPriority"}`, 400, app.IOSPushDrop},
		{"rate limit", "", 429, app.IOSPushRetry},
		{"provider transient", "", 503, app.IOSPushRetry},
		{"provider signing failure", "", 403, app.IOSPushRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.String() != sandboxAPNs+"/3/device/"+envelope.Token ||
					r.Header.Get("apns-collapse-id") != envelope.NotificationID || r.Header.Get("apns-expiration") == "" ||
					r.Header.Get("apns-topic") != "test.morde.ios" || r.Header.Get("apns-push-type") != "alert" {
					t.Fatalf("invalid APNs transport metadata")
				}
				jwt := strings.TrimPrefix(r.Header.Get("authorization"), "bearer ")
				parts := strings.Split(jwt, ".")
				if len(parts) != 3 || (lastJWT != "" && lastJWT != jwt) {
					t.Fatal("invalid or unnecessarily rotated provider token")
				}
				lastJWT = jwt
				signed := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
				sig, err := base64.RawURLEncoding.DecodeString(parts[2])
				if err != nil || !validAPNsTestSignature(key, signed[:], sig) {
					t.Fatal("invalid ES256 signature")
				}
				var value map[string]any
				if err := json.NewDecoder(r.Body).Decode(&value); err != nil || len(value) != 4 ||
					value["morde_notification_id"] != envelope.NotificationID || value["morde_account_id"] != envelope.OwnerID ||
					value["morde_service_instance_id"] != envelope.ServiceInstanceID || value["aps"] == nil {
					t.Fatalf("unexpected APNs payload: %v, %v", value, err)
				}
				return &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})
			if result := provider.Send(context.Background(), envelope); result != tc.want {
				t.Fatalf("send returned %v, want %v", result, tc.want)
			}
		})
	}
}

func validAPNsTestSignature(key *ecdsa.PrivateKey, hash, sig []byte) bool {
	if len(sig) != 64 {
		return false
	}
	return ecdsa.Verify(&key.PublicKey, hash, new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
}
