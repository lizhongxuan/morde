package vault

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"morde/server/internal/domain"
)

const (
	MaxNameBytes   = 80
	MaxSecretBytes = 32 << 10
)

type TargetKind string

const (
	TargetHost      TargetKind = "host"
	TargetDevice    TargetKind = "device"
	TargetWorkspace TargetKind = "workspace"
)

type Capability string

const (
	CapabilityComputerObserve  Capability = "computer.observe"
	CapabilityComputerOperate  Capability = "computer.operate"
	CapabilityHostCommand      Capability = "host.command"
	CapabilityWorkspaceRead    Capability = "workspace.read"
	CapabilityWorkspaceWrite   Capability = "workspace.write"
	CapabilityWorkspaceSync    Capability = "workspace.sync"
	CapabilityWorkspaceRestore Capability = "workspace.restore"
)

type Purpose string

const (
	PurposeAPIKey          Purpose = "api_key"
	PurposeAccessToken     Purpose = "access_token"
	PurposeRefreshToken    Purpose = "refresh_token"
	PurposePassword        Purpose = "password"
	PurposeSSHPrivateKey   Purpose = "ssh_private_key"
	PurposeSigningSecret   Purpose = "signing_secret"
	PurposeServiceIdentity Purpose = "service_identity"
)

type Scope struct {
	TargetKind TargetKind `json:"target_kind"`
	TargetID   string     `json:"target_id"`
	Capability Capability `json:"capability"`
	Purpose    Purpose    `json:"purpose"`
}

func (scope Scope) Validate() error {
	var validTarget bool
	switch scope.TargetKind {
	case TargetHost:
		validTarget = domain.ValidHostID(scope.TargetID) && validHostCapability(scope.Capability)
	case TargetDevice:
		validTarget = domain.ValidClientInstallationID(scope.TargetID) && validDeviceCapability(scope.Capability)
	case TargetWorkspace:
		validTarget = domain.ValidWorkspaceID(scope.TargetID) && validWorkspaceCapability(scope.Capability)
	default:
		return errors.New("vault target kind is not supported")
	}
	if !validTarget {
		return errors.New("vault target identity or capability is not supported")
	}
	switch scope.Purpose {
	case PurposeAPIKey, PurposeAccessToken, PurposeRefreshToken, PurposePassword,
		PurposeSSHPrivateKey, PurposeSigningSecret, PurposeServiceIdentity:
		return nil
	default:
		return errors.New("vault secret purpose is not supported")
	}
}

func validHostCapability(value Capability) bool {
	switch value {
	case CapabilityComputerObserve, CapabilityComputerOperate, CapabilityHostCommand,
		CapabilityWorkspaceRead, CapabilityWorkspaceWrite, CapabilityWorkspaceRestore:
		return true
	default:
		return false
	}
}

func validDeviceCapability(value Capability) bool {
	switch value {
	case CapabilityComputerObserve, CapabilityComputerOperate, CapabilityWorkspaceSync:
		return true
	default:
		return false
	}
}

func validWorkspaceCapability(value Capability) bool {
	switch value {
	case CapabilityWorkspaceRead, CapabilityWorkspaceWrite, CapabilityWorkspaceRestore:
		return true
	default:
		return false
	}
}

type Status string

const (
	StatusActive  Status = "active"
	StatusRevoked Status = "revoked"
)

type Metadata struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Scope     Scope      `json:"scope"`
	Version   int64      `json:"version"`
	Status    Status     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

func NewID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var id [8]byte
	id[0] = 'v'
	max := big.NewInt(int64(len(alphabet)))
	for index := 1; index < len(id); index++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("generate vault secret ID: %w", err)
		}
		id[index] = alphabet[n.Int64()]
	}
	return string(id[:]), nil
}

func ValidID(id string) bool {
	if len(id) != 8 || id[0] != 'v' {
		return false
	}
	for index := 1; index < len(id); index++ {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789", rune(id[index])) {
			return false
		}
	}
	return true
}

func ValidateName(name string) error {
	if !utf8.ValidString(name) || strings.TrimSpace(name) == "" || len(name) > MaxNameBytes ||
		strings.TrimSpace(name) != name || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return errors.New("vault secret name is invalid")
	}
	return nil
}

func ValidateValue(value []byte) error {
	if len(value) == 0 || len(value) > MaxSecretBytes {
		return errors.New("vault secret value is empty or exceeds its limit")
	}
	return nil
}
