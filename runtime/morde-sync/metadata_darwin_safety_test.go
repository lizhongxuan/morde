//go:build darwin

package mordesync

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestDarwinACLParserRejectsMalformedFileSecurityMetadata(t *testing.T) {
	makeSecurity := func(count uint32, size int) []byte {
		data := make([]byte, size)
		if size >= darwinFileSecBase {
			binary.LittleEndian.PutUint32(data[:4], darwinFileSecMagic)
			binary.LittleEndian.PutUint32(data[36:40], count)
		}
		return data
	}
	wrap := func(data []byte) []byte {
		buffer := make([]byte, 12+len(data))
		binary.LittleEndian.PutUint32(buffer[:4], uint32(len(buffer)))
		binary.LittleEndian.PutUint32(buffer[4:8], 8)
		binary.LittleEndian.PutUint32(buffer[8:12], uint32(len(data)))
		copy(buffer[12:], data)
		return buffer
	}
	for _, data := range [][]byte{
		makeSecurity(0, darwinFileSecBase),
		makeSecurity(1, darwinFileSecBase+darwinACEBytes),
		makeSecurity(darwinNoACL, darwinFileSecBase),
	} {
		buffer := wrap(data)
		parsed, err := parseDarwinFileSec(buffer, "item")
		if err != nil || !bytes.Equal(parsed, data) {
			t.Fatalf("valid ACL rejected: %v", err)
		}
		buffer[12] ^= 0xff
		if !bytes.Equal(parsed, data) {
			t.Fatal("parsed ACL aliases the mutable syscall buffer")
		}
	}
	if parsed, err := parseDarwinFileSec(wrap(nil), "item"); err != nil || parsed != nil {
		t.Fatalf("empty ACL = %v, %v", parsed, err)
	}
	wrongMagic := makeSecurity(0, darwinFileSecBase)
	binary.LittleEndian.PutUint32(wrongMagic[:4], 0)
	badOffset := wrap(makeSecurity(0, darwinFileSecBase))
	binary.LittleEndian.PutUint32(badOffset[4:8], ^uint32(0))
	badLength := wrap(makeSecurity(0, darwinFileSecBase))
	binary.LittleEndian.PutUint32(badLength[8:12], 1<<20)
	badTotal := wrap(nil)
	binary.LittleEndian.PutUint32(badTotal[:4], 100)
	for name, input := range map[string][]byte{
		"short header":     {1, 2, 3},
		"invalid offset":   badOffset,
		"invalid length":   badLength,
		"invalid total":    badTotal,
		"invalid magic":    wrap(wrongMagic),
		"truncated entry":  wrap(makeSecurity(1, darwinFileSecBase)),
		"too many entries": wrap(makeSecurity(129, darwinFileSecBase)),
		"no ACL trailing":  wrap(makeSecurity(darwinNoACL, darwinFileSecBase+1)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseDarwinFileSec(input, "item"); !errors.Is(err, ErrUnsupportedMetadata) {
				t.Fatalf("malformed ACL accepted: %v", err)
			}
		})
	}
}

func TestDarwinACLRejectsForeignOrMalformedMetadataBeforeApplying(t *testing.T) {
	for _, acl := range []*NativeACL{
		{Platform: "linux", Format: "darwin-filesec-v1", Data: []byte("invalid")},
		{Platform: "darwin", Format: "unknown", Data: []byte("invalid")},
		{Platform: "darwin", Format: "darwin-filesec-v1", Data: []byte("invalid")},
	} {
		if err := applyDarwinACLFD(nil, "item", acl); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("invalid file ACL accepted: %v", err)
		}
		if err := applyDarwinACLSymlink(nil, "item", "item", acl); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("invalid symlink ACL accepted: %v", err)
		}
	}
	if _, err := darwinFDPath(nil); err == nil {
		t.Fatal("nil metadata handle was accepted")
	}
}
