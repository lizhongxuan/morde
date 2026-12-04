package postgres

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/task"
	"morde/server/internal/worker"
)

type failFirstInitialCheckpoint struct {
	worker.CloudDSHCheckpoints
	mu     sync.Mutex
	failed bool
}

func (c *failFirstInitialCheckpoint) Save(ctx context.Context, value app.AgentCheckpointCommand) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.failed {
		c.failed = true
		return false, errors.New("synthetic local checkpoint failure")
	}
	return c.CloudDSHCheckpoints.Save(ctx, value)
}

type initialAttachmentModel struct {
	mu     sync.Mutex
	calls  []app.ModelCall
	pdfIDs []string
}

func (m *initialAttachmentModel) Complete(_ context.Context, value app.ModelCall) (app.ModelResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, value)
	usage := app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}
	if len(m.pdfIDs) == 2 {
		switch len(m.calls) {
		case 1, 2:
			n := len(m.calls)
			page := 2 * n
			args, err := json.Marshal(map[string]any{"attachment_id": m.pdfIDs[n-1], "page": page})
			if err != nil {
				return app.ModelResponse{}, err
			}
			if n == 2 && (!bytes.Contains(value.RawRequest, []byte("[PDF page 2 of 2;")) ||
				!bytes.Contains(value.RawRequest, []byte("Aurora launch date: Dec 3"))) {
				return app.ModelResponse{}, errors.New("DSH did not receive page 2 from the first attachment")
			}
			return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: fmt.Sprintf("pdf_eval_%d", n),
				Name: "morde_read_task_attachment", Arguments: string(args)}}, StopReason: "tool_calls", Usage: usage}, nil
		case 3:
			if !bytes.Contains(value.RawRequest, []byte("[PDF page 4 of 4;")) ||
				!bytes.Contains(value.RawRequest, []byte("Aurora launch date: Dec 5")) {
				return app.ModelResponse{}, errors.New("DSH did not receive page 4 from the second attachment")
			}
			return app.ModelResponse{Text: "Aurora: Dec 3 (A page 2) to Dec 5 (B page 4).", StopReason: "stop", Usage: usage}, nil
		default:
			return app.ModelResponse{}, errors.New("unexpected duplicate model call")
		}
	}
	return app.ModelResponse{Text: "Attachment understood.", StopReason: "stop", Usage: usage}, nil
}

func (*initialAttachmentModel) TaskToolCapability(context.Context, task.Task) (bool, error) {
	return true, nil
}

type initialAttachmentReader struct{ store *Store }

// Exercise lease-based retry when the optional recovery reporter is absent,
// while still using the real broker for attachment reads.
type initialAttachmentRetryTools struct{ worker.CloudDSHTools }

func (initialAttachmentReader) Definitions(context.Context, task.Task) ([]app.AgentToolDefinition, error) {
	return []app.AgentToolDefinition{{ModelTool: app.ModelTool{
		Name: "morde_read_task_attachment", Description: "Read only files attached to the current personal Task. Synthetic test reader.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"attachment_id":{"type":"string","pattern":"^(?:pa|pca)_[a-f0-9]{32}$"}},"required":["attachment_id"],"additionalProperties":false}`),
	}, RequiredScope: identity.ScopeTaskRead}}, nil
}

func (initialAttachmentReader) Execute(context.Context, task.Task, app.ModelToolCall) (app.AgentToolResult, error) {
	return app.AgentToolResult{}, errors.New("synthetic reader is not called by this test")
}

func (r initialAttachmentReader) AdmitToolCall(ctx context.Context, _ task.Task, call app.ModelToolCall, recovering bool) (app.AgentToolCallAdmission, error) {
	return r.store.AdmitAgentToolCall(ctx, call, recovering)
}

func (initialAttachmentReader) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return app.AgentToolResult{}, errors.New("synthetic reader has no recovery receipt")
}

func TestConversationRouteInitialAttachmentIsDeliveredOnceAfterStartupRetry(t *testing.T) {
	for _, test := range []struct {
		name, content string
		pdf, terminal bool
	}{
		{"long text and attachment", "Please inspect: " + strings.Repeat("a", 40<<10), false, false},
		{"attachment only", "", false, false},
		{"two PDF attachments with explicit pages", "Compare both attached Aurora reports. Cite A page 2 and B page 4. No web.", true, false},
		{"PDF attachments with terminal startup diagnosis", "Compare both attached Aurora reports. Cite A page 2 and B page 4. No web.", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRouteActionsTestFixture(t)
			ctx := context.Background()
			principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: f.authorization.TokenID}
			data := [][]byte{[]byte("synthetic local attachment")}
			if test.pdf {
				f.authorization.Scopes = []string{string(identity.ScopeTaskRead), string(identity.ScopeTaskSubmit)}
				data = nil
				for _, page := range []int{2, 4} {
					d := sha256.Sum256([]byte(fmt.Sprintf("synthetic PDF %d", page)))
					text := "MORDE_PDF_PAGES_V1\n" + fmt.Sprintf(`{"source_sha256":"%x","total_pages":%d,"pages":[{"page":%d,"source":"text","complete":true,"text":"Aurora launch date: Dec %d"}]}`,
						d, page, page, page+1)
					data = append(data, []byte(text))
				}
			}
			var ids, slots []string
			for i, content := range data {
				itemID := fmt.Sprintf("initial-attachment-item-%d", i)
				if test.pdf {
					mutation := personal.Mutation{OwnerID: f.ownerID, MutationID: fmt.Sprintf("initial-personal-item-%d", i),
						ObjectType: personal.ObjectTypeLibraryItem, ObjectID: itemID,
						Body: []byte(fmt.Sprintf(`{"name":"Aurora-Report-%c.pdf.txt","kind":"artifact"}`, 'A'+i))}
					var err error
					mutation.RequestHash, err = personal.HashMutationContent(mutation)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := f.store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
						t.Fatal(err)
					}
				} else {
					createPersonalLibraryItemForAttachmentTest(t, f.store, principal, itemID)
				}
				upload := newPersonalAttachmentUploadForTest(t, f.ownerID, itemID, 1, content)
				if test.pdf {
					upload.MediaType = "text/plain"
					var err error
					upload.RequestHash, err = personal.HashAttachmentUploadContent(upload)
					if err != nil {
						t.Fatal(err)
					}
				}
				key := fmt.Sprintf("initial-upload-%03d", i)
				created, err := f.store.CreatePersonalAttachmentUpload(ctx, principal, upload, key)
				if err != nil {
					t.Fatal(err)
				}
				reservation, err := f.store.ReservePersonalAttachment(ctx, principal, created.UploadID, int64(len(content)))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.ActivatePersonalAttachmentUpload(ctx, principal, created.UploadID, reservation); err != nil {
					t.Fatal(err)
				}
				digest := sha256.Sum256(content)
				chunk := personal.AttachmentChunk{UploadID: created.UploadID, Sequence: 0, SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(digest[:])}
				if _, err := f.store.PutPersonalAttachmentChunk(ctx, principal, chunk, bytes.NewReader(content)); err != nil {
					t.Fatal(err)
				}
				attachment, err := f.store.CommitPersonalAttachment(ctx, principal, created.UploadID, fmt.Sprintf("initial-commit-%03d", i))
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, attachment.AttachmentID)
				slots = append(slots, fmt.Sprintf("initial-attachment-%03d", i))
			}
			if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
				return insertMessage(ctx, tx, conversation.Message{ID: mustID(t, domain.NewMessageID), ConversationID: f.conversation.ID,
					OwnerID: f.ownerID, ActorID: f.ownerID, Role: conversation.RoleAssistant, SourceKind: "history_import", Content: "The earlier report is for the board."})
			}); err != nil {
				t.Fatal(err)
			}
			hash := sha256.Sum256([]byte("initial-message-001"))
			message, _, err := f.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
				Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
					ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: test.content},
				ServiceInstanceID: f.instanceID, ClientID: "initial-message-001", RequestHash: hash[:], Authorization: f.authorization,
				Input: app.ConversationRoutingInput{ModelID: "p1234567", Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000},
					ClientAttachmentIDs: slots},
			})
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range ids {
				if err := f.store.AssociateConversationMessageAttachment(ctx, principal, f.conversation.ID, message.ID,
					slots[i], id, f.instanceID); err != nil {
					t.Fatal(err)
				}
				if i+1 < len(ids) {
					if _, found, err := f.store.ClaimConversationRoute(ctx, "initial-route-worker", time.Minute); err != nil || found {
						t.Fatalf("routing began before all attachment slots were committed: found=%t err=%v", found, err)
					}
				}
			}
			claim, found, err := f.store.ClaimConversationRoute(ctx, "initial-route-worker", time.Minute)
			if err != nil || !found || claim.Message.ID != message.ID {
				t.Fatalf("route claim: found=%t err=%v", found, err)
			}
			snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
			if err != nil {
				t.Fatal(err)
			}
			snapshot.Context.ModelID = "p1234567"
			decision := app.ConversationRouteDecision{Action: app.ConversationRouteNew}
			if test.pdf {
				request, err := app.ConversationRouteModelRequest(snapshot.Context)
				if err != nil || len(request.Input) != 1 || !strings.Contains(request.Input[0].Text, `"current_message_attachment_count":2`) {
					t.Fatalf("routed request did not declare both attachments: %v", err)
				}
				if got := app.ParseConversationRouteDecisionForContext(`{"action":"reply","reply":"No files are available."}`, snapshot.Context); !got.InvalidOutput {
					t.Fatal("classifier must not finalize attached requests as plain text")
				}
				decision = app.ParseConversationRouteDecisionForContext(`{"action":"new","file_delivery_intent":"none"}`, snapshot.Context)
				if decision.Action != app.ConversationRouteNew || decision.InvalidOutput {
					t.Fatalf("attached-file route = %+v", decision)
				}
			}
			if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
				t.Fatal(err)
			}
			var taskID, delivery string
			if err := f.store.pool.QueryRow(ctx, `SELECT task_id,delivery_status FROM conversation_messages WHERE id=$1`, message.ID).Scan(&taskID, &delivery); err != nil || delivery != "pending" {
				t.Fatalf("initial message should remain pending: delivery=%q err=%v", delivery, err)
			}

			node, err := exec.LookPath("node")
			if err != nil {
				t.Skip("local Node is unavailable")
			}
			node, err = filepath.Abs(node)
			if err != nil {
				t.Fatal(err)
			}
			script, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "runtime", "morde-cloud-runtime", "bin-account.mjs"))
			if err != nil {
				t.Fatal(err)
			}
			publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			stopAuth, err := app.NewAgentStopAuthenticator("initial-test-supervisor", bytes.Repeat([]byte{9}, 32))
			if err != nil {
				t.Fatal(err)
			}
			agentAuth, err := app.NewAgentGuardianStopAuthenticator("initial-test-supervisor", publicKey)
			if err != nil {
				t.Fatal(err)
			}
			taskAuth, err := app.NewAccountAgentTaskGuardianStopAuthenticator(publicKey)
			if err != nil {
				t.Fatal(err)
			}
			instances, err := app.NewAgentInstanceServiceWithGuardianStops(f.store, stopAuth, agentAuth, taskAuth)
			if err != nil {
				t.Fatal(err)
			}
			sealer, err := app.NewSealer(bytes.Repeat([]byte{3}, 32))
			if err != nil {
				t.Fatal(err)
			}
			checkpointService, err := app.NewAgentCheckpointService(f.store, sealer)
			if err != nil {
				t.Fatal(err)
			}
			checkpoints := &failFirstInitialCheckpoint{CloudDSHCheckpoints: checkpointService}
			control, err := app.NewAccountAgentRuntimeService(f.store)
			if err != nil {
				t.Fatal(err)
			}
			verifier, err := app.NewAccountAgentRuntimeGuardianStopAuthenticator(publicKey)
			if err != nil {
				t.Fatal(err)
			}
			supervisor := &recordCloudDSHE2ESupervisor{node: node, script: script, key: privateKey}
			t.Cleanup(func() {
				supervisor.mu.Lock()
				defer supervisor.mu.Unlock()
				if supervisor.cmd != nil && supervisor.cmd.Process != nil {
					_ = supervisor.cmd.Process.Kill()
					_ = supervisor.cmd.Wait()
				}
			})
			manager, err := worker.NewCloudDSHAccountRuntimeManager(worker.CloudDSHAccountRuntimeManagerOptions{Control: control,
				Supervisor: supervisor, Guardian: &recordCloudDSHE2EGuardian{key: privateKey}, StopVerifier: verifier,
				TaskStopper: instances, LeaseOwner: "initial-test-supervisor", MaxTasks: 2})
			if err != nil {
				t.Fatal(err)
			}
			model := &initialAttachmentModel{}
			var tools worker.CloudDSHTools = initialAttachmentReader{store: f.store}
			if test.pdf {
				model.pdfIDs = ids
				tools = revisionPersonalBroker(t, f.store)
				if !test.terminal {
					tools = initialAttachmentRetryTools{CloudDSHTools: tools}
				}
			}
			executor, err := worker.NewCloudDSHExecutor(worker.CloudDSHExecutorOptions{SupervisorID: "initial-test-supervisor",
				AccountRuntimes: manager, Instances: instances, Checkpoints: checkpoints, Models: model, Tools: tools})
			if err != nil {
				t.Fatal(err)
			}
			first, found, err := f.store.ClaimNextTask(ctx, "initial-task-worker-1", time.Minute)
			if err != nil || !found || first.ID != taskID {
				t.Fatalf("first task claim: found=%t err=%v", found, err)
			}
			startupErr := executor.ExecuteTask(ctx, first)
			if startupErr == nil {
				t.Fatal("checkpoint failure should prevent model dispatch")
			}
			if test.terminal {
				details, err := f.store.GetTask(ctx, taskID, f.ownerID)
				model.mu.Lock()
				modelCalls := len(model.calls)
				model.mu.Unlock()
				if err != nil || details.Task.Status != task.StatusFailed || modelCalls != 0 {
					t.Fatalf("full broker did not record a pre-dispatch startup failure: task=%+v model_calls=%d err=%v", details.Task, modelCalls, err)
				}
				return
			}
			if err := f.store.pool.QueryRow(ctx, `SELECT delivery_status FROM conversation_messages WHERE id=$1`, message.ID).Scan(&delivery); err != nil || delivery != "pending" {
				checkpoints.mu.Lock()
				checkpointFailed := checkpoints.failed
				checkpoints.mu.Unlock()
				model.mu.Lock()
				modelCalls := len(model.calls)
				model.mu.Unlock()
				t.Fatalf("failed startup changed delivery=%q err=%v startup=%v checkpoint_failed=%t model_calls=%d",
					delivery, err, startupErr, checkpointFailed, modelCalls)
			}
			if len(model.calls) != 0 {
				t.Fatalf("failed startup made %d model calls", len(model.calls))
			}
			if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, taskID); err != nil {
				t.Fatal(err)
			}
			second, found, err := f.store.ClaimNextTask(ctx, "initial-task-worker-2", time.Minute)
			if err != nil || !found || second.ID != taskID {
				t.Fatalf("recovery task claim: found=%t err=%v", found, err)
			}
			if err := executor.ExecuteTask(ctx, second); !errors.Is(err, worker.ErrCloudDSHCompletionPending) {
				t.Fatalf("recovered local runtime: %v", err)
			}
			if err := f.store.pool.QueryRow(ctx, `SELECT delivery_status FROM conversation_messages WHERE id=$1`, message.ID).Scan(&delivery); err != nil || delivery != "applied" {
				t.Fatalf("recovered delivery=%q err=%v", delivery, err)
			}
			wantCalls := 1
			if test.pdf {
				wantCalls = 3
			}
			if len(model.calls) != wantCalls {
				t.Fatalf("recovered startup made %d model calls, wanted %d", len(model.calls), wantCalls)
			}
			var request struct {
				Messages []struct {
					ID      string `json:"id"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(model.calls[0].RawRequest, &request); err != nil {
				t.Fatal(err)
			}
			var messageCount, textCount, attachmentCount, contextCount int
			for _, item := range request.Messages {
				if item.ID == message.ID {
					messageCount++
				}
				for _, block := range item.Content {
					if test.content != "" && block.Text == test.content {
						textCount++
					}
					if strings.HasPrefix(block.Text, "[MORDE_TASK_ATTACHMENT_IDS_V1:") {
						for _, id := range ids {
							if strings.Contains(block.Text, id) {
								attachmentCount++
							}
						}
					}
					if strings.Contains(block.Text, "The earlier report is for the board.") {
						contextCount++
					}
				}
			}
			expectedText := 1
			if test.content == "" {
				expectedText = 0
			}
			if messageCount != 1 || textCount != expectedText || attachmentCount != len(ids) || contextCount != 1 {
				t.Fatalf("first model request lost or duplicated input: message=%d text=%d attachment=%d context=%d", messageCount, textCount, attachmentCount, contextCount)
			}
		})
	}
}
