package app

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"io"
	"math"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const mainAgentReplyChunkBytes = 32 << 10

// MainAgentReplyManifest describes the decoded user-facing reply, not the raw
// model JSON. Each sink call receives at most 32 KiB of complete UTF-8.
type MainAgentReplyManifest struct {
	Bytes  int64
	SHA256 [sha256.Size]byte
}

// StreamMainAgentLongReply accepts only a plain reply decision and streams its
// decoded text without a total token, call-count, or reply-size limit. The
// sink must stage chunks privately: it may be called before the full JSON has
// been verified, so callers must discard every staged chunk on error and may
// publish them only after verifying the model/checkpoint evidence and commit.
//
// Control decisions continue through the existing bounded decision parser.
func StreamMainAgentLongReply(source io.Reader, sink func([]byte) error) (MainAgentReplyManifest, error) {
	var manifest MainAgentReplyManifest
	if source == nil || sink == nil {
		return manifest, errors.New("main Agent reply stream is unavailable")
	}
	reader := bufio.NewReaderSize(source, 4096)
	first, err := mainAgentJSONNonspace(reader)
	if err != nil || first != '{' {
		return manifest, errors.New("main Agent reply must be a JSON object")
	}
	seen := make(map[string]bool, 5)
	action, hasText := "", false
	buffer := make([]byte, 0, mainAgentReplyChunkBytes)
	hash := sha256.New()
	flush := func() error {
		if len(buffer) == 0 {
			return nil
		}
		if manifest.Bytes > math.MaxInt64-int64(len(buffer)) {
			return errors.New("main Agent reply size overflow")
		}
		if _, err := hash.Write(buffer); err != nil {
			return err
		}
		manifest.Bytes += int64(len(buffer))
		if err := sink(bytesCloneForMainAgent(buffer)); err != nil {
			return err
		}
		buffer = buffer[:0]
		return nil
	}
	for {
		next, err := mainAgentJSONNonspace(reader)
		if err != nil || next != '"' {
			return MainAgentReplyManifest{}, errors.New("main Agent reply field is invalid")
		}
		if err := reader.UnreadByte(); err != nil {
			return MainAgentReplyManifest{}, err
		}
		key, err := mainAgentSmallJSONString(reader, 64)
		if err != nil || seen[key] {
			return MainAgentReplyManifest{}, errors.New("main Agent reply field is invalid or repeated")
		}
		seen[key] = true
		colon, err := mainAgentJSONNonspace(reader)
		if err != nil || colon != ':' {
			return MainAgentReplyManifest{}, errors.New("main Agent reply field separator is invalid")
		}
		if _, err := mainAgentJSONNonspace(reader); err != nil || reader.UnreadByte() != nil {
			return MainAgentReplyManifest{}, errors.New("main Agent reply value is unavailable")
		}
		switch key {
		case "action", "task_id", "question":
			value, err := mainAgentSmallJSONString(reader, 64)
			if err != nil {
				return MainAgentReplyManifest{}, err
			}
			if key == "action" {
				action = value
			} else if value != "" {
				return MainAgentReplyManifest{}, errors.New("main Agent reply contains a control field")
			}
		case "acknowledge":
			if err := mainAgentJSONLiteral(reader, "false"); err != nil {
				return MainAgentReplyManifest{}, errors.New("main Agent reply acknowledgement is invalid")
			}
		case "reply":
			err := mainAgentReadJSONString(reader, func(value rune) error {
				if value == 0 {
					return errors.New("main Agent reply contains a null character")
				}
				if !unicode.IsSpace(value) {
					hasText = true
				}
				width := utf8.RuneLen(value)
				if len(buffer)+width > mainAgentReplyChunkBytes {
					if err := flush(); err != nil {
						return err
					}
				}
				buffer = utf8.AppendRune(buffer, value)
				return nil
			})
			if err != nil {
				return MainAgentReplyManifest{}, err
			}
		default:
			return MainAgentReplyManifest{}, errors.New("main Agent reply contains an unsupported field")
		}
		separator, err := mainAgentJSONNonspace(reader)
		if err != nil {
			return MainAgentReplyManifest{}, errors.New("main Agent reply object is incomplete")
		}
		if separator == '}' {
			break
		}
		if separator != ',' {
			return MainAgentReplyManifest{}, errors.New("main Agent reply field separator is invalid")
		}
	}
	if next, err := mainAgentJSONNonspace(reader); !errors.Is(err, io.EOF) || next != 0 {
		return MainAgentReplyManifest{}, errors.New("main Agent reply has trailing data")
	}
	if !seen["action"] || action != "reply" || !seen["reply"] || !hasText {
		return MainAgentReplyManifest{}, errors.New("main Agent reply decision is incomplete")
	}
	if err := flush(); err != nil {
		return MainAgentReplyManifest{}, err
	}
	copy(manifest.SHA256[:], hash.Sum(nil))
	return manifest, nil
}

func bytesCloneForMainAgent(value []byte) []byte {
	return append([]byte(nil), value...)
}

func mainAgentJSONNonspace(reader *bufio.Reader) (byte, error) {
	for {
		value, err := reader.ReadByte()
		if err != nil {
			return 0, err
		}
		switch value {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return value, nil
		}
	}
}

func mainAgentJSONLiteral(reader *bufio.Reader, literal string) error {
	for index := range len(literal) {
		value, err := reader.ReadByte()
		if err != nil || value != literal[index] {
			return errors.New("invalid JSON literal")
		}
	}
	return nil
}

func mainAgentSmallJSONString(reader *bufio.Reader, maximum int) (string, error) {
	var value strings.Builder
	err := mainAgentReadJSONString(reader, func(r rune) error {
		if r == 0 || value.Len()+utf8.RuneLen(r) > maximum {
			return errors.New("main Agent reply field is too long")
		}
		value.WriteRune(r)
		return nil
	})
	return value.String(), err
}

func mainAgentReadJSONString(reader *bufio.Reader, emit func(rune) error) error {
	opening, err := reader.ReadByte()
	if err != nil || opening != '"' {
		return errors.New("expected a JSON string")
	}
	for {
		value, size, err := reader.ReadRune()
		if err != nil {
			return errors.New("JSON string is incomplete")
		}
		if value == '"' {
			return nil
		}
		if value == utf8.RuneError && size == 1 || value < 0x20 {
			return errors.New("JSON string has invalid encoding")
		}
		if value == '\\' {
			escaped, err := reader.ReadByte()
			if err != nil {
				return errors.New("JSON string escape is incomplete")
			}
			switch escaped {
			case '"', '\\', '/':
				value = rune(escaped)
			case 'b':
				value = '\b'
			case 'f':
				value = '\f'
			case 'n':
				value = '\n'
			case 'r':
				value = '\r'
			case 't':
				value = '\t'
			case 'u':
				value, err = mainAgentJSONUnicodeEscape(reader)
				if err != nil {
					return err
				}
			default:
				return errors.New("JSON string escape is invalid")
			}
		}
		if err := emit(value); err != nil {
			return err
		}
	}
}

func mainAgentJSONUnicodeEscape(reader *bufio.Reader) (rune, error) {
	readCode := func() (rune, error) {
		var code rune
		for index := 0; index < 4; index++ {
			value, err := reader.ReadByte()
			if err != nil {
				return 0, errors.New("JSON Unicode escape is incomplete")
			}
			code <<= 4
			switch {
			case value >= '0' && value <= '9':
				code |= rune(value - '0')
			case value >= 'a' && value <= 'f':
				code |= rune(value-'a') + 10
			case value >= 'A' && value <= 'F':
				code |= rune(value-'A') + 10
			default:
				return 0, errors.New("JSON Unicode escape is invalid")
			}
		}
		return code, nil
	}
	first, err := readCode()
	if err != nil {
		return 0, err
	}
	if first >= 0xDC00 && first <= 0xDFFF {
		return 0, errors.New("JSON Unicode surrogate is invalid")
	}
	if first < 0xD800 || first > 0xDBFF {
		return first, nil
	}
	slash, slashErr := reader.ReadByte()
	marker, markerErr := reader.ReadByte()
	if slashErr != nil || markerErr != nil || slash != '\\' || marker != 'u' {
		return 0, errors.New("JSON Unicode surrogate pair is incomplete")
	}
	second, err := readCode()
	if err != nil || second < 0xDC00 || second > 0xDFFF {
		return 0, errors.New("JSON Unicode surrogate pair is invalid")
	}
	return utf16.DecodeRune(first, second), nil
}
