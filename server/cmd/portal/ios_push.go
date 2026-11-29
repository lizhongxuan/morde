package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/prometheus/client_golang/prometheus"

	"morde/server/internal/api"
	"morde/server/internal/app"
	"morde/server/internal/config"
	"morde/server/internal/push"
)

// Guard against a typed nil interface advertising a disabled feature.
func iosPushDependency(service *app.IOSPushService) api.IOSPushNotificationService {
	if service == nil {
		return nil
	}
	return service
}

func newIOSPushProvider(cfg config.IOSPush, registry prometheus.Registerer) (app.IOSPushProvider, error) {
	key, err := os.ReadFile(cfg.KeyFile)
	if err != nil {
		return nil, errors.New("cannot read iOS push signing key")
	}
	defer clear(key)
	provider, err := push.NewAPNs(key, cfg.KeyID, cfg.TeamID, cfg.Topic, cfg.Environment)
	if err != nil {
		return nil, fmt.Errorf("initialize iOS push adapter: %w", err)
	}
	outcomes := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cloudhost_ios_push_provider_outcomes_total",
		Help: "APNs provider request outcomes; acceptance does not imply device delivery.",
	}, []string{"outcome"})
	if err := registry.Register(outcomes); err != nil {
		return nil, fmt.Errorf("register iOS push metrics: %w", err)
	}
	return &meteredIOSPushProvider{provider: provider, outcomes: outcomes}, nil
}

type meteredIOSPushProvider struct {
	provider app.IOSPushProvider
	outcomes *prometheus.CounterVec
}

func (p *meteredIOSPushProvider) Send(ctx context.Context, message app.IOSPushEnvelope) app.IOSPushDisposition {
	outcome := p.provider.Send(ctx, message)
	label := "dropped"
	switch outcome {
	case app.IOSPushAccepted:
		label = "accepted"
	case app.IOSPushRetry:
		label = "retry"
	case app.IOSPushInvalidToken:
		label = "invalid_token"
	}
	p.outcomes.WithLabelValues(label).Inc()
	return outcome
}
