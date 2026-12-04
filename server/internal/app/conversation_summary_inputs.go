package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
)

const MaxConversationPredecessorQuoteBytes = 1024

// ConversationPredecessorSource refers to an original user message. Its byte
// range is half-open and refers to the original UTF-8 bytes.
type ConversationPredecessorSource struct {
	MessageID    string `json:"message_id"`
	Sequence     int64  `json:"sequence"`
	TaskID       string `json:"task_id,omitempty"`
	TaskRevision int64  `json:"task_revision"`
	SHA256       string `json:"sha256"`
	ContentBytes int64  `json:"content_bytes"`
	StartByte    int64  `json:"start_byte"`
	EndByte      int64  `json:"end_byte"`
	Quote        string `json:"quote,omitempty"`
	Truncated    bool   `json:"truncated"`
}

func (source ConversationPredecessorSource) WithoutQuote() ConversationPredecessorSource {
	source.StartByte, source.EndByte, source.Quote, source.Truncated = 0, 0, "", true
	return source
}

func validConversationPredecessorSource(source *ConversationPredecessorSource) bool {
	if source == nil {
		return true
	}
	digest, err := hex.DecodeString(source.SHA256)
	if err != nil || len(digest) != sha256.Size || !domain.ValidMessageID(source.MessageID) || source.Sequence < 1 ||
		(source.TaskID == "" && source.TaskRevision != 0) ||
		(source.TaskID != "" && (!domain.ValidTaskID(source.TaskID) || source.TaskRevision < 0)) ||
		source.ContentBytes < 1 || source.ContentBytes > MaxConversationMessageBytes ||
		source.StartByte < 0 || source.EndByte < source.StartByte || source.EndByte > source.ContentBytes ||
		source.EndByte-source.StartByte != int64(len(source.Quote)) || len(source.Quote) > MaxConversationPredecessorQuoteBytes ||
		(source.Quote == "" && source.StartByte != 0) || !utf8.ValidString(source.Quote) || strings.ContainsRune(source.Quote, '\x00') ||
		source.Truncated != (int64(len(source.Quote)) != source.ContentBytes) {
		return false
	}
	if !source.Truncated {
		quoted := sha256.Sum256([]byte(source.Quote))
		return hex.EncodeToString(quoted[:]) == source.SHA256
	}
	return true
}

type ConversationSummaryInputCursor struct {
	Identity         ConversationSummaryIdentity
	BoundarySequence int64
	SummaryVersion   int64
	SummarySHA256    []byte
	Sequence         int64
	KindOrder        int
	ID               string
	SourceOrder      int
	ByteOffset       int64
}

type ConversationSummaryInputPageRequest struct {
	Claim               ConversationRouteClaim
	ContextWindowTokens int
	Cursor              *ConversationSummaryInputCursor
}

type ConversationSummaryInputPage struct {
	Identity           ConversationSummaryIdentity
	BoundarySequence   int64
	Head               ConversationSummaryHead
	Summary            *StoredConversationSummary
	Sources            []ConversationSummaryPromptSource
	PendingPredecessor bool
	Predecessor        *ConversationPredecessorSource
	Next               *ConversationSummaryInputCursor
}

type ConversationSummaryInputPageStore interface {
	LoadConversationSummaryInputPage(context.Context, ConversationSummaryInputPageRequest) (ConversationSummaryInputPage, error)
}
