package app

import (
	"context"
	"time"

	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

type ScheduleListRequest struct {
	Status schedule.Status
	Page   PageRequest
}

type SchedulePage struct {
	Items      []schedule.Schedule
	NextCursor string
}

type ScheduleRunPage struct {
	Items      []schedule.Run
	NextCursor string
}

type CreateScheduleCommand struct {
	HostID              string
	ModelID             string
	Title               *string
	Objective           string
	FileDeliveryIntent  task.FileDeliveryIntent
	Timing              schedule.Timing
	Budget              task.Budget
	Observation         *schedule.ObservationSpec
	MisfirePolicy       schedule.MisfirePolicy
	NotificationEvents  []schedule.NotificationEvent
	PersonalRule        *schedule.PersonalRuleSelection
	BudgetPolicyVersion schedule.BudgetPolicyVersion `json:"-"`
	BudgetProtection    *schedule.BudgetProtection   `json:"-"`
	// Only trusted callers with an explicit private-chat delivery request set this.
	OriginConversationID string
	executionPolicy      schedule.ExecutionPolicy
}

type UpdateScheduleCommand struct {
	ExpectedVersion     int64
	HostID              *string
	ModelID             *string
	Title               *string
	Objective           *string
	FileDeliveryIntent  *task.FileDeliveryIntent
	Timing              *schedule.Timing
	Budget              *task.Budget
	ObservationSet      bool
	Observation         *schedule.ObservationSpec
	MisfirePolicy       *schedule.MisfirePolicy
	NotificationEvents  *[]schedule.NotificationEvent
	PersonalRuleSet     bool
	PersonalRule        *schedule.PersonalRuleSelection
	BudgetPolicyVersion *schedule.BudgetPolicyVersion `json:"-"`
	BudgetProtectionSet bool                          `json:"-"`
	BudgetProtection    *schedule.BudgetProtection    `json:"-"`
}

type ScheduleActionCommand struct {
	Action           schedule.Action
	ExpectedVersion  int64
	CurrentRunAction schedule.CurrentRunAction
	ExpectedRunID    string
}

type ScheduleActionResult struct {
	Schedule   schedule.Schedule
	CurrentRun *schedule.Run
}

type ScheduleOccurrenceCommit struct {
	ScheduleID         string
	OwnerID            string
	ExpectedVersion    int64
	ExpectedEpoch      int64
	Occurrence         schedule.Occurrence
	NextOccurrence     *schedule.Occurrence
	NotificationEvents []schedule.NotificationEvent
}

// ScheduleStore owns schedule persistence and atomic creation of the ordinary
// Task graph for one scheduled occurrence.
// ScheduleOriginDeliveryStore optionally drains verified terminal responses into opt-in private origins.
type ScheduleOriginDeliveryStore interface {
	DeliverScheduleOriginResults(ctx context.Context, limit int32) error
}

type ScheduleStore interface {
	CreateSchedule(context.Context, schedule.Schedule, IdempotencyRecord) (schedule.Schedule, bool, error)
	ListSchedules(context.Context, string, []string, schedule.Status, PageRequest) (SchedulePage, error)
	GetSchedule(context.Context, string, string) (schedule.Schedule, error)
	UpdateSchedule(context.Context, string, IdempotencyRecord, schedule.Schedule, int64) (schedule.Schedule, error)
	SetScheduleStatus(context.Context, IdempotencyRecord, string, schedule.Status, int64, task.Authorization, string) (schedule.Schedule, error)
	ListScheduleRuns(context.Context, string, string, []string, PageRequest) (ScheduleRunPage, error)
	ListDueSchedules(context.Context, time.Time, int32) ([]schedule.Schedule, error)
	CommitScheduleOccurrence(context.Context, ScheduleOccurrenceCommit) (schedule.Run, bool, error)
}
