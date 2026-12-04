package contract

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
)

// TrustedGoEnvironmentEntry is one fixed setting in the Go test runner contract.
type TrustedGoEnvironmentEntry struct {
	Name  string
	Value string
}

const TrustedGoTelemetryMode = "off\n"

// TrustedGoEnvironment returns a fresh copy of the versioned runner settings.
// PWD is a template because the authorized Task Workspace is bound separately.
func TrustedGoEnvironment() []TrustedGoEnvironmentEntry {
	return []TrustedGoEnvironmentEntry{
		{Name: "HOME", Value: "/home/gem"},
		{Name: "XDG_CONFIG_HOME", Value: "/home/gem/.config"},
		{Name: "USER", Value: "gem"},
		{Name: "LOGNAME", Value: "gem"},
		{Name: "SHELL", Value: "/bin/bash"},
		{Name: "PATH", Value: "/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin"},
		{Name: "LANG", Value: "C.UTF-8"},
		{Name: "TERM", Value: "xterm-256color"},
		{Name: "TZ", Value: "Asia/Shanghai"},
		{Name: "TMPDIR", Value: "/tmp"},
		{Name: "PWD", Value: "<workspace-cwd>"},
		{Name: "GOENV", Value: "off"},
		{Name: "GOWORK", Value: "off"},
		{Name: "GOTOOLCHAIN", Value: "local"},
		{Name: "GOPROXY", Value: "off"},
		{Name: "GOSUMDB", Value: "off"},
		{Name: "GOCACHE", Value: "/tmp/morde-go-build-cache"},
		{Name: "GOPATH", Value: "/tmp/morde-go-path"},
		{Name: "GOMODCACHE", Value: "/tmp/morde-go-path/pkg/mod"},
	}
}

// TrustedGoEnvironmentSHA256 identifies the configured environment contract,
// not an immutable machine image or dependency snapshot.
func TrustedGoEnvironmentSHA256() string {
	digest := sha256.New()
	writeTrustedGoField(digest, 'v', "morde.trusted-go-environment.v1")
	for _, entry := range TrustedGoEnvironment() {
		writeTrustedGoField(digest, 'n', entry.Name)
		writeTrustedGoField(digest, 'v', entry.Value)
	}
	writeTrustedGoField(digest, 't', TrustedGoTelemetryMode)
	return hex.EncodeToString(digest.Sum(nil))
}

// TrustedGoToolchainSHA256 identifies a reported version string, not binaries.
func TrustedGoToolchainSHA256(version string) string {
	digest := sha256.Sum256([]byte("morde.trusted-go-toolchain.v1\x00" + version))
	return hex.EncodeToString(digest[:])
}

func writeTrustedGoField(digest hash.Hash, field byte, value string) {
	_, _ = digest.Write([]byte{field})
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = digest.Write(size[:])
	_, _ = digest.Write([]byte(value))
}
