package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"morde/server/internal/api"
	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

type scheduleActionTestAuthorizer struct {
	projectConversationTestAuthorization
}

func (scheduleActionTestAuthorizer) ValidateScheduleAuthorization(context.Context, string, task.Authorization) error {
	return nil
}

func TestPostgresScheduleRunActionsThroughHTTP(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	auth := scheduleActionTestAuthorizer{}
	service, err := app.NewScheduleService(store, auth, auth)
	if err != nil {
		t.Fatal(err)
	}
	router, err := api.New(api.Deps{
		Hosts: k4FixtureHostService{}, TLSAuthorizer: k4FixtureHostService{},
		Verifier: k4FixtureVerifier{ownerID: owner.ID}, Auth: k4FixtureAuth{}, Schedules: service, MCPDisabled: true,
	}, api.Options{
		Logger: zap.NewNop(), Metrics: prometheus.NewRegistry(), APIMaxBodyBytes: 1 << 20, MCPMaxBodyBytes: 1 << 20,
		SessionTTL: time.Hour, HostScheme: "http", PortalDomain: "morde.test", HostSuffix: "hosts.invalid", PreviewPortMin: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	credential, _, err := identity.NewCredential(identity.KindSession, testSessionTokenID(owner.ID))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name           string
		action         schedule.CurrentRunAction
		staleVersion   bool
		anotherRun     bool
		lockRun        bool
		wantHTTP       int
		wantTaskStatus task.Status
		wantDetail     string
	}{
		{"keep current run", schedule.CurrentRunContinue, false, false, false, http.StatusOK, task.StatusQueued, ""},
		{"cancel and replay", schedule.CurrentRunCancel, false, false, false, http.StatusOK, task.StatusCancelling, ""},
		{"stale definition", schedule.CurrentRunCancel, true, false, false, http.StatusConflict, task.StatusQueued, "expected_version"},
		{"different current run", schedule.CurrentRunCancel, false, true, false, http.StatusConflict, task.StatusQueued, "expected_run_id"},
		{"busy current task", schedule.CurrentRunCancel, false, false, true, http.StatusConflict, task.StatusQueued, "expected_run_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timing := schedule.Timing{Kind: schedule.TimingDaily, StartsOn: time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02"),
				LocalTime: "10:00", TimeZone: "UTC"}
			events := []schedule.NotificationEvent{schedule.NotifyCompleted}
			value, _ := createPostgresSchedule(t, ctx, store, owner.ID, "", timing, schedule.MisfireSkip, events)
			due, err := schedule.FirstOccurrence(timing, time.Now().UTC().AddDate(0, 0, -2))
			if err != nil {
				t.Fatal(err)
			}
			var next schedule.Occurrence
			next, err = schedule.NextOccurrence(timing, due.Key)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE schedules SET next_occurrence_key=$2,next_run_at=$3,next_check_at=$4 WHERE id=$1`,
				value.ID, due.Key, due.ScheduledAt, due.CheckAt); err != nil {
				t.Fatal(err)
			}
			run, committed, err := store.CommitScheduleOccurrence(ctx, app.ScheduleOccurrenceCommit{
				ScheduleID: value.ID, OwnerID: owner.ID, ExpectedVersion: value.Version, ExpectedEpoch: value.ExecutionEpoch,
				Occurrence: due, NextOccurrence: &next, NotificationEvents: events,
			})
			if err != nil || !committed || run.TaskID == nil {
				t.Fatalf("launch scheduled occurrence: %#v, committed=%t, err=%v", run, committed, err)
			}

			expectedVersion := value.Version
			if tc.staleVersion {
				change := testIdempotency(owner.ID, "schedule.update", "schedule-edit-"+value.ID)
				change.ResourceID = value.ID
				value.Title = "Edited after opening the schedule"
				value, err = store.UpdateSchedule(ctx, owner.ID, change, value, value.Version)
				if err != nil {
					t.Fatal(err)
				}
			}
			payload := map[string]any{"action": "disable", "expected_version": expectedVersion, "current_run_action": tc.action}
			if tc.action == schedule.CurrentRunCancel {
				payload["expected_run_id"] = run.ID
				if tc.anotherRun {
					payload["expected_run_id"] = mustID(t, schedule.NewRunID)
				}
			}
			var lock pgx.Tx
			if tc.lockRun {
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				lock = tx
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, `SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, *run.TaskID); err != nil {
					t.Fatal(err)
				}
			}

			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			invoke := func(expected *httptest.ResponseRecorder) *httptest.ResponseRecorder {
				t.Helper()
				requestCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("http://morde.test/api/schedules/%s/actions", value.ID), strings.NewReader(string(body))).WithContext(requestCtx)
				request.AddCookie(&http.Cookie{Name: "ch_portal", Value: credential})
				request.Header.Set("Origin", "http://morde.test")
				request.Header.Set("Idempotency-Key", "disable-schedule-"+value.ID)
				request.Header.Set("Content-Type", "application/json")
				reply := httptest.NewRecorder()
				router.ServeHTTP(reply, request)
				if reply.Code != tc.wantHTTP || (tc.wantDetail != "" && !strings.Contains(reply.Body.String(), tc.wantDetail)) {
					t.Fatalf("schedule action = %d %s, want status %d and detail %q", reply.Code, reply.Body, tc.wantHTTP, tc.wantDetail)
				}
				if expected != nil && (reply.Code != expected.Code || reply.Body.String() != expected.Body.String()) {
					t.Fatalf("same-key replay has different result: first %s replay %s", expected.Body, reply.Body)
				}
				return reply
			}
			reply := invoke(nil)
			if lock != nil {
				if err := lock.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if tc.wantTaskStatus == task.StatusCancelling {
				if !strings.Contains(reply.Body.String(), `"status":"stopping"`) {
					t.Fatalf("cancel action must report settling, not cancelled: %s", reply.Body)
				}
				invoke(reply)
			}

			current, err := store.GetSchedule(ctx, owner.ID, value.ID)
			if err != nil || current.CurrentRun == nil || current.CurrentRun.ID != run.ID {
				t.Fatalf("current run = %#v, %v", current.CurrentRun, err)
			}
			wantStatus, wantVersion, wantStops := schedule.StatusEnabled, value.Version, 0
			if tc.wantHTTP == http.StatusOK {
				wantStatus, wantVersion = schedule.StatusDisabled, value.Version+1
			}
			if tc.wantTaskStatus == task.StatusCancelling {
				wantStops = 1
			}
			if current.Status != wantStatus || current.Version != wantVersion ||
				(current.NextCheckAt == nil) != (wantStatus == schedule.StatusDisabled) {
				t.Fatalf("schedule after action = status %s version %d next %v, want %s v%d", current.Status, current.Version, current.NextCheckAt, wantStatus, wantVersion)
			}
			var status task.Status
			var stops int
			if err := pool.QueryRow(ctx, `SELECT status,(SELECT count(*) FROM task_stop_requests WHERE task_id=$1 AND action='cancel')
FROM tasks WHERE id=$1`, *run.TaskID).Scan(&status, &stops); err != nil || status != tc.wantTaskStatus || stops != wantStops {
				t.Fatalf("task after action = status %s stop requests %d (%v), want %s/%d", status, stops, err, tc.wantTaskStatus, wantStops)
			}
		})
	}
}
