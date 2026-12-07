package app

import (
	"context"

	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
)

const maxMonitorObservationHistory int32 = 100

type MonitorObservationHistoryStore interface {
	GetMonitorObservationHistory(context.Context, string, string, int32) ([]monitor.Observation, error)
}

// ObservationHistory returns recent bounded evidence for an owner-scoped
// monitor. Raw probe output is never persisted or returned.
func (service *MonitorService) ObservationHistory(ctx context.Context, ownerID, id string, limit int32) ([]monitor.Observation, error) {
	if service == nil || service.store == nil {
		return nil, domain.NewError(domain.CodeUnsupported, "monitor service is unavailable")
	}
	if !domain.ValidUserID(ownerID) || !monitor.ValidID(id) {
		return nil, domain.NewError(domain.CodeNotFound, "monitor not found")
	}
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > maxMonitorObservationHistory {
		return nil, domain.InvalidArgument("limit", "monitor observation limit is out of range")
	}
	reader, ok := service.store.(MonitorObservationHistoryStore)
	if !ok {
		return nil, domain.NewError(domain.CodeUnsupported, "monitor observation history is unavailable")
	}
	return reader.GetMonitorObservationHistory(ctx, ownerID, id, limit)
}
