package app

import (
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestTaskDetailsJSONOmitsPreviousRevisionPlan(t *testing.T) {
	details := TaskDetails{
		Plan:                 &task.Plan{Goal: "current task goal"},
		PreviousRevisionPlan: &task.Plan{Goal: "historical goal used for requirement rebasing"},
	}
	encoded, err := json.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "current task goal") || strings.Contains(string(encoded), "historical goal") || strings.Contains(string(encoded), "PreviousRevisionPlan") {
		t.Fatalf("Task details serialized internal revision context: %s", encoded)
	}
}
