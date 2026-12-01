package app

import (
	"context"

	"morde/server/internal/domain"
)

func (s *cloudDSHMCPStoreStub) RecordTaskGitHubIssueBaseline(_ context.Context,
	value TaskGitHubIssueBaselineEvidence) (StoredTaskGitHubIssueBaseline, bool, error) {
	if err := ValidateTaskGitHubIssueBaselineEvidence(value); err != nil {
		return StoredTaskGitHubIssueBaseline{}, false, err
	}
	s.lastBaseline = &value
	return StoredTaskGitHubIssueBaseline{Evidence: value, Current: true}, false, nil
}

func (*cloudDSHMCPStoreStub) GetTaskGitHubIssueBaseline(context.Context, string, string, int64, []byte) (StoredTaskGitHubIssueBaseline, error) {
	return StoredTaskGitHubIssueBaseline{}, domain.NewError(domain.CodeNotFound, "issue baseline not found")
}
