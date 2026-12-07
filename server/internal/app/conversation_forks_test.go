package app

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
)

type conversationForkAppStore struct {
	*taskStoreStub
	source            conversation.Conversation
	anchorSequence    int64
	messages          []conversation.Message
	command           CreateConversationForkStoreCommand
	projectListCalls  int
	personalListCalls int
}

func (s *conversationForkAppStore) GetConversation(_ context.Context, id, ownerID string) (conversation.Conversation, error) {
	if id != s.source.ID || ownerID != s.source.OwnerID {
		return conversation.Conversation{}, nil
	}
	return s.source, nil
}

func (s *conversationForkAppStore) GetProjectConversation(_ context.Context, actorID, projectID, conversationID string) (conversation.Conversation, error) {
	if actorID == "" || projectID != s.source.ProjectID || conversationID != s.source.ID {
		return conversation.Conversation{}, nil
	}
	return s.source, nil
}

func (s *conversationForkAppStore) ListMessages(context.Context, string, string, PageRequest) (MessagePage, error) {
	s.personalListCalls++
	return MessagePage{Items: append([]conversation.Message(nil), s.messages...)}, nil
}

func (s *conversationForkAppStore) ListProjectConversationMessages(context.Context, string, string, string, PageRequest) (MessagePage, error) {
	s.projectListCalls++
	return MessagePage{Items: append([]conversation.Message(nil), s.messages...)}, nil
}

func (s *conversationForkAppStore) GetConversationForkAnchorSequence(context.Context, string, string, string, string) (int64, error) {
	return s.anchorSequence, nil
}

func (s *conversationForkAppStore) CreateConversationFork(_ context.Context, command CreateConversationForkStoreCommand) (ConversationForkRecord, bool, error) {
	s.command = command
	branch := command.Branch
	branch.CreatedAt = time.Now().UTC()
	branch.UpdatedAt = branch.CreatedAt
	return ConversationForkRecord{Conversation: branch, SourceConversationID: command.Source.ID,
		SourceMessageID: command.AnchorMessageID, SourceVariantGroupID: command.AnchorVariantGroupID,
		SourceVariantVersion: command.AnchorVariantVersion, SourceMessageSequence: command.AnchorSequence,
		CopiedMessageCount: len(command.Messages), ContextTruncated: command.ContextTruncated}, false, nil
}

type conversationForkProjectAccess struct {
	role  project.Role
	calls int
}

func (s *conversationForkProjectAccess) RequireAccess(_ context.Context, principal identity.Principal, projectID string, minimum project.Role) (project.Member, error) {
	s.calls++
	if projectID != "j1234567" || principal.UserID == "" {
		return project.Member{}, nil
	}
	s.role = minimum
	return project.Member{ProjectID: projectID, UserID: principal.UserID, Role: project.RoleMember, Version: 1}, nil
}

func TestCreateConversationForkCopiesOrderedStableHistoryForPersonalAndProject(t *testing.T) {
	for _, projectID := range []string{"", "j1234567"} {
		name := "personal"
		if projectID != "" {
			name = "project"
		}
		t.Run(name, func(t *testing.T) {
			principal := taskTestPrincipal()
			sourceOwner := principal.UserID
			if projectID != "" {
				sourceOwner = "u7654321"
			}
			source := conversation.Conversation{ID: "c1234567", OwnerID: sourceOwner, ProjectID: projectID, Title: "source", ModelID: "m1234567"}
			anchor := conversation.Message{ID: "m4444444", ConversationID: source.ID, OwnerID: sourceOwner, ActorID: sourceOwner,
				Sequence: 4, Role: conversation.RoleAssistant, Content: "selected version", VariantGroupID: "m1111111", VariantVersion: 2,
				DeliveryStatus: conversation.DeliveryApplied}
			store := &conversationForkAppStore{taskStoreStub: &taskStoreStub{}, source: source, anchorSequence: anchor.Sequence,
				messages: []conversation.Message{
					anchor,
					{ID: "m3333333", ConversationID: source.ID, OwnerID: sourceOwner, ActorID: sourceOwner,
						Sequence: 3, Role: conversation.RoleAssistant, Content: "prior reply", VariantGroupID: "m1111111", VariantVersion: 1,
						DeliveryStatus: conversation.DeliveryApplied},
					{ID: "m2222222", ConversationID: source.ID, OwnerID: sourceOwner, ActorID: sourceOwner,
						Sequence: 2, Role: conversation.RoleUser, Content: "still running", TaskID: "q1234567",
						RoutingStatus: conversation.RoutingProcessing, DeliveryStatus: conversation.DeliveryApplied},
					{ID: "m1111111", ConversationID: source.ID, OwnerID: sourceOwner, ActorID: sourceOwner,
						Sequence: 1, Role: conversation.RoleUser, Content: "first request", DeliveryStatus: conversation.DeliveryApplied},
				},
			}
			access := &conversationForkProjectAccess{}
			service := &TaskService{store: store, projectAccess: access}
			result, replayed, err := service.CreateConversationFork(context.Background(), principal, CreateConversationForkCommand{
				ProjectID: projectID, ConversationID: source.ID, AnchorMessageID: anchor.ID,
				AnchorVariantGroupID: anchor.VariantGroupID, AnchorVariantVersion: anchor.VariantVersion,
				IdempotencyKey: "conversation-fork-key-01",
			})
			if err != nil || replayed || result.SourceMessageID != anchor.ID || result.SourceVariantVersion != 2 ||
				result.CopiedMessageCount != 3 || !result.ContextTruncated {
				t.Fatalf("create conversation fork = %#v, replayed=%t, err=%v", result, replayed, err)
			}
			got := store.command.Messages
			if len(got) != 3 || got[0].SourceSequence != 1 || got[1].SourceSequence != 3 || got[2].SourceSequence != 4 ||
				got[2].SourceMessageID != anchor.ID || got[2].Content != anchor.Content || store.command.Branch.ProjectID != projectID ||
				store.command.Branch.HostID != "" || store.command.Branch.ModelID != source.ModelID {
				t.Fatalf("fork context order or scope = %#v command=%#v", got, store.command)
			}
			if projectID == "" && (store.personalListCalls != 1 || store.projectListCalls != 0 || access.calls != 0) {
				t.Fatalf("personal fork used wrong read/access path: %#v access=%#v", store, access)
			}
			if projectID != "" && (store.projectListCalls != 1 || store.personalListCalls != 0 || access.calls != 1 || access.role != project.RoleMember) {
				t.Fatalf("project fork did not require current member access: %#v access=%#v", store, access)
			}
		})
	}
}
