package eventtrigger

import (
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"morde/server/internal/domain"
)

type ID string

type Action string

type EventTriggerProtocol string

const (
	ActionCreateTask Action = "create_task"
	ActionWakeWait   Action = "wake_wait"
	ActionPostOnly   Action = "post_only"
)

const (
	EventTriggerProtocolUnconfigured EventTriggerProtocol = "unconfigured"
	EventTriggerProtocolGeneric      EventTriggerProtocol = "generic"
	EventTriggerProtocolGitHub       EventTriggerProtocol = "github"
)

func (protocol EventTriggerProtocol) Valid() bool {
	switch protocol {
	case EventTriggerProtocolGeneric, EventTriggerProtocolGitHub:
		return true
	default:
		return false
	}
}

var eventTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_.:-]{0,95}$`)
var taskEventTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
var capabilityPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,127}$`)

// NewID returns an opaque ID that is safe to use as a webhook source identity.
func NewID() (ID, error) {
	value, err := domain.NewOperationID()
	if err != nil {
		return "", err
	}
	return ID("e" + value[1:]), nil
}

func ValidID(value string) bool {
	if len(value) != 8 || value[0] != 'e' {
		return false
	}
	for i := 1; i < len(value); i++ {
		if (value[i] < 'a' || value[i] > 'z') && (value[i] < '0' || value[i] > '9') {
			return false
		}
	}
	return true
}

// Trigger contains only non-secret configuration metadata.
type Trigger struct {
	ID                   ID
	OwnerID              string
	Name                 string
	TargetConversationID string
	Protocol             EventTriggerProtocol
	EventTypes           []string
	Action               Action
	ActionEventType      string
	Instruction          string
	AllowedTools         []string
	ResourceIDs          []string
	// AuthorizationTokenID is the owner session credential that last authorized
	// this trigger. It is persisted for background Task creation and is never
	// returned by the management API.
	AuthorizationTokenID string `json:"-"`
	Enabled              bool
	Revision             int64
	SecretVersion        int64
	HasSecret            bool
	ExpiresAt            *time.Time
	DeletedAt            *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

func (value Trigger) Normalize() (Trigger, error) {
	value.Name = strings.TrimSpace(value.Name)
	value.Instruction = strings.TrimSpace(value.Instruction)
	deleted := value.DeletedAt != nil
	protocolValid := value.Protocol.Valid() || value.Protocol == EventTriggerProtocolUnconfigured &&
		!value.Enabled && !value.HasSecret && value.SecretVersion == 0
	if !ValidID(string(value.ID)) || !domain.ValidUserID(value.OwnerID) ||
		(value.AuthorizationTokenID != "" && !domain.ValidTokenID(value.AuthorizationTokenID)) || len(value.Name) == 0 || len(value.Name) > 80 ||
		strings.IndexFunc(value.Name, unicode.IsControl) >= 0 || !domain.ValidConversationID(value.TargetConversationID) || value.Revision < 1 ||
		!protocolValid ||
		(deleted && (value.Enabled || value.SecretVersion != 0 || value.HasSecret)) ||
		(!deleted && value.HasSecret && value.SecretVersion < 1) || (!value.HasSecret && (value.Enabled || value.SecretVersion != 0)) ||
		(value.Action != ActionCreateTask && value.Action != ActionWakeWait && value.Action != ActionPostOnly) {
		return Trigger{}, errors.New("event trigger fields are invalid")
	}
	if len(value.EventTypes) < 1 || len(value.EventTypes) > 32 {
		return Trigger{}, errors.New("event trigger event types are invalid")
	}
	var err error
	if value.EventTypes, err = normalizeStringSet(value.EventTypes, eventTypePattern, 96); err != nil {
		return Trigger{}, errors.New("event trigger event types are invalid")
	}
	if value.Protocol == EventTriggerProtocolGitHub &&
		(len(value.EventTypes) != 1 || value.EventTypes[0] != "repository_dispatch") {
		return Trigger{}, errors.New("GitHub event triggers support repository_dispatch only")
	}
	if value.Action == ActionWakeWait {
		if !taskEventTypePattern.MatchString(value.ActionEventType) {
			return Trigger{}, errors.New("event trigger wait event type is invalid")
		}
	} else if value.ActionEventType != "" {
		return Trigger{}, errors.New("event trigger wait event type is unexpected")
	}
	if len(value.Instruction) == 0 || len(value.Instruction) > 8000 || !utf8.ValidString(value.Instruction) || strings.ContainsRune(value.Instruction, '\x00') {
		return Trigger{}, errors.New("event trigger instruction is invalid")
	}
	if strings.IndexFunc(value.Instruction, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' }) >= 0 {
		return Trigger{}, errors.New("event trigger instruction contains control characters")
	}
	if len(value.AllowedTools) > 64 || len(value.ResourceIDs) > 64 {
		return Trigger{}, errors.New("event trigger authorization scope is too large")
	}
	if value.AllowedTools, err = normalizeStringSet(value.AllowedTools, capabilityPattern, 128); err != nil {
		return Trigger{}, errors.New("event trigger tool scope is invalid")
	}
	if value.ResourceIDs, err = normalizeStringSet(value.ResourceIDs, capabilityPattern, 128); err != nil {
		return Trigger{}, errors.New("event trigger resource scope is invalid")
	}
	if value.ExpiresAt != nil {
		at := value.ExpiresAt.UTC()
		value.ExpiresAt = &at
	}
	if value.DeletedAt != nil {
		at := value.DeletedAt.UTC()
		value.DeletedAt = &at
		if value.Enabled || value.HasSecret {
			return Trigger{}, errors.New("deleted event trigger cannot be enabled or retain a secret")
		}
	}
	if !value.CreatedAt.IsZero() {
		value.CreatedAt = value.CreatedAt.UTC()
	}
	if !value.UpdatedAt.IsZero() {
		value.UpdatedAt = value.UpdatedAt.UTC()
	}
	return value, nil
}

func normalizeStringSet(values []string, pattern *regexp.Regexp, maxLength int) ([]string, error) {
	result := append([]string{}, values...)
	for _, value := range result {
		if len(value) == 0 || len(value) > maxLength || strings.TrimSpace(value) != value || !pattern.MatchString(value) {
			return nil, errors.New("value is invalid")
		}
	}
	sort.Strings(result)
	for i := 1; i < len(result); i++ {
		if result[i-1] == result[i] {
			return nil, errors.New("value is duplicated")
		}
	}
	return result, nil
}
