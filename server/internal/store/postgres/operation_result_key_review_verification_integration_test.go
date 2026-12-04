package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type historicalReviewKeyFixture struct {
	store       *Store
	reservation app.ModelCallReservation
	record      app.TaskValidationReviewModelResponseRecord
}

func newHistoricalReviewKeyFixture(t *testing.T) historicalReviewKeyFixture {
	t.Helper()
	f, fence := completedReviewModelFence(t)
	return seedHistoricalReviewKeyFixture(t, f.store, fence, "", false)
}

func seedHistoricalReviewKeyFixture(t *testing.T, store *Store, fence app.TaskValidationReviewModelFence,
	projectID string, personal bool) historicalReviewKeyFixture {
	t.Helper()
	ctx := context.Background()
	reservation := reviewModelReservation(t, store, fence, projectID)
	reservation.ProviderEndpoint = "https://model.example/v1"
	reservation.PersonalModel = personal
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealedKey, err := sealer.Seal([]byte("synthetic-review-provider-key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET api_key_cipher=$2 WHERE id=$1`, reservation.ModelID, sealedKey); err != nil {
		t.Fatal(err)
	}
	if personal {
		if _, err := store.pool.Exec(ctx, `UPDATE model_connections SET owner_id=$2 WHERE id=$1`, reservation.ModelID, reservation.OwnerID); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ReserveModelCall(ctx, reservation); err != nil {
		t.Fatalf("reserve real review model call: %v", err)
	}
	if err := store.BeginModelCallDispatch(ctx, reservation); err != nil {
		t.Fatalf("dispatch real review model call: %v", err)
	}
	response := app.ModelResponse{Text: `{"recommendation":"PASS"}`, StopReason: "stop", ProviderReportedModel: "test-model",
		Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 4}}
	record, err := app.SealTaskValidationReviewModelResponse(sealer, reservation, response)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SettleModelCall(ctx, app.ModelCallSettlement{Source: app.ModelCallReview,
		OwnerID: reservation.OwnerID, CallID: reservation.CallID, Usage: response.Usage,
		ProviderReportedModel: response.ProviderReportedModel, ReviewCall: &reservation,
		ResponseCiphertext: record.Ciphertext, ResponseDigest: record.Digest, ResponseTextDigest: record.TextDigest}); err != nil {
		t.Fatalf("settle real review model call: %v", err)
	}
	if retried, err := store.RetryTaskValidationReview(ctx, fence.Claim, 0); err != nil || !retried {
		t.Fatalf("end original review claim: retried=%t err=%v", retried, err)
	}
	claims, err := store.ClaimTaskValidationReviews(ctx, "review-key-new-claim", 30*time.Second, 1)
	if err != nil || len(claims) != 1 || claims[0].ClaimGeneration <= fence.Claim.ClaimGeneration {
		t.Fatalf("advance review claim generation: %v", err)
	}
	if retried, err := store.RetryTaskValidationReview(ctx, claims[0], 0); err != nil || !retried {
		t.Fatalf("end newer review claim: retried=%t err=%v", retried, err)
	}
	if _, err := store.pool.Exec(ctx, `DELETE FROM task_operation_result_key_guard`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE task_operation_result_key_bootstrap SET state='unverified',verification_ciphertext=NULL WHERE singleton=true`); err != nil {
		t.Fatal(err)
	}
	return historicalReviewKeyFixture{store: store, reservation: reservation, record: record}
}

func newHistoricalProjectReviewKeyFixture(t *testing.T) historicalReviewKeyFixture {
	t.Helper()
	ctx := context.Background()
	f := newProjectAttachmentFixture(t)
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealedKey, err := sealer.Seal([]byte("synthetic-project-provider-key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_connections
(id,owner_id,name,base_url,model_name,api_key_cipher,capability_text,checked_at)
VALUES ('p1234567',NULL,'synthetic project model','https://model.example/v1','test',$1,true,clock_timestamp())`, sealedKey); err != nil {
		t.Fatal(err)
	}
	route := projectHistoryClaim(t, f, "review-key-project-message")
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, route)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, route, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew, TaskTitle: "Review project task"}); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, route.Message.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	current, found, err := f.store.ClaimNextTask(ctx, "review-key-project-worker", time.Minute)
	if err != nil || !found || current.ID != taskID || current.OwnerID == current.InitiatorID {
		t.Fatalf("claim distinct-owner project Task: found=%t err=%v", found, err)
	}
	stepID := mustID(t, domain.NewStepID)
	event, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: taskID, LeaseOwner: current.Lease.Owner,
		LeaseVersion: current.Lease.Version, Status: task.StatusCompleted, CurrentStep: stepID,
		Result: "Synthetic project Task result.", Usage: current.Usage,
		Steps: []task.Step{{ID: stepID, TaskID: taskID, Sequence: 1, Kind: "model", Status: task.StepSucceeded}},
		Event: task.Event{TaskID: taskID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)}})
	if err != nil {
		t.Fatalf("complete project Task for review: %v", err)
	}
	claims, err := f.store.ClaimTaskValidationReviews(ctx, "review-key-project-claim", 30*time.Second, 1)
	if err != nil || len(claims) != 1 || claims[0].ResultEventSequence != event.Sequence ||
		claims[0].OwnerID != f.owner.UserID || claims[0].InitiatorID != f.member.UserID {
		t.Fatalf("claim project review with distinct owner and initiator: %v", err)
	}
	fence := app.TaskValidationReviewModelFence{Claim: claims[0], InitiatorID: claims[0].InitiatorID,
		SessionID: "review-project-session", ThroughSequence: 1}
	return seedHistoricalReviewKeyFixture(t, f.store, fence, f.projectID, true)
}

func TestFirstKeyUpgradeAuthenticatesHistoricalReviewResponse(t *testing.T) {
	f := newHistoricalReviewKeyFixture(t)
	ctx := context.Background()
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(f.store.pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	if err := wrong.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("wrong key was accepted for an existing review response: %v", err)
	}
	var guardCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_operation_result_key_guard`).Scan(&guardCount); err != nil || guardCount != 0 {
		t.Fatalf("wrong key changed first-key state: guards=%d err=%v", guardCount, err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("correct key could not authenticate the existing review response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.OpenTaskValidationReviewModelResponse(sealer, f.record, f.reservation); err != nil {
		t.Fatalf("historical review response no longer opens: %v", err)
	}
}

func TestFirstKeyUpgradeAuthenticatesProjectMemberReview(t *testing.T) {
	f := newHistoricalProjectReviewKeyFixture(t)
	if err := f.store.EnsureOperationResultSealerIdentity(context.Background()); err != nil {
		t.Fatalf("correct key could not authenticate the project member's historical review: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.OpenTaskValidationReviewModelResponse(sealer, f.record, f.reservation); err != nil {
		t.Fatalf("historical project review response no longer opens: %v", err)
	}
}

func TestHistoricalReviewKeyRejectsUnverifiedInputs(t *testing.T) {
	f := newHistoricalReviewKeyFixture(t)
	ctx := context.Background()
	for _, test := range []struct {
		name   string
		query  string
		accept bool
	}{
		{name: "unchanged", accept: true},
		{name: "reported model absent", query: `UPDATE task_validation_review_model_responses SET provider_reported_model=NULL`, accept: true},
		{name: "missing endpoint", query: `UPDATE task_validation_review_model_responses SET provider_endpoint=NULL`},
		{name: "missing text digest", query: `UPDATE task_validation_review_model_responses SET response_text_sha256=NULL`},
		{name: "different endpoint", query: `UPDATE task_validation_review_model_responses SET provider_endpoint='https://other.example/v1'`},
		{name: "different connection version", query: `UPDATE task_validation_review_model_responses SET connection_version=connection_version+interval '1 second'`},
		{name: "different reported model", query: `UPDATE task_validation_review_model_responses SET provider_reported_model='other-model'`},
		{name: "different review lease", query: `UPDATE task_validation_review_model_responses SET lease_owner='different-review-worker'`},
		{name: "different session", query: `UPDATE task_validation_review_model_responses SET session_id='different-session'`},
		{name: "different project", query: `UPDATE task_validation_review_model_responses SET project_id='different-project'`},
		{name: "ciphertext changed", query: `UPDATE task_validation_review_model_responses SET response_ciphertext=set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1)`},
		{name: "response digest changed", query: `UPDATE task_validation_review_model_responses SET response_digest=decode(repeat('01',32),'hex')`},
		{name: "text digest changed", query: `UPDATE task_validation_review_model_responses SET response_text_sha256=decode(repeat('01',32),'hex')`},
		{name: "ledger state unknown", query: `UPDATE model_call_ledger SET state='unknown',input_tokens=NULL,output_tokens=NULL WHERE source='review'`},
		{name: "ledger request changed", query: `UPDATE model_call_ledger SET request_digest=decode(repeat('01',32),'hex') WHERE source='review'`},
		{name: "ledger provider changed", query: `UPDATE model_call_ledger SET provider_model='other-model' WHERE source='review'`},
		{name: "ledger usage changed", query: `UPDATE model_call_ledger SET input_tokens=input_tokens+1 WHERE source='review'`},
		{name: "ledger claim generation changed", query: `UPDATE model_call_ledger SET review_claim_generation=review_claim_generation+1 WHERE source='review'`},
		{name: "ledger event sequence changed", query: `UPDATE model_call_ledger SET review_result_event_sequence=review_result_event_sequence+1 WHERE source='review'`},
		{name: "result event digest changed", query: `UPDATE task_events SET result_content_sha256=decode(repeat('01',32),'hex') WHERE event_type='task.result'`},
		{name: "review result digest changed", query: `UPDATE task_validation_reviews SET result_sha256=decode(repeat('01',32),'hex')`},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := f.store.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if test.query != "" {
				if _, err := tx.Exec(ctx, test.query); err != nil {
					t.Fatalf("mutate synthetic review evidence: %v", err)
				}
			}
			count, err := f.store.verifyHistoricalReviewModelResponseKeys(ctx, tx)
			if test.accept && (err != nil || count != 1) {
				t.Fatalf("authentic historical review was rejected: count=%d err=%v", count, err)
			}
			if !test.accept && (domain.CodeOf(err) != domain.CodeInvalidState || count != 0) {
				t.Fatalf("unverifiable historical review was accepted: count=%d err=%v", count, err)
			}
		})
	}
}

func TestHistoricalReviewKeyRejectsWrongKey(t *testing.T) {
	f := newHistoricalReviewKeyFixture(t)
	ctx := context.Background()
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if count, err := f.store.verifyHistoricalReviewModelResponseKeys(ctx, tx); err != nil || count != 1 {
		t.Fatalf("valid historical review count=%d err=%v", count, err)
	}
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(f.store.pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	if count, err := wrong.verifyHistoricalReviewModelResponseKeys(ctx, tx); domain.CodeOf(err) != domain.CodeInvalidState || count != 0 {
		t.Fatalf("wrong key authenticated review evidence: count=%d err=%v", count, err)
	}
}

func TestHistoricalReviewKeyVerifiesAllRetainedResponses(t *testing.T) {
	f := newHistoricalReviewKeyFixture(t)
	ctx := context.Background()
	claims, err := f.store.ClaimTaskValidationReviews(ctx, "review-key-third-claim", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim additional review attempt: %v", err)
	}
	fence := app.TaskValidationReviewModelFence{Claim: claims[0], InitiatorID: claims[0].InitiatorID,
		SessionID: "review-second-session", ThroughSequence: 2}
	callID, err := app.DSHTaskValidationReviewModelCallID(fence)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("different synthetic review request"))
	second := f.reservation
	second.Review, second.CallID, second.RequestDigest = &fence, callID, digest[:]
	if err := f.store.ReserveModelCall(ctx, second); err != nil {
		t.Fatalf("reserve second review call: %v", err)
	}
	if err := f.store.BeginModelCallDispatch(ctx, second); err != nil {
		t.Fatalf("dispatch second review call: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	response := app.ModelResponse{Text: `{"recommendation":"PASS"}`, StopReason: "stop", ProviderReportedModel: "test-model",
		Usage: app.ModelUsage{Known: true, InputTokens: 9, OutputTokens: 3}}
	record, err := app.SealTaskValidationReviewModelResponse(sealer, second, response)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.SettleModelCall(ctx, app.ModelCallSettlement{Source: app.ModelCallReview,
		OwnerID: second.OwnerID, CallID: second.CallID, Usage: response.Usage, ProviderReportedModel: response.ProviderReportedModel,
		ReviewCall: &second, ResponseCiphertext: record.Ciphertext, ResponseDigest: record.Digest, ResponseTextDigest: record.TextDigest}); err != nil {
		t.Fatalf("settle second review call: %v", err)
	}
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if count, err := f.store.verifyHistoricalReviewModelResponseKeys(ctx, tx); err != nil || count != 2 {
		t.Fatalf("two valid historical responses: count=%d err=%v", count, err)
	}
	if _, err := tx.Exec(ctx, `UPDATE task_validation_review_model_responses
SET response_ciphertext=set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1)
WHERE owner_id=$1 AND source='review' AND call_id=$2`, second.OwnerID, second.CallID); err != nil {
		t.Fatal(err)
	}
	if count, err := f.store.verifyHistoricalReviewModelResponseKeys(ctx, tx); domain.CodeOf(err) != domain.CodeInvalidState || count != 0 {
		t.Fatalf("one damaged response was skipped: count=%d err=%v", count, err)
	}
}

func TestFirstKeyUpgradeRejectsDamagedReviewWithoutPinning(t *testing.T) {
	for _, test := range []struct {
		name  string
		query string
	}{
		{name: "missing endpoint", query: `UPDATE task_validation_review_model_responses SET provider_endpoint=NULL`},
		{name: "missing text digest", query: `UPDATE task_validation_review_model_responses SET response_text_sha256=NULL`},
		{name: "damaged ciphertext", query: `UPDATE task_validation_review_model_responses SET response_ciphertext=set_byte(response_ciphertext,0,get_byte(response_ciphertext,0) # 1)`},
		{name: "ledger usage mismatch", query: `UPDATE model_call_ledger SET output_tokens=output_tokens+1 WHERE source='review'`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newHistoricalReviewKeyFixture(t)
			ctx := context.Background()
			if _, err := f.store.pool.Exec(ctx, test.query); err != nil {
				t.Fatal(err)
			}
			var beforeCiphertext, beforeDigest, beforeTextDigest []byte
			if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext,response_digest,response_text_sha256
FROM task_validation_review_model_responses WHERE owner_id=$1 AND source='review' AND call_id=$2`,
				f.reservation.OwnerID, f.reservation.CallID).Scan(&beforeCiphertext, &beforeDigest, &beforeTextDigest); err != nil {
				t.Fatal(err)
			}
			if err := f.store.EnsureOperationResultSealerIdentity(ctx); domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("unverifiable review allowed first-key initialization: %v", err)
			}
			var guardCount, responseCount int
			var bootstrap string
			if err := f.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM task_operation_result_key_guard),
(SELECT state FROM task_operation_result_key_bootstrap WHERE singleton=true),
(SELECT count(*) FROM task_validation_review_model_responses)`).Scan(&guardCount, &bootstrap, &responseCount); err != nil {
				t.Fatal(err)
			}
			if guardCount != 0 || bootstrap != "unverified" || responseCount != 1 {
				t.Fatalf("failed verification changed retained evidence: guards=%d bootstrap=%q responses=%d", guardCount, bootstrap, responseCount)
			}
			var afterCiphertext, afterDigest, afterTextDigest []byte
			if err := f.store.pool.QueryRow(ctx, `SELECT response_ciphertext,response_digest,response_text_sha256
FROM task_validation_review_model_responses WHERE owner_id=$1 AND source='review' AND call_id=$2`,
				f.reservation.OwnerID, f.reservation.CallID).Scan(&afterCiphertext, &afterDigest, &afterTextDigest); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforeCiphertext, afterCiphertext) || !bytes.Equal(beforeDigest, afterDigest) ||
				!bytes.Equal(beforeTextDigest, afterTextDigest) {
				t.Fatal("failed verification changed the retained review response")
			}
		})
	}
}

func TestFirstKeyUpgradeRacesCorrectAndWrongReviewKeys(t *testing.T) {
	f := newHistoricalReviewKeyFixture(t)
	wrongSealer, err := app.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	wrong := New(f.store.pool)
	if err := wrong.SetOperationResultSealer(wrongSealer); err != nil {
		t.Fatal(err)
	}
	type result struct {
		correct bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, candidate := range []struct {
		store   *Store
		correct bool
	}{{store: f.store, correct: true}, {store: wrong}} {
		go func() {
			<-start
			results <- result{correct: candidate.correct, err: candidate.store.EnsureOperationResultSealerIdentity(context.Background())}
		}()
	}
	close(start)
	for range 2 {
		value := <-results
		if value.correct && value.err != nil || !value.correct && domain.CodeOf(value.err) != domain.CodeInvalidState {
			t.Fatalf("concurrent first-key result correct=%t err=%v", value.correct, value.err)
		}
	}
	var guards int
	var bootstrap string
	if err := f.store.pool.QueryRow(context.Background(), `SELECT
(SELECT count(*) FROM task_operation_result_key_guard),
(SELECT state FROM task_operation_result_key_bootstrap WHERE singleton=true)`).Scan(&guards, &bootstrap); err != nil ||
		guards != 1 || bootstrap != "verified" {
		t.Fatalf("concurrent first-key state guards=%d bootstrap=%q err=%v", guards, bootstrap, err)
	}
}

func TestFirstKeyUpgradeWaitsForReviewSourceWrites(t *testing.T) {
	for _, test := range []struct {
		name  string
		query string
	}{
		{name: "review", query: `UPDATE task_validation_reviews SET claim_generation=claim_generation+1`},
		{name: "result event", query: `UPDATE task_events SET event_type=event_type WHERE event_type='task.result'`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newHistoricalReviewKeyFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			tx, err := f.store.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, test.query); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- f.store.EnsureOperationResultSealerIdentity(ctx) }()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var blocked bool
				if err := f.store.pool.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()
AND cardinality(pg_blocking_pids(pid))>0)`).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("first-key verification did not wait for the in-flight %s write: %v", test.name, err)
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatalf("first-key verification did not reach the source lock: %v", ctx.Err())
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("first-key verification failed after %s write committed: %v", test.name, err)
			}
		})
	}
}
