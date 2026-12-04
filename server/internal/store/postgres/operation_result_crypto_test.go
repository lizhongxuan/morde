package postgres

import (
	"bytes"
	"errors"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestOperationResultEncryptionBindsIdentityAndDigest(t *testing.T) {
	sealer, err := app.NewSealer(bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{}
	if err := store.SetOperationResultSealer(sealer); err != nil {
		t.Fatal(err)
	}
	identity := operationResultIdentity{Kind: operationResultKindMCP, OwnerID: "owner-a", TaskID: "task-a",
		OperationID: "operation-a", OperationKey: "key-a", RequestHash: bytes.Repeat([]byte{3}, 32)}
	const plaintext = "synthetic-result"
	envelope, err := store.encodeOperationResult(identity, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.decodeOperationResult(identity, envelope); err != nil || got != plaintext {
		t.Fatalf("authenticated result did not round-trip: %v", err)
	}
	for name, mutate := range map[string]func(*operationResultIdentity){
		"kind":      func(value *operationResultIdentity) { value.Kind = operationResultKindHost },
		"owner":     func(value *operationResultIdentity) { value.OwnerID = "owner-b" },
		"task":      func(value *operationResultIdentity) { value.TaskID = "task-b" },
		"operation": func(value *operationResultIdentity) { value.OperationID = "operation-b" },
		"key":       func(value *operationResultIdentity) { value.OperationKey = "key-b" },
		"request":   func(value *operationResultIdentity) { value.RequestHash = bytes.Repeat([]byte{4}, 32) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := identity
			mutate(&changed)
			if _, err := store.decodeOperationResult(changed, envelope); domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("changed identity was accepted: %v", err)
			}
		})
	}
	changedDigest := envelope
	changedDigest.SHA256 = append([]byte(nil), envelope.SHA256...)
	changedDigest.SHA256[0] ^= 1
	if _, err := store.decodeOperationResult(identity, changedDigest); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("changed result digest was accepted: %v", err)
	}
	changedCiphertext := envelope
	changedCiphertext.Ciphertext = append([]byte(nil), envelope.Ciphertext...)
	changedCiphertext.Ciphertext[len(changedCiphertext.Ciphertext)-1] ^= 1
	if _, err := store.decodeOperationResult(identity, changedCiphertext); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("changed ciphertext was accepted: %v", err)
	}
	if _, err := (&Store{}).encodeOperationResult(identity, plaintext); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("missing key allowed an encrypted write: %v", err)
	}
	if _, err := (&Store{}).decodeOperationResult(identity, envelope); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("missing key allowed an encrypted read: %v", err)
	}
	if _, err := (&Store{}).decodeOperationResult(identity, operationResultEnvelope{Format: operationResultFormatLegacy, Legacy: plaintext}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("missing key allowed a legacy result read: %v", err)
	}
	for _, invalid := range []string{"\x00", "\xff"} {
		if _, err := store.encodeOperationResult(identity, invalid); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Fatalf("invalid database text was accepted: %v", err)
		}
	}
	invalidLegacy := envelope
	invalidLegacy.Format = operationResultFormatLegacy
	if _, err := store.decodeOperationResult(identity, invalidLegacy); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("mixed legacy and encrypted data were accepted: %v", err)
	}
	if got, err := store.decodeOperationResult(identity, operationResultEnvelope{Format: operationResultFormatLegacy, Legacy: plaintext}); err != nil || got != plaintext {
		t.Fatalf("explicit legacy result did not replay: %v", err)
	}
	empty, err := store.encodeOperationResult(identity, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.decodeOperationResult(identity, empty); err != nil || got != "" {
		t.Fatalf("encrypted empty result did not round-trip: %v", err)
	}
}

func TestOperationResultExpiryProofAuthenticatesDigestAndIdentity(t *testing.T) {
	sealer, err := app.NewSealer(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{}
	if err := store.SetOperationResultSealer(sealer); err != nil {
		t.Fatal(err)
	}
	identity := operationResultIdentity{Kind: operationResultKindHost, OwnerID: "owner", TaskID: "task",
		OperationID: "operation", OperationKey: "key", RequestHash: bytes.Repeat([]byte{1}, 32)}
	sealed, err := store.encodeOperationResult(identity, "private result")
	if err != nil {
		t.Fatal(err)
	}
	proof, err := store.expireOperationResult(identity, sealed)
	if err != nil || proof.Format != operationResultFormatExpiredV1 || len(proof.Ciphertext) != 28 || !bytes.Equal(proof.SHA256, sealed.SHA256) {
		t.Fatalf("expire result: %v", err)
	}
	if digest, err := store.operationResultReceiptSHA256(identity, proof); err != nil || !bytes.Equal(digest, sealed.SHA256) {
		t.Fatalf("authenticate retained digest: %v", err)
	}
	_, err = store.decodeOperationResult(identity, proof)
	var expired *domain.Error
	if !errors.As(err, &expired) || expired.Code != domain.CodeInvalidState || expired.Details["reason"] != "operation_result_expired" {
		t.Fatalf("expired result did not return explicit invalid-state reason: %v", err)
	}
	badID := identity
	badID.OperationID = "different"
	badDigest := proof
	badDigest.SHA256 = append([]byte(nil), proof.SHA256...)
	badDigest.SHA256[0] ^= 1
	badProof := proof
	badProof.Ciphertext = append([]byte(nil), proof.Ciphertext...)
	badProof.Ciphertext[0] ^= 1
	for name, value := range map[string]operationResultEnvelope{"digest": badDigest, "proof": badProof} {
		t.Run(name, func(t *testing.T) {
			if _, err := store.operationResultReceiptSHA256(identity, value); domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("unauthenticated digest was accepted: %v", err)
			}
		})
	}
	if _, err := store.operationResultReceiptSHA256(badID, proof); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("proof was replayed under another identity: %v", err)
	}
	if _, err := (&Store{}).operationResultReceiptSHA256(identity, proof); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("proof was accepted without key: %v", err)
	}
	empty, err := store.encodeOperationResult(identity, "")
	if err != nil {
		t.Fatal(err)
	}
	empty.Format = operationResultFormatExpiredV1
	if _, err := store.operationResultReceiptSHA256(identity, empty); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("ordinary empty result was accepted as expired proof: %v", err)
	}
	legacy := operationResultEnvelope{Format: operationResultFormatLegacy, Legacy: "legacy"}
	if _, err := store.expireOperationResult(identity, legacy); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("legacy plaintext was expired without authenticated backfill: %v", err)
	}
	_, err = store.operationResultReceiptSHA256(identity, legacy)
	var unverified *domain.Error
	if !errors.As(err, &unverified) || unverified.Code != domain.CodeInvalidState || unverified.Details["reason"] != "operation_result_unverified" {
		t.Fatalf("legacy plaintext did not return an explicit unverified state: %v", err)
	}
}
