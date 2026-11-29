package postgres

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func (s *Store) LinkAcceptedMessageTrace(ctx context.Context, traceID, spanID, requestID, messageID string) error {
	if !validLowerHexIdentifier(traceID, 32) || !validLowerHexIdentifier(spanID, 16) || requestID == "" || len(requestID) > 255 ||
		!domain.ValidMessageID(messageID) {
		return domain.InvalidArgument("trace_link", "conversation trace link is invalid")
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO observability_trace_links(trace_id,span_id,request_id,message_id)
VALUES($1,$2,$3,$4) ON CONFLICT(trace_id,span_id,message_id) DO NOTHING`, traceID, spanID, requestID, messageID)
	if err != nil {
		return fmt.Errorf("write conversation trace link: %w", err)
	}
	return nil
}

func validLowerHexIdentifier(value string, length int) bool {
	if len(value) != length || strings.ToLower(value) != value {
		return false
	}
	decoded, err := hex.DecodeString(value)
	if err != nil {
		return false
	}
	for _, item := range decoded {
		if item != 0 {
			return true
		}
	}
	return false
}

func (s *Store) GetConversationRouteObservabilityContext(ctx context.Context, ownerID, conversationID, messageID string) (app.TaskObservabilityContext, bool, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidConversationID(conversationID) || !domain.ValidMessageID(messageID) {
		return app.TaskObservabilityContext{}, false, domain.InvalidArgument("trace_link", "conversation trace link identity is invalid")
	}
	var value app.TaskObservabilityContext
	err := s.pool.QueryRow(ctx, `SELECT link.trace_id,link.span_id,link.request_id,message.id
FROM conversation_messages message JOIN observability_trace_links link ON link.message_id=message.id
WHERE message.id=$1 AND message.owner_id=$2 AND message.conversation_id=$3 AND message.role='user'
ORDER BY link.created_at ASC,link.span_id ASC LIMIT 1`, messageID, ownerID, conversationID).
		Scan(&value.OriginTraceID, &value.OriginSpanID, &value.RequestID, &value.MessageID)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskObservabilityContext{}, false, nil
	}
	if err != nil {
		return app.TaskObservabilityContext{}, false, fmt.Errorf("read conversation route trace link: %w", err)
	}
	return value, true, nil
}
