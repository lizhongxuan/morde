package app

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type projectPDFPageTestStore struct {
	*cloudDSHTaskAttachmentStore
	attachments []ProjectConversationAttachmentMetadata
	contents    map[string][]byte
	opened      []string
	revoked     bool
}

func (s *projectPDFPageTestStore) ListProjectTaskAttachments(_ context.Context, current task.Task) ([]ProjectConversationAttachmentMetadata, error) {
	if s.revoked || current.ID != s.details.Task.ID || current.InitiatorID != s.details.Task.InitiatorID {
		return nil, domain.NewError(domain.CodeForbidden, "project membership was revoked")
	}
	return s.attachments, nil
}

func (s *projectPDFPageTestStore) OpenProjectTaskAttachment(_ context.Context, current task.Task, id string) (io.ReadCloser, ProjectConversationAttachmentMetadata, error) {
	if !s.revoked && current.ID == s.details.Task.ID {
		for _, meta := range s.attachments {
			if meta.AttachmentID == id {
				s.opened = append(s.opened, id)
				return io.NopCloser(bytes.NewReader(s.contents[id])), meta, nil
			}
		}
	}
	return nil, ProjectConversationAttachmentMetadata{}, domain.NewError(domain.CodeForbidden, "PDF page is not authorized")
}

func TestCloudDSHTaskAttachmentReadsOnlyRequestedProjectPDFPage(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC()
	revision := int64(0)
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u7654321", ConversationID: "c1234567", ProjectID: "j1234567",
		ExecutionLocation: "server", Status: task.StatusRunning, AgentSessionID: "session-1", CurrentRevision: &revision,
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: "t1234567", Version: 1, ExpiresAt: &expires},
		ConversationContext: &task.ConversationContext{OwnerID: "u1234567", InitiatorID: "u7654321",
			ConversationID: "c1234567", ProjectID: "j1234567", Scope: "project"},
		Budget: task.Budget{ToolCalls: 10}, Lease: task.Lease{Owner: "worker-1", Version: 1, ExpiresAt: &expires}}
	const original = "pca_0123456789abcdef0123456789abcdef"
	const other = "pca_1123456789abcdef0123456789abcdef"
	const matching = "pca_2123456789abcdef0123456789abcdef"
	const wrongParent = "pca_3123456789abcdef0123456789abcdef"
	const wrongPage = "pca_4123456789abcdef0123456789abcdef"
	var matchingJPEG, unrelatedJPEG bytes.Buffer
	if err := jpeg.Encode(&matchingJPEG, image.NewRGBA(image.Rect(0, 0, 2, 1)), nil); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&unrelatedJPEG, image.NewRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	content := []byte("synthetic PDF original")
	pdf := func(id string) ProjectConversationAttachmentMetadata {
		return ProjectConversationAttachmentMetadata{AttachmentID: id, Name: "input.pdf", MediaType: "application/pdf",
			DerivativeMode: "pdf", SizeBytes: int64(len(content)), SHA256: strings.Repeat("a", 64)}
	}
	preview := func(id, parent string, page, size int) ProjectConversationAttachmentMetadata {
		return ProjectConversationAttachmentMetadata{AttachmentID: id, Name: "preview.jpg", MediaType: "image/jpeg",
			ParentAttachmentID: parent, DerivativeKind: "page_preview", DerivativePage: page,
			SizeBytes: int64(size), SHA256: strings.Repeat("b", 64)}
	}
	store := &projectPDFPageTestStore{
		cloudDSHTaskAttachmentStore: &cloudDSHTaskAttachmentStore{details: TaskDetails{Task: current}},
		attachments: []ProjectConversationAttachmentMetadata{pdf(original), pdf(other),
			preview(wrongParent, other, 7, unrelatedJPEG.Len()), preview(wrongPage, original, 8, unrelatedJPEG.Len()),
			preview(matching, original, 7, matchingJPEG.Len())},
		contents: map[string][]byte{original: content, other: content, matching: matchingJPEG.Bytes(),
			wrongParent: unrelatedJPEG.Bytes(), wrongPage: unrelatedJPEG.Bytes()},
	}
	broker := &CloudDSHToolBroker{store: store}
	run := func(id string, page int) (AgentToolResult, error) {
		return broker.executeTaskAttachmentRead(context.Background(), current, ModelToolCall{
			CallID: "page-read", Name: cloudDSHTaskAttachmentReadToolName,
			Arguments: fmt.Sprintf(`{"attachment_id":%q,"page":%d}`, id, page),
		}, false, nil)
	}
	result, err := run(original, 7)
	if err != nil || result.Status != AgentToolSucceeded || len(result.Images) != 1 ||
		!bytes.Equal(result.Images[0].Data, matchingJPEG.Bytes()) || !strings.Contains(result.Output, "PDF page 7 preview") ||
		len(store.opened) != 1 || store.opened[0] != matching {
		t.Fatalf("exact project preview = %#v, open=%v, error=%v", result, store.opened, err)
	}

	result, err = run(original, 6)
	if err != nil || result.Status != AgentToolFailed || len(result.Images) != 0 || strings.Contains(result.Output, string(content)) ||
		len(store.opened) != 2 || store.opened[1] != original {
		t.Fatalf("missing project preview = %#v, open=%v, error=%v", result, store.opened, err)
	}
	result, err = run(matching, 8)
	if err != nil || result.Status != AgentToolFailed || len(result.Images) != 0 {
		t.Fatalf("mislabelled project preview = %#v, error=%v", result, err)
	}
	store.revoked = true
	_, err = run(original, 7)
	if domain.CodeOf(err) != domain.CodeForbidden || len(store.opened) != 3 {
		t.Fatalf("revoked project preview = open=%v, error=%v", store.opened, err)
	}
}

func TestCloudDSHTaskAttachmentRejectsMalformedPDFPageEvidence(t *testing.T) {
	const body = `{"source_sha256":"%s","total_pages":8,"pages":[%s]}`
	const digest = "a0123456789abcdefa0123456789abcdefa0123456789abcdefa0123456789abcdef"
	page := 7
	for _, record := range []string{
		`{"page":7,"source":"text","complete":true,"text":" "}`,
		`{"page":7,"source":"translation","complete":true,"text":"page contents"}`,
		`{"page":7,"source":"text","text":"page contents"}`,
		`{"page":7,"source":"text","complete":true,"text":"page contents","extra":true}`,
		`{"page":7,"page":8,"source":"text","complete":true,"text":"page contents"}`,
		`{"page":7,"source":"text","complete":true,"text":"page contents"},{"page":7,"source":"text","complete":true,"text":"duplicate"}`,
	} {
		handled, status, result := readCloudDSHPDFPagesArtifact([]byte(cloudDSHPDFPagesArtifactHeader+fmt.Sprintf(body, digest, record)), "fictional.pdf.txt", &page)
		if !handled || status != AgentToolFailed || !strings.Contains(result, "malformed") || strings.Contains(result, "page contents") {
			t.Fatalf("invalid derivative record produced evidence: %v %s %q", handled, status, result)
		}
	}
}
