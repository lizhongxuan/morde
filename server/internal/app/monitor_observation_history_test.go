package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
)

func TestMonitorServiceObservationHistoryUsesBoundedOwnerScopedRead(t *testing.T) {
	store := &monitorStoreStub{history: []monitor.Observation{{
		Outcome: monitor.OutcomeSatisfied, Reason: "matched", CheckedAt: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
	}}}
	service, err := NewMonitorService(store, &monitorAuthorizationStub{version: 1}, MonitorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items, err := service.ObservationHistory(context.Background(), "u1234567", "n1234567", 0)
	if err != nil || len(items) != 1 || store.historyLimit != 50 {
		t.Fatalf("ObservationHistory() = %#v, %v, limit=%d", items, err, store.historyLimit)
	}
	if _, err := service.ObservationHistory(context.Background(), "bad", "n1234567", 10); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("invalid owner was not hidden: %v", err)
	}
	if _, err := service.ObservationHistory(context.Background(), "u1234567", "n1234567", 101); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("oversized history page was accepted: %v", err)
	}

	store.historyErr = errors.New("database unavailable")
	if _, err := service.ObservationHistory(context.Background(), "u1234567", "n1234567", 10); err == nil || err.Error() != "database unavailable" {
		t.Fatalf("storage error was swallowed: %v", err)
	}
}
