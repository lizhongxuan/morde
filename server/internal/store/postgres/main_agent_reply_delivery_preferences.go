package postgres

import (
	"bytes"
	"encoding/json"
	"io"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type mainAgentReplyPreferenceFence struct {
	SettingsRevision int64                          `json:"settings_revision"`
	DataWatermark    int64                          `json:"data_watermark"`
	Items            []mainAgentReplyPreferenceItem `json:"items"`
}

type mainAgentReplyPreferenceItem struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}

func sealMainAgentReplyPreferenceFence(sealer *app.Sealer, stageID string,
	preferences *app.ConversationRoutePersonalPreferenceSnapshot) ([]byte, error) {
	if preferences == nil || len(preferences.Items) == 0 {
		return nil, nil
	}
	if sealer == nil || len(preferences.Items) > 8 {
		return nil, domain.NewError(domain.CodeInvalidState, "reply preference fence is unavailable")
	}
	value := mainAgentReplyPreferenceFence{SettingsRevision: preferences.SettingsRevision,
		DataWatermark: preferences.DataWatermark, Items: make([]mainAgentReplyPreferenceItem, 0, len(preferences.Items))}
	for _, item := range preferences.Items {
		value.Items = append(value.Items, mainAgentReplyPreferenceItem{ID: item.ObjectID, Revision: item.Revision})
	}
	plain, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	aad, _ := json.Marshal(struct{ Purpose, Stage string }{"main-agent-reply-preference-fence-v1", stageID})
	cipher, err := sealer.SealWithAAD(plain, aad)
	if err != nil || len(cipher) < 29 || len(cipher) > 4096 {
		return nil, domain.NewError(domain.CodeInvalidState, "reply preference fence could not be saved")
	}
	return cipher, nil
}

func openMainAgentReplyPreferenceFence(sealer *app.Sealer, stageID string, claim app.ConversationRouteClaim,
	cipher []byte) (*app.ConversationRoutePersonalPreferenceSnapshot, error) {
	if len(cipher) == 0 {
		return nil, nil
	}
	if sealer == nil || len(cipher) < 29 || len(cipher) > 4096 {
		return nil, domain.NewError(domain.CodeInvalidState, "reply preference fence is unavailable")
	}
	aad, _ := json.Marshal(struct{ Purpose, Stage string }{"main-agent-reply-preference-fence-v1", stageID})
	plain, err := sealer.OpenWithAAD(cipher, aad)
	if err != nil {
		return nil, domain.NewError(domain.CodeInvalidState, "reply preference fence cannot be authenticated")
	}
	var value mainAgentReplyPreferenceFence
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&value) != nil || decoder.Decode(new(any)) != io.EOF || len(value.Items) == 0 || len(value.Items) > 8 ||
		value.SettingsRevision < 0 || value.DataWatermark < 0 {
		return nil, domain.NewError(domain.CodeInvalidState, "reply preference fence is invalid")
	}
	result := &app.ConversationRoutePersonalPreferenceSnapshot{OwnerID: claim.Message.OwnerID,
		ConversationID: claim.Message.ConversationID, CredentialKind: identity.Kind(claim.Authorization.Kind),
		TokenID: claim.Authorization.TokenID, AuthorizationVersion: claim.Authorization.Version,
		MemoryEnabled: true, SettingsRevision: value.SettingsRevision, DataWatermark: value.DataWatermark}
	for _, item := range value.Items {
		// Content is deliberately not persisted; the fence only verifies the
		// current object identity/version and memory setting under lock.
		result.Items = append(result.Items, app.ConversationRoutePersonalPreference{ObjectID: item.ID, Revision: item.Revision, Content: "verified"})
	}
	return result, nil
}
