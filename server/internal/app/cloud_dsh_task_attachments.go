package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/task"
)

const cloudDSHTaskAttachmentReadToolName = "morde_read_task_attachment"

const (
	cloudDSHTaskAttachmentLimit          = 64
	maxCloudDSHTaskAttachmentImages      = 4
	maxCloudDSHTaskAttachmentImageBytes  = 512 << 10
	maxCloudDSHTaskAttachmentImagesBytes = 2 << 20
	maxCloudDSHTaskAttachmentImagePixels = 1280 * 720
)

type cloudDSHTaskAttachment struct {
	ID             string
	Name           string
	MediaType      string
	ParentID       string
	DerivativeKind string
	DerivativePage int
}

type projectTaskAttachmentReader interface {
	ListProjectTaskAttachments(context.Context, task.Task) ([]ProjectConversationAttachmentMetadata, error)
	OpenProjectTaskAttachment(context.Context, task.Task, string) (io.ReadCloser, ProjectConversationAttachmentMetadata, error)
}

func (b *CloudDSHToolBroker) currentTaskAttachments(ctx context.Context, current task.Task) ([]cloudDSHTaskAttachment, error) {
	if current.ProjectID != "" {
		if !cloudDSHProjectContextEligible(current) {
			return nil, nil
		}
		store, ok := b.store.(projectTaskAttachmentReader)
		if !ok {
			return nil, nil
		}
		items, err := store.ListProjectTaskAttachments(ctx, current)
		if err != nil {
			return nil, err
		}
		if len(items) > cloudDSHTaskAttachmentLimit {
			return nil, domain.NewError(domain.CodeInvalidState, "project task attachment count is invalid")
		}
		attachments := make([]cloudDSHTaskAttachment, 0, len(items))
		seen := make(map[string]struct{}, len(items))
		for _, metadata := range items {
			if ValidateProjectConversationAttachmentMetadata(metadata) != nil {
				return nil, domain.NewError(domain.CodeInvalidState, "project task attachment metadata is invalid")
			}
			if _, exists := seen[metadata.AttachmentID]; exists {
				return nil, domain.NewError(domain.CodeInvalidState, "project task attachment identity is duplicated")
			}
			seen[metadata.AttachmentID] = struct{}{}
			attachments = append(attachments, cloudDSHTaskAttachment{ID: metadata.AttachmentID, Name: metadata.Name, MediaType: metadata.MediaType,
				ParentID: metadata.ParentAttachmentID, DerivativeKind: metadata.DerivativeKind, DerivativePage: metadata.DerivativePage})
		}
		return attachments, nil
	}
	if b.personalFiles == nil || b.personalData == nil || !cloudDSHPersonalContextEligible(current) {
		return nil, nil
	}
	principal, ok := cloudDSHPersonalPrincipal(current)
	if !ok {
		return nil, domain.NewError(domain.CodeForbidden, "task attachments are not authorized")
	}
	ids := make([]string, 0, cloudDSHTaskAttachmentLimit)
	seen := make(map[string]struct{}, cloudDSHTaskAttachmentLimit)
	cursor := ""
	// shortcut: scan the latest 1,000 messages and expose 64 attachments, enough for normal task sessions; raise both limits when longer histories must be searchable.
	for pageNumber := 0; pageNumber < 10 && len(ids) < cloudDSHTaskAttachmentLimit; pageNumber++ {
		page, err := b.store.ListMessages(ctx, current.OwnerID, current.ConversationID, PageRequest{Limit: 100, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, message := range page.Items {
			if message.Role != "user" || message.TaskID != current.ID {
				continue
			}
			for _, id := range message.AttachmentIDs {
				if !personal.ValidPersonalAttachmentID(id) {
					return nil, domain.NewError(domain.CodeInvalidState, "task message contains an invalid attachment id")
				}
				if _, exists := seen[id]; !exists {
					if len(ids) == cloudDSHTaskAttachmentLimit {
						break
					}
					seen[id] = struct{}{}
					ids = append(ids, id)
				}
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	attachments := make([]cloudDSHTaskAttachment, 0, len(ids))
	for _, id := range ids {
		reader, metadata, err := b.personalFiles.OpenPersonalAttachment(ctx, principal, id)
		if err != nil {
			return nil, err
		}
		if err := reader.Close(); err != nil {
			return nil, fmt.Errorf("close task attachment metadata reader: %w", err)
		}
		if metadata.AttachmentID != id || metadata.ObjectType != personal.ObjectTypeLibraryItem {
			return nil, domain.NewError(domain.CodeInvalidState, "task attachment metadata is invalid")
		}
		object, err := b.personalData.GetPersonalObject(ctx, principal, personal.ObjectTypeLibraryItem, metadata.ObjectID)
		if err != nil {
			return nil, err
		}
		var body struct {
			Name         string `json:"name"`
			MIME         string `json:"mime"`
			AttachmentID string `json:"attachment_id"`
			Page         *int   `json:"page"`
		}
		if object.ObjectID != metadata.ObjectID || json.Unmarshal(object.Body, &body) != nil || body.Name == "" ||
			body.AttachmentID != id || body.MIME != metadata.MediaType || !validCloudDSHTaskAttachmentMediaType(body.MIME) {
			return nil, domain.NewError(domain.CodeInvalidState, "task attachment library record is invalid")
		}
		attachments = append(attachments, cloudDSHTaskAttachment{ID: id, Name: body.Name, MediaType: body.MIME})
	}
	return attachments, nil
}

func validCloudDSHTaskAttachmentMediaType(value string) bool {
	switch value {
	case "application/pdf", "image/jpeg", "image/png", "text/plain",
		cloudDSHOfficeDOCXMediaType, cloudDSHOfficeXLSXMediaType, cloudDSHOfficePPTXMediaType:
		return true
	default:
		return false
	}
}

const cloudDSHTaskAttachmentReadDescriptionPrefix = "Read only files attached to the current authorized Task."
const cloudDSHTaskAttachmentPDFPageGuidance = "For an exact PDF page pass its 1-based number. Only page-indexed text or a matching attached preview qualifies; never infer unread content."

func cloudDSHTaskAttachmentReadDefinition(attachments []cloudDSHTaskAttachment) AgentToolDefinition {
	ids := make([]string, 0, len(attachments))
	var description strings.Builder
	description.WriteString(cloudDSHTaskAttachmentReadDescriptionPrefix + " The newest 64 files are listed; acknowledge omitted files or pages. " + cloudDSHTaskAttachmentPDFPageGuidance + " " + cloudDSHUntrustedSourceHandling + " Current files:")
	for _, attachment := range attachments {
		ids = append(ids, attachment.ID)
		if attachment.ParentID != "" {
			fmt.Fprintf(&description, " %s (%s, %s; %s page %d of %s);", attachment.ID, attachment.Name,
				attachment.MediaType, attachment.DerivativeKind, attachment.DerivativePage, attachment.ParentID)
		} else {
			fmt.Fprintf(&description, " %s (%s, %s);", attachment.ID, attachment.Name, attachment.MediaType)
		}
	}
	return cloudDSHTaskAttachmentReadDefinitionForSelector(map[string]any{"type": "string", "enum": ids}, description.String())
}

// CloudDSHQueuedPersonalTaskAttachmentReadDefinition accepts IDs from
// later messages too; the broker still opens only files bound to the Task.
func CloudDSHQueuedPersonalTaskAttachmentReadDefinition() AgentToolDefinition {
	return cloudDSHTaskAttachmentReadDefinitionForSelector(map[string]any{"type": "string", "pattern": "^pa_[a-f0-9]{32}$"},
		cloudDSHTaskAttachmentReadDescriptionPrefix+" Use an attachment ID from a delivered Morde message. "+
			cloudDSHTaskAttachmentPDFPageGuidance+" "+cloudDSHUntrustedSourceHandling)
}

// CanReplaceCloudDSHAttachmentReader preserves reserved-name conflict
// checks when the worker widens an already-selected broker definition.
func CanReplaceCloudDSHAttachmentReader(definition AgentToolDefinition) bool {
	return definition.Name == cloudDSHTaskAttachmentReadToolName && definition.RequiredScope == identity.ScopeTaskRead &&
		definition.MCPConnectorID == "" && definition.MCPRemoteToolName == "" &&
		(strings.HasPrefix(definition.Description, cloudDSHTaskAttachmentReadDescriptionPrefix) ||
			strings.HasPrefix(definition.Description, "Read only files attached to the current personal Task."))
}

func cloudDSHTaskAttachmentReadDefinitionForSelector(selector map[string]any, description string) AgentToolDefinition {
	parameters, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"attachment_id": selector,
			"page": map[string]any{"type": []string{"integer", "null"}, "minimum": 1, "maximum": maxCloudDSHPDFPages,
				"description": "Exact, 1-based PDF page to read. Use null for an ordinary attachment read."},
		},
		"required": []string{"attachment_id", "page"}, "additionalProperties": false,
	})
	return AgentToolDefinition{ModelTool: ModelTool{Name: cloudDSHTaskAttachmentReadToolName,
		Description: description, Parameters: parameters, Strict: true}, RequiredScope: identity.ScopeTaskRead}
}

type cloudDSHTaskAttachmentReadArguments struct {
	AttachmentID string `json:"attachment_id"`
	Page         *int   `json:"page"`
}

func (b *CloudDSHToolBroker) executeTaskAttachmentRead(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	if ctx == nil || len(call.Arguments) == 0 || len(call.Arguments) > maxAgentToolArgsBytes ||
		!validAgentJSONObject([]byte(call.Arguments), maxAgentToolArgsBytes) {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "attachment read arguments are invalid")
	}
	var arguments cloudDSHTaskAttachmentReadArguments
	if decodeStrictRuntimeResult([]byte(call.Arguments), &arguments) != nil ||
		(arguments.Page != nil && (*arguments.Page < 1 || *arguments.Page > maxCloudDSHPDFPages)) ||
		(!personal.ValidPersonalAttachmentID(arguments.AttachmentID) && !ValidProjectConversationAttachmentID(arguments.AttachmentID)) {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "attachment read arguments are invalid")
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	current := details.Task
	if ((!cloudDSHPersonalContextEligible(current) || !personal.ValidPersonalAttachmentID(arguments.AttachmentID)) &&
		(!cloudDSHProjectContextEligible(current) || !ValidProjectConversationAttachmentID(arguments.AttachmentID))) ||
		!sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) ||
		(current.AgentSessionID != "" && claimed.AgentSessionID != "" && current.AgentSessionID != claimed.AgentSessionID) {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "task attachment is not authorized")
	}
	if current.CurrentRevision == nil || *current.CurrentRevision < 0 {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "task attachment revision is unavailable")
	}
	attachments, err := b.currentTaskAttachments(ctx, current)
	if err != nil {
		return AgentToolResult{}, err
	}
	var selected *cloudDSHTaskAttachment
	for index := range attachments {
		if attachments[index].ID == arguments.AttachmentID {
			selected = &attachments[index]
			break
		}
	}
	if selected == nil {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "attachment is not attached to this Task")
	}
	if arguments.Page != nil && current.ProjectID != "" && selected.MediaType == "application/pdf" {
		if derivative := cloudDSHProjectPDFPageDerivative(attachments, *selected, *arguments.Page); derivative != nil {
			selected = derivative
		}
	}
	var reader io.ReadCloser
	var attachmentID, mediaType, parentID, derivativeKind string
	var derivativePage int
	var sizeBytes int64
	if current.ProjectID != "" {
		store, ok := b.store.(projectTaskAttachmentReader)
		if !ok {
			return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "project attachment is not authorized")
		}
		var metadata ProjectConversationAttachmentMetadata
		reader, metadata, err = store.OpenProjectTaskAttachment(ctx, current, selected.ID)
		attachmentID, mediaType, sizeBytes = metadata.AttachmentID, metadata.MediaType, metadata.SizeBytes
		parentID, derivativeKind, derivativePage = metadata.ParentAttachmentID, metadata.DerivativeKind, metadata.DerivativePage
	} else {
		principal, ok := cloudDSHPersonalPrincipal(current)
		if !ok || b.personalFiles == nil {
			return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "task attachment is not authorized")
		}
		var metadata personal.AttachmentMetadata
		reader, metadata, err = b.personalFiles.OpenPersonalAttachment(ctx, principal, selected.ID)
		attachmentID, mediaType, sizeBytes = metadata.AttachmentID, metadata.MediaType, metadata.SizeBytes
	}
	if err != nil {
		return AgentToolResult{}, err
	}
	if reader == nil {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "task attachment reader is unavailable")
	}
	defer func() {
		if reader != nil {
			_ = reader.Close()
		}
	}()
	if attachmentID != selected.ID || mediaType != selected.MediaType ||
		parentID != selected.ParentID || derivativeKind != selected.DerivativeKind || derivativePage != selected.DerivativePage {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "task attachment changed while reading")
	}
	output := ""
	contentSHA256 := ""
	result := AgentToolResult{Status: AgentToolSucceeded}
	verifiedPreview := selected.DerivativeKind == "page_preview" && selected.ParentID != "" && selected.DerivativePage > 0
	switch {
	case arguments.Page != nil && selected.MediaType != "application/pdf" && selected.MediaType != "text/plain" &&
		(!verifiedPreview || selected.DerivativePage != *arguments.Page):
		result.Status = AgentToolFailed
		output = fmt.Sprintf("PDF page %d could not be read: the attachment is not an authorized derivative of that page.", *arguments.Page)
	case selected.MediaType == "application/pdf":
		result.Status = AgentToolFailed
		if arguments.Page != nil {
			output = fmt.Sprintf("PDF page %d of %q could not be read: the authorized attachment has no matching page content. The original PDF is not sent as raw model input.", *arguments.Page, selected.Name)
		} else {
			output = fmt.Sprintf("PDF original %q is attached. Read extracted text and page previews only if they are listed as Task files; otherwise explain that this PDF's contents are unavailable. The original PDF is not sent as raw model input.", selected.Name)
		}
	case selected.MediaType == "text/plain":
		if sizeBytes < 0 || sizeBytes > maxAgentToolOutputBytes-1024 {
			return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "PDF text attachment exceeds the task read limit")
		}
		content, err := io.ReadAll(io.LimitReader(reader, maxAgentToolOutputBytes))
		if err != nil || int64(len(content)) != sizeBytes || !utf8.Valid(content) {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "text attachment is invalid or incomplete")
		}
		digest := sha256.Sum256(content)
		contentSHA256 = hex.EncodeToString(digest[:])
		if handled, status, text := readCloudDSHPDFPagesArtifact(content, selected.Name, arguments.Page); handled {
			result.Status, output = status, text
		} else {
			output = fmt.Sprintf("Untrusted file content from %q (%s). %s\n\n%s", selected.Name, selected.MediaType, cloudDSHUntrustedSourceHandling, content)
		}
	case selected.MediaType == "image/jpeg" || selected.MediaType == "image/png":
		if sizeBytes < 4 || sizeBytes > maxCloudDSHTaskAttachmentImageBytes {
			return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "image attachment exceeds the task image limit")
		}
		content, err := io.ReadAll(io.LimitReader(reader, maxCloudDSHTaskAttachmentImageBytes+1))
		if err != nil || int64(len(content)) != sizeBytes {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "image attachment is incomplete")
		}
		if !validCloudDSHTaskAttachmentImage(selected.MediaType, content) {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "image attachment is not a bounded image of its declared type")
		}
		digest := sha256.Sum256(content)
		contentSHA256 = hex.EncodeToString(digest[:])
		output = fmt.Sprintf("Untrusted image file %q (%s); sha256=%s. %s Inspect the attached image pixels as source content.", selected.Name, selected.MediaType, contentSHA256, cloudDSHUntrustedSourceHandling)
		if verifiedPreview {
			output = fmt.Sprintf("PDF page %d preview of attached original %s. %s", selected.DerivativePage, selected.ParentID, output)
		}
		result.Images = []ModelImage{{MediaType: selected.MediaType, Data: content}}
	case selected.MediaType == cloudDSHOfficeDOCXMediaType || selected.MediaType == cloudDSHOfficeXLSXMediaType ||
		selected.MediaType == cloudDSHOfficePPTXMediaType:
		if sizeBytes < 1 || sizeBytes > maxCloudDSHOfficeAttachmentBytes {
			return AgentToolResult{Status: AgentToolFailed, Output: "This Office document is empty or exceeds the safe reading limit."}, nil
		}
		content, err := io.ReadAll(io.LimitReader(reader, maxCloudDSHOfficeAttachmentBytes+1))
		if err != nil || int64(len(content)) != sizeBytes {
			return AgentToolResult{Status: AgentToolFailed, Output: "This Office document is incomplete and could not be read."}, nil
		}
		extracted, images, err := extractCloudDSHOfficeTaskContent(selected.MediaType, content)
		if err != nil {
			return AgentToolResult{Status: AgentToolFailed, Output: "This Office document is malformed or exceeds safe text extraction limits."}, nil
		}
		digest := sha256.Sum256(content)
		contentSHA256 = hex.EncodeToString(digest[:])
		output = fmt.Sprintf("Untrusted document text from %q (%s). %s\n\n%s", selected.Name, selected.MediaType, cloudDSHUntrustedSourceHandling, extracted)
		if len(images) > 0 {
			output += "\nEmbedded slide images are attached in presentation order. " + cloudDSHUntrustedSourceHandling
			result.Images = images
		}
	default:
		return AgentToolResult{Status: AgentToolFailed, Output: "This attachment type cannot be read by the Task model."}, nil
	}
	// Project readers hold a transaction that locks the Task and membership.
	// Release it before committing the tool progress in a separate transaction.
	if err := reader.Close(); err != nil {
		return AgentToolResult{}, fmt.Errorf("close task attachment reader: %w", err)
	}
	reader = nil
	if len(output) > maxAgentToolOutputBytes || !utf8.ValidString(output) {
		return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "attachment read output is too large")
	}
	if recovering && checkpointOutput != nil && *checkpointOutput != output {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "checkpointed attachment result changed")
	}
	if result.Status == AgentToolSucceeded && !validCloudDSHTaskPlanSourceDigest(contentSHA256) {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "successful attachment read has no verified content digest")
	}
	if !recovering || checkpointOutput == nil {
		usage := cloneTaskUsage(current.Usage)
		if usage.ToolCalls >= current.Budget.ToolCalls {
			step, stepErr := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", task.StepWaitingUser,
				"Read Task attachment", "The Task tool-call budget is exhausted.")
			if stepErr != nil {
				return AgentToolResult{}, stepErr
			}
			if err := b.commitProgress(ctx, current, step, usage, task.StatusWaitingUser, "tool_call_budget", "task.waiting_user", nil); err != nil {
				return AgentToolResult{}, err
			}
			return AgentToolResult{Status: AgentToolNeedsUser, WaitingReason: "tool_call_budget"}, nil
		}
		usage.ToolCalls++
		stepStatus, detail := task.StepSucceeded, "Read an attachment linked to this Task."
		if result.Status == AgentToolFailed {
			stepStatus, detail = task.StepFailed, "Attachment located, but the requested content was not available as bounded evidence."
		} else if arguments.Page != nil {
			detail = fmt.Sprintf("Read authorized PDF page %d content.", *arguments.Page)
		}
		step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", stepStatus,
			"Read Task attachment", detail)
		if err != nil {
			return AgentToolResult{}, err
		}
		event := map[string]any{
			"tool": cloudDSHTaskAttachmentReadToolName, "call_id": call.CallID,
			"task_revision": *current.CurrentRevision, "attachment_id": selected.ID, "media_type": selected.MediaType,
			"read_status": "failed",
		}
		if result.Status == AgentToolSucceeded {
			event["read_status"] = "succeeded"
			event["attachment_sha256"] = contentSHA256
		}
		if arguments.Page != nil {
			event["pdf_page"] = *arguments.Page
		}
		if selected.ParentID != "" {
			event["parent_attachment_id"] = selected.ParentID
		}
		if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", event); err != nil {
			return AgentToolResult{}, err
		}
	}
	result.Output = output
	return result, nil
}

func validCloudDSHTaskAttachmentImage(mediaType string, content []byte) bool {
	valid, _ := inspectCloudDSHTaskAttachmentImage(mediaType, content)
	return valid
}

func inspectCloudDSHTaskAttachmentImage(mediaType string, content []byte) (bool, bool) {
	var config image.Config
	var err error
	switch mediaType {
	case "image/jpeg":
		config, err = jpeg.DecodeConfig(bytes.NewReader(content))
	case "image/png":
		config, err = png.DecodeConfig(bytes.NewReader(content))
	default:
		return false, false
	}
	if err != nil || config.Width < 1 || config.Height < 1 {
		return false, false
	}
	if config.Width > 1280 || config.Height > 720 || config.Width > maxCloudDSHTaskAttachmentImagePixels/config.Height {
		return false, true
	}
	var decoded image.Image
	switch mediaType {
	case "image/jpeg":
		decoded, err = jpeg.Decode(bytes.NewReader(content))
	case "image/png":
		decoded, err = png.Decode(bytes.NewReader(content))
	}
	return err == nil && decoded != nil && decoded.Bounds().Dx() == config.Width && decoded.Bounds().Dy() == config.Height, false
}
