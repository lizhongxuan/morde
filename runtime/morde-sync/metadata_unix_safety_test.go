//go:build darwin || linux

package mordesync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestExtendedAttributeNameListRejectsMalformedOrExcessiveInput(t *testing.T) {
	input := []byte("user.z\x00user.a\x00com.apple.provenance\x00")
	names, err := parseXattrNames(input, len(input), "item")
	want := []string{"com.apple.provenance", "user.a", "user.z"}
	if runtime.GOOS == "darwin" {
		want = []string{"user.a", "user.z"}
	}
	if err != nil || !reflect.DeepEqual(names, want) {
		t.Fatalf("attribute names = %v, %v", names, err)
	}
	for _, invalid := range []struct {
		buffer []byte
		count  int
	}{
		{[]byte("user.a"), 6},
		{[]byte("\x00"), 1},
		{[]byte("user.a\x00"), -1},
		{[]byte("user.a\x00"), 100},
		{[]byte(strings.Repeat("x\x00", maxWorkspaceXattrs+3)), (maxWorkspaceXattrs + 3) * 2},
	} {
		if _, err := parseXattrNames(invalid.buffer, invalid.count, "item"); !errors.Is(err, ErrUnsupportedMetadata) {
			t.Fatalf("invalid name list was accepted: %v", err)
		}
	}
}

func TestExtendedAttributeReadRetriesOnlyWhenValueChanges(t *testing.T) {
	t.Run("retry changed value", func(t *testing.T) {
		calls := 0
		get := func(path, name string, buffer []byte) (int, error) {
			calls++
			if path != "item" || name != "user.example" {
				t.Fatalf("wrong attribute selected: %q %q", path, name)
			}
			if buffer == nil {
				return 3, nil
			}
			if calls == 2 {
				return 0, unix.ERANGE
			}
			copy(buffer, "abc")
			return 3, nil
		}
		value, err := getXattrPath(get, "item", "user.example")
		if err != nil || !bytes.Equal(value, []byte("abc")) || calls != 4 {
			t.Fatalf("retried value = %q, calls=%d err=%v", value, calls, err)
		}
	})
	t.Run("repeated size change", func(t *testing.T) {
		calls := 0
		get := func(_, _ string, buffer []byte) (int, error) {
			calls++
			if buffer == nil {
				return 3, nil
			}
			return 2, nil
		}
		if _, err := getXattrPath(get, "item", "user.example"); !errors.Is(err, unix.ERANGE) || calls != 6 {
			t.Fatalf("unstable value: calls=%d err=%v", calls, err)
		}
	})
	t.Run("oversized value", func(t *testing.T) {
		if _, err := getXattrPath(func(string, string, []byte) (int, error) {
			return maxWorkspaceXattrValueBytes + 1, nil
		}, "item", "user.example"); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("oversized value was accepted: %v", err)
		}
	})
	t.Run("read failure", func(t *testing.T) {
		failure := errors.New("attribute unavailable")
		if _, err := getXattrPath(func(string, string, []byte) (int, error) {
			return 0, failure
		}, "item", "user.example"); !errors.Is(err, failure) {
			t.Fatalf("read failure changed: %v", err)
		}
	})
}

func TestLinuxACLAttributesRequireOrderedKnownEntries(t *testing.T) {
	encode := func(attributes []ExtendedAttribute) []byte {
		data, err := json.Marshal(attributes)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	access := ExtendedAttribute{Name: "system.posix_acl_access", Value: []byte{1}}
	defaults := ExtendedAttribute{Name: "system.posix_acl_default", Value: []byte{2}}
	good := &NativeACL{Platform: "linux", Format: "linux-posix-acl-v1", Data: encode([]ExtendedAttribute{access, defaults})}
	if attributes, err := linuxACLAttributes(good); err != nil || !reflect.DeepEqual(attributes, []ExtendedAttribute{access, defaults}) {
		t.Fatalf("valid ACL = %v, %v", attributes, err)
	}
	for index, data := range [][]byte{
		[]byte("bad JSON"), encode(nil), encode([]ExtendedAttribute{defaults, access}),
		encode([]ExtendedAttribute{access, access}), encode([]ExtendedAttribute{{Name: "user.not_acl", Value: []byte{1}}}),
		encode([]ExtendedAttribute{{Name: access.Name, Value: nil}}),
		encode([]ExtendedAttribute{{Name: access.Name, Value: make([]byte, maxWorkspaceXattrValueBytes+1)}}),
	} {
		t.Run(fmt.Sprintf("invalid %d", index), func(t *testing.T) {
			if _, err := linuxACLAttributes(&NativeACL{Platform: "linux", Format: "linux-posix-acl-v1", Data: data}); !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("invalid ACL accepted: %v", err)
			}
		})
	}
	if _, err := linuxACLAttributes(&NativeACL{Platform: "darwin", Format: "linux-posix-acl-v1", Data: good.Data}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("foreign ACL accepted: %v", err)
	}
}
