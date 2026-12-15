package app

import (
	"context"
	"encoding/base64"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
)

const (
	conversationForkHistoryLimit = 256
	conversationForkContextBytes = 32 << 10
)

// CreateConversationForkCommand identifies one visible message version as the
// immutable boundary for a newly independent conversation.
type CreateConversationForkCommand struct {
	ProjectID            string
	ConversationID       string
	AnchorMessageID      string
	AnchorVariantGroupID string
	AnchorVariantVersion int64
	Title                string
	IdempotencyKey       string
	ServiceInstanceID    string
}

// ConversationForkMessage is the user-visible text snapshot copied into a
// branch. Task relationships are used only to reject in-flight context; they
// are never written to the new conversation.
type ConversationForkMessage struct {
	SourceMessageID      string
	SourceSequence       int64
	ActorID              string
	Role                 conversation.Role
	Content              string
	TaskID               string
	RelatedTaskID        string
	DuplicateOfMessageID string
	MessageKind          conversation.MessageKind
	SourceKind           string
	DeliveryStatus       conversation.DeliveryStatus
	RoutingStatus        conversation.RoutingStatus
	OutputStatus         conversation.OutputStatus
	OutputTaskRevision   *int64
	VariantGroupID       string
	VariantVersion       int64
	HasAttachments       bool
	HasToolActivity      bool
}

// CreateConversationForkStoreCommand is the atomic store write input. The
// store rechecks membership, source sequence/version and message stability in
// the same transaction that creates the branch.
type CreateConversationForkStoreCommand struct {
	Branch               conversation.Conversation
	Source               conversation.Conversation
	AnchorMessageID      string
	AnchorVariantGroupID string
	AnchorVariantVersion int64
	AnchorSequence       int64
	Messages             []ConversationForkMessage
	ContextTruncated     bool
	Idempotency          IdempotencyRecord
	ServiceInstanceID    string
}

type ConversationForkRecord struct {
	Conversation          conversation.Conversation
	SourceConversationID  string
	SourceMessageID       string
	SourceVariantGroupID  string
	SourceVariantVersion  int64
	SourceMessageSequence int64
	CopiedMessageCount    int
	ContextTruncated      bool
}

type ConversationForkStore interface {
	GetConversationForkAnchorSequence(context.Context, string, string, string, string) (int64, error)
	CreateConversationFork(context.Context, CreateConversationForkStoreCommand) (ConversationForkRecord, bool, error)
}

// CreateConversationFork creates an independent personal or project
// conversation from authorized text through an exact, visible message version.
func (s *TaskService) CreateConversationFork(ctx context.Context, principal identity.Principal,
	command CreateConversationForkCommand) (ConversationForkRecord, bool, error) {
	if err := validateConversationPrincipal(principal, identity.ScopeTaskSubmit); err != nil {
		return ConversationForkRecord{}, false, err
	}
	if (command.ProjectID != "" && !project.ValidID(command.ProjectID)) || !domain.ValidConversationID(command.ConversationID) ||
		!domain.ValidMessageID(command.AnchorMessageID) || !domain.ValidMessageID(command.AnchorVariantGroupID) ||
		command.AnchorVariantVersion < 1 {
		return ConversationForkRecord{}, false, domain.NewError(domain.CodeNotFound, "conversation message version not found")
	}
	if err := validateIdempotencyKey(command.IdempotencyKey); err != nil {
		return ConversationForkRecord{}, false, err
	}
	if command.ServiceInstanceID != "" && !domain.ValidServiceInstanceID(command.ServiceInstanceID) {
		return ConversationForkRecord{}, false, domain.InvalidArgument("service_instance_id", "service instance id is invalid")
	}
	command.Title = strings.TrimSpace(command.Title)
	if command.Title == "" {
		command.Title = "会话分支"
	}
	if !utf8.ValidString(command.Title) || strings.ContainsRune(command.Title, '\x00') || utf8.RuneCountInString(command.Title) > 120 {
		return ConversationForkRecord{}, false, domain.InvalidArgument("title", "conversation title is invalid")
	}

	var source conversation.Conversation
	var err error
	if command.ProjectID != "" {
		if s.projectAccess == nil {
			return ConversationForkRecord{}, false, domain.NewError(domain.CodeUnsupported, "project conversation access is unavailable")
		}
		if _, err := s.projectAccess.RequireAccess(ctx, principal, command.ProjectID, project.RoleMember); err != nil {
			return ConversationForkRecord{}, false, err
		}
		source, err = s.store.GetProjectConversation(ctx, principal.UserID, command.ProjectID, command.ConversationID)
	} else {
		source, err = s.store.GetConversation(ctx, command.ConversationID, principal.UserID)
	}
	if err != nil {
		return ConversationForkRecord{}, false, err
	}
	if source.ProjectID != command.ProjectID {
		return ConversationForkRecord{}, false, domain.NewError(domain.CodeNotFound, "conversation not found")
	}
	store, ok := s.store.(ConversationForkStore)
	if !ok {
		return ConversationForkRecord{}, false, domain.NewError(domain.CodeUnsupported, "conversation forks are unavailable")
	}
	anchorSequence, err := store.GetConversationForkAnchorSequence(ctx, principal.UserID, command.ProjectID,
		command.ConversationID, command.AnchorMessageID)
	if err != nil {
		return ConversationForkRecord{}, false, err
	}
	messages, truncated, err := s.conversationForkHistory(ctx, principal.UserID, command.ProjectID, command.ConversationID,
		command.AnchorMessageID, command.AnchorVariantGroupID, command.AnchorVariantVersion, anchorSequence)
	if err != nil {
		return ConversationForkRecord{}, false, err
	}
	branchID, err := domain.NewConversationID()
	if err != nil {
		return ConversationForkRecord{}, false, err
	}
	branch := conversation.Conversation{ID: branchID, OwnerID: principal.UserID, ProjectID: command.ProjectID,
		ModelID: source.ModelID, Title: command.Title}
	request, err := idempotencyRecord(principal.UserID, "conversation.fork", command.IdempotencyKey, struct {
		ProjectID            string `json:"project_id,omitempty"`
		ConversationID       string `json:"conversation_id"`
		AnchorMessageID      string `json:"anchor_message_id"`
		AnchorVariantGroupID string `json:"anchor_variant_group_id"`
		AnchorVariantVersion int64  `json:"anchor_variant_version"`
		Title                string `json:"title"`
	}{command.ProjectID, command.ConversationID, command.AnchorMessageID, command.AnchorVariantGroupID,
		command.AnchorVariantVersion, command.Title}, branchID, "")
	if err != nil {
		return ConversationForkRecord{}, false, err
	}
	return store.CreateConversationFork(ctx, CreateConversationForkStoreCommand{
		Branch: branch, Source: source, AnchorMessageID: command.AnchorMessageID,
		AnchorVariantGroupID: command.AnchorVariantGroupID, AnchorVariantVersion: command.AnchorVariantVersion,
		AnchorSequence: anchorSequence, Messages: messages, ContextTruncated: truncated,
		Idempotency: request, ServiceInstanceID: command.ServiceInstanceID,
	})
}

func (s *TaskService) conversationForkHistory(ctx context.Context, actorID, projectID, conversationID,
	anchorMessageID, anchorVariantGroupID string, anchorVariantVersion, anchorSequence int64) ([]ConversationForkMessage, bool, error) {
	sequenceCursor := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(anchorSequence+1, 10)))
	collected := make([]conversation.Message, 0, conversationForkHistoryLimit)
	truncated := false
	for len(collected) < conversationForkHistoryLimit {
		pageRequest := PageRequest{Limit: maxPageSize, Cursor: sequenceCursor}
		if len(collected) > 0 {
			pageRequest.Cursor = sequenceCursorForMessagePage(collected[len(collected)-1].Sequence)
		}
		var page MessagePage
		var err error
		if projectID == "" {
			page, err = s.store.ListMessages(ctx, actorID, conversationID, pageRequest)
		} else {
			page, err = s.store.ListProjectConversationMessages(ctx, actorID, projectID, conversationID, pageRequest)
		}
		if err != nil {
			return nil, false, err
		}
		if len(page.Items) == 0 {
			break
		}
		for index, message := range page.Items {
			if message.Sequence > anchorSequence {
				continue
			}
			collected = append(collected, message)
			if len(collected) == conversationForkHistoryLimit {
				truncated = page.NextCursor != "" || index < len(page.Items)-1
				break
			}
		}
		if len(collected) == conversationForkHistoryLimit || page.NextCursor == "" {
			break
		}
		sequenceCursor = page.NextCursor
	}
	if len(collected) == 0 || collected[0].ID != anchorMessageID || collected[0].VariantGroupID != anchorVariantGroupID ||
		collected[0].VariantVersion != anchorVariantVersion || collected[0].Sequence != anchorSequence {
		return nil, false, domain.NewError(domain.CodeConflict, "selected conversation message version is no longer available")
	}

	selected := make([]ConversationForkMessage, 0, len(collected))
	usedBytes := 0
	for index := 0; index < len(collected); index++ {
		message := collected[index]
		anchor := message.ID == anchorMessageID
		if !forkMessageCanBeCopied(message) {
			truncated = true
			if anchor {
				return nil, false, domain.NewError(domain.CodeConflict, "selected conversation message is still being processed or has unsupported context")
			}
			continue
		}
		if !anchor && usedBytes+len(message.Content) > conversationForkContextBytes {
			truncated = true
			continue
		}
		if anchor && usedBytes+len(message.Content) > conversationForkContextBytes {
			truncated = true
		}
		usedBytes += len(message.Content)
		snapshot := ConversationForkMessage{
			SourceMessageID: message.ID, SourceSequence: message.Sequence, ActorID: message.ActorID,
			Role: message.Role, Content: message.Content, TaskID: message.TaskID, RelatedTaskID: message.RelatedTaskID,
			DuplicateOfMessageID: message.DuplicateOfMessageID,
			MessageKind:          message.MessageKind, SourceKind: message.SourceKind, DeliveryStatus: message.DeliveryStatus,
			RoutingStatus: message.RoutingStatus, OutputStatus: message.OutputStatus, OutputTaskRevision: message.OutputTaskRevision,
			VariantGroupID: message.VariantGroupID, VariantVersion: message.VariantVersion,
			HasAttachments: len(message.AttachmentIDs) != 0, HasToolActivity: message.ToolActivity != nil,
		}
		selected = append(selected, snapshot)
	}
	sort.Slice(selected, func(left, right int) bool {
		return selected[left].SourceSequence < selected[right].SourceSequence
	})
	if len(selected) == 0 || selected[len(selected)-1].SourceMessageID != anchorMessageID {
		return nil, false, domain.NewError(domain.CodeConflict, "selected conversation message version is no longer available")
	}
	return selected, truncated, nil
}

func forkMessageCanBeCopied(message conversation.Message) bool {
	if (message.Role != conversation.RoleUser && message.Role != conversation.RoleAssistant) || message.MessageKind != "" ||
		message.SourceKind == "task_result_review" || message.SourceKind == "conversation_variant_input" ||
		message.DeliveryStatus != conversation.DeliveryApplied || message.OutputStatus == conversation.OutputStreaming ||
		message.OutputStatus == conversation.OutputInterrupted || message.RoutingStatus == conversation.RoutingPending ||
		message.RoutingStatus == conversation.RoutingProcessing || message.RoutingStatus == conversation.RoutingCancelRequested ||
		message.ToolActivity != nil || message.DuplicateOfMessageID != "" || len(message.AttachmentIDs) != 0 ||
		!utf8.ValidString(message.Content) || strings.ContainsRune(message.Content, '\x00') {
		return false
	}
	return true
}

func sequenceCursorForMessagePage(before int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(before, 10)))
}
