package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStreamMainAgentLongReplyStagesBoundedUnicodeChunks(t *testing.T) {
	want := strings.Repeat("进展α", 400_000) + "换行\n引号\"与表情😀"
	encoded, err := json.Marshal(map[string]any{"action": "reply", "reply": want, "acknowledge": false})
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	chunks := 0
	manifest, err := StreamMainAgentLongReply(bytes.NewReader(encoded), func(chunk []byte) error {
		chunks++
		if len(chunk) == 0 || len(chunk) > mainAgentReplyChunkBytes || !utf8.Valid(chunk) {
			t.Fatalf("invalid reply chunk: size=%d", len(chunk))
		}
		_, err := got.Write(chunk)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	expected := sha256.Sum256([]byte(want))
	if chunks < 2 || got.String() != want || manifest.Bytes != int64(len(want)) || manifest.SHA256 != expected {
		t.Fatalf("long reply changed: chunks=%d bytes=%d expected=%d", chunks, manifest.Bytes, len(want))
	}
}

func TestStreamMainAgentLongReplyHandlesEscapesAcrossReaderFragments(t *testing.T) {
	pieces := []string{`{"reply":"before \uD83D`, `\uDE00 \n \t \"`, `\\ / after","question":"","task_id":"","action":"reply"}`}
	readers := make([]io.Reader, 0, len(pieces))
	for _, piece := range pieces {
		readers = append(readers, strings.NewReader(piece))
	}
	var got bytes.Buffer
	manifest, err := StreamMainAgentLongReply(io.MultiReader(readers...), func(chunk []byte) error {
		_, err := got.Write(chunk)
		return err
	})
	want := "before 😀 \n \t \"\\ / after"
	if err != nil || got.String() != want || manifest.Bytes != int64(len(want)) {
		t.Fatalf("escaped reply=%q bytes=%d err=%v", got.String(), manifest.Bytes, err)
	}
}

func TestStreamMainAgentLongReplyRejectsUnsafeOrIncompleteObjects(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"action":"update","reply":"text"}`,
		`{"action":"reply","reply":"text","action":"reply"}`,
		`{"action":"reply","reply":"text","task_id":"other"}`,
		`{"action":"reply","reply":"text","acknowledge":true}`,
		`{"action":"reply","reply":"text","tool_name":"shell"}`,
		`{"action":"reply","reply":"text"} trailing`,
		`{"action":"reply","reply":"\u0000"}`,
		`{"action":"reply","reply":"\uD800"}`,
		`{"action":"reply","reply":"\uDC00"}`,
		`{"action":"reply","reply":"\uD800\uD800"}`,
		`{"action":"reply","reply":"   "}`,
		`{"action":"reply","reply":"unterminated}`,
		string([]byte{'{', '"', 'a', 'c', 't', 'i', 'o', 'n', '"', ':', '"', 'r', 'e', 'p', 'l', 'y', '"', ',', '"', 'r', 'e', 'p', 'l', 'y', '"', ':', '"', 0xff, '"', '}'}),
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := StreamMainAgentLongReply(strings.NewReader(raw), func([]byte) error { return nil }); err == nil {
				t.Fatal("invalid reply was accepted")
			}
		})
	}
}

func TestStreamMainAgentLongReplyStopsOnStagingFailure(t *testing.T) {
	failure := errors.New("temporary staging unavailable")
	raw := `{"action":"reply","reply":"` + strings.Repeat("a", mainAgentReplyChunkBytes*2) + `"}`
	calls := 0
	_, err := StreamMainAgentLongReply(strings.NewReader(raw), func([]byte) error {
		calls++
		return failure
	})
	if !errors.Is(err, failure) || calls != 1 {
		t.Fatalf("stage failure calls=%d err=%v", calls, err)
	}
}
