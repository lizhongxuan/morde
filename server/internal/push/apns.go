// Package push is the outbound APNs adapter for opt-in native task notices.
package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/notification"
)

const (
	productionAPNs = "https://api.push.apple.com"
	sandboxAPNs    = "https://api.sandbox.push.apple.com"
)

var (
	appleIdentifier  = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	bundleIdentifier = regexp.MustCompile(`^[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+){1,12}$`)
)

type APNs struct {
	key                            *ecdsa.PrivateKey
	keyID, teamID, topic, endpoint string
	client                         *http.Client
	now                            func() time.Time
	mu                             sync.Mutex
	cachedJWT                      string
	issuedAt                       time.Time
}

func NewAPNs(p8 []byte, keyID, teamID, topic, environment string) (*APNs, error) {
	if !appleIdentifier.MatchString(keyID) || !appleIdentifier.MatchString(teamID) ||
		!bundleIdentifier.MatchString(topic) || !app.ValidIOSPushEnvironment(environment) {
		return nil, errors.New("invalid APNs identifier, topic, or environment")
	}
	block, trailing := pem.Decode(p8)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(trailing)) != 0 {
		return nil, errors.New("invalid APNs signing key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, valid := parsed.(*ecdsa.PrivateKey)
	if err != nil || !valid || key.Curve != elliptic.P256() {
		return nil, errors.New("APNs signing key must be a P-256 PKCS#8 key")
	}
	endpoint := productionAPNs
	if environment == app.IOSPushSandbox {
		endpoint = sandboxAPNs
	}
	transport := &http.Transport{
		ForceAttemptHTTP2:   true,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     90 * time.Second,
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &APNs{key: key, keyID: keyID, teamID: teamID, topic: topic, endpoint: endpoint, client: client, now: time.Now}, nil
}

func (p *APNs) providerToken() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.cachedJWT != "" && !now.Before(p.issuedAt) && now.Sub(p.issuedAt) < 45*time.Minute {
		return p.cachedJWT, nil
	}
	header, _ := json.Marshal(struct {
		Algorithm string `json:"alg"`
		KeyID     string `json:"kid"`
	}{"ES256", p.keyID})
	claims, _ := json.Marshal(struct {
		Issuer   string `json:"iss"`
		IssuedAt int64  `json:"iat"`
	}{p.teamID, now.Unix()})
	encode := base64.RawURLEncoding.EncodeToString
	input := encode(header) + "." + encode(claims)
	hash := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, p.key, hash[:])
	if err != nil {
		return "", err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	p.cachedJWT, p.issuedAt = input+"."+encode(signature), now
	return p.cachedJWT, nil
}

func (p *APNs) Send(ctx context.Context, msg app.IOSPushEnvelope) app.IOSPushDisposition {
	if !app.ValidIOSPushToken(msg.Token) || !notification.ValidID(msg.NotificationID) ||
		!domain.ValidUserID(msg.OwnerID) || !domain.ValidServiceInstanceID(msg.ServiceInstanceID) ||
		!msg.ExpiresAt.After(p.now()) {
		return app.IOSPushDrop
	}
	token, err := p.providerToken()
	if err != nil {
		return app.IOSPushRetry
	}
	// Payload is intentionally constructed from a fixed template. No message,
	// secret, approval details, project name, or original task ID can enter it.
	payload, _ := json.Marshal(struct {
		APS               apnsAlert `json:"aps"`
		NotificationID    string    `json:"morde_notification_id"`
		AccountID         string    `json:"morde_account_id"`
		ServiceInstanceID string    `json:"morde_service_instance_id"`
	}{apnsAlert{apnsAlertText{"Morde", "打开 Morde 查看任务更新"}}, msg.NotificationID, msg.OwnerID, msg.ServiceInstanceID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+"/3/device/"+msg.Token, bytes.NewReader(payload))
	if err != nil {
		return app.IOSPushDrop
	}
	req.Header.Set("authorization", "bearer "+token)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("apns-topic", p.topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("apns-collapse-id", msg.NotificationID)
	req.Header.Set("apns-expiration", strconv.FormatInt(msg.ExpiresAt.Unix(), 10))
	resp, err := p.client.Do(req)
	if err != nil {
		// Do not log the HTTP error: it can contain the device token in its URL.
		return app.IOSPushRetry
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		return app.IOSPushAccepted
	}
	if resp.StatusCode == http.StatusGone {
		return app.IOSPushInvalidToken
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || resp.StatusCode == http.StatusForbidden {
		return app.IOSPushRetry
	}
	if resp.StatusCode == http.StatusBadRequest {
		var response struct {
			Reason string `json:"reason"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&response) == nil &&
			(response.Reason == "BadDeviceToken" || response.Reason == "DeviceTokenNotForTopic") {
			return app.IOSPushInvalidToken
		}
	}
	return app.IOSPushDrop
}

type apnsAlert struct {
	Alert apnsAlertText `json:"alert"`
}

type apnsAlertText struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}
