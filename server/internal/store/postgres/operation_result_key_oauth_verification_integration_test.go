package postgres

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"morde/server/internal/domain"
)

func TestFirstKeyHistoricalOAuthFlow(t *testing.T) {
	f := newRetentionFixture(t)
	resetFirstKeyFixture(t, f, false)
	ctx := context.Background()
	connectorID := mustID(t, domain.NewMCPConnectorID)
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_connectors
(id,owner_id,name,endpoint_url,enabled,credential_version,revision)
VALUES ($1,$2,'OAuth fixture','https://connector.example.test/mcp',true,0,1)`, connectorID, f.fence.OwnerID); err != nil {
		t.Fatal(err)
	}
	flowID := "oABCDEFGHIJKLMNOPQRSTUVWX"
	payload := []byte(`{"verifier":"v","token_endpoint":"https://auth.example.test/token","redirect_uri":"https://portal.example.test/callback","registration":{"client_id":"id"},"scope":"read"}`)
	aad := []byte("morde:mcp-connector-oauth-flow:v1\x00" + f.fence.OwnerID + "\x00" + connectorID + "\x00" + flowID)
	cipher, err := f.sealer.SealWithAAD(payload, aad)
	if err != nil {
		t.Fatal(err)
	}
	state := sha256.Sum256([]byte("synthetic-oauth-state"))
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_connector_oauth_flows
(id,owner_id,connector_id,connector_revision,state_hash,payload_cipher,expires_at)
VALUES ($1,$2,$3,1,$4,$5,$6)`, flowID, f.fence.OwnerID, connectorID, state[:], cipher, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	wrong := firstKeyWrongStore(t, f)
	if err := wrong.EnsureOperationResultSealerIdentity(ctx); err == nil {
		t.Fatal("wrong key accepted a historical OAuth flow")
	}
	checkFirstKeyPreserved(t, f, 0)
	if _, err := f.store.pool.Exec(ctx, `UPDATE mcp_connector_oauth_flows SET payload_cipher=set_byte(payload_cipher,0,get_byte(payload_cipher,0)#1) WHERE id=$1`, flowID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err == nil {
		t.Fatal("damaged historical OAuth flow was accepted")
	}
	checkFirstKeyPreserved(t, f, 0)
	if _, err := f.store.pool.Exec(ctx, `UPDATE mcp_connector_oauth_flows SET payload_cipher=$2 WHERE id=$1`, flowID, cipher); err != nil {
		t.Fatal(err)
	}
	otherID := mustID(t, domain.NewMCPConnectorID)
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO mcp_connectors
(id,owner_id,name,endpoint_url,enabled,credential_version,revision)
VALUES ($1,$2,'other fixture','https://other.example.test/mcp',true,0,1)`, otherID, f.fence.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE mcp_connector_oauth_flows SET connector_id=$2 WHERE id=$1`, flowID, otherID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err == nil {
		t.Fatal("historical OAuth flow with changed connector identity was accepted")
	}
	checkFirstKeyPreserved(t, f, 0)
	if _, err := f.store.pool.Exec(ctx, `UPDATE mcp_connector_oauth_flows SET connector_id=$2 WHERE id=$1`, flowID, connectorID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		t.Fatalf("correct key rejected valid historical OAuth flow: %v", err)
	}
	var found []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT payload_cipher FROM mcp_connector_oauth_flows WHERE id=$1`, flowID).Scan(&found); err != nil || string(found) != string(cipher) {
		t.Fatalf("historical OAuth flow changed: %v", err)
	}
}
