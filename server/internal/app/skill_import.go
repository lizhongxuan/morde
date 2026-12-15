package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/skillimport"
)

type SkillImportAttachmentReader interface {
	OpenPersonalAttachment(context.Context, identity.Principal, string) (io.ReadCloser, personal.AttachmentMetadata, error)
}

type SkillImportStore interface {
	CreateSkillImportPreview(context.Context, skillimport.Preview) (skillimport.Preview, bool, error)
	GetSkillImportPreview(context.Context, string, string) (skillimport.Preview, error)
	CommitSkillImport(context.Context, skillimport.Confirmation) (skillimport.Skill, bool, error)
	ListSkillImports(context.Context, string) ([]skillimport.Skill, error)
	ListActiveSkillImports(context.Context, string) ([]skillimport.Skill, error)
	GetActiveSkillImportContent(context.Context, string, string, int64) (skillimport.VersionContent, error)
	SetSkillImportEnabled(context.Context, string, string, int64, bool) (skillimport.Skill, error)
}

type SkillImportFileSelection struct {
	Path         string
	AttachmentID string
}

type SkillImportPreviewCommand struct {
	IdempotencyKey string
	Files          []SkillImportFileSelection
}

type SkillImportPreviewView struct {
	PreviewID      string
	ManifestSHA256 string
	Files          []skillimport.FileInfo
	FileCount      int
	TotalBytes     int64
	ExpiresAt      time.Time
	State          skillimport.PreviewState
	Replay         bool
}

type SkillImportConfirmCommand struct {
	PreviewID      string
	ManifestSHA256 string
	IdempotencyKey string
}

type SkillImportView struct {
	SkillID     string
	Version     int64
	Digest      string
	Name        string
	Description string
	Enabled     bool
	Revision    int64
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Replay      bool
}

type SkillImportService struct {
	store       SkillImportStore
	attachments SkillImportAttachmentReader
	sealer      *Sealer
	now         func() time.Time
}

func NewSkillImportService(store SkillImportStore, attachments SkillImportAttachmentReader, sealer *Sealer) (*SkillImportService, error) {
	if store == nil || attachments == nil || sealer == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "personal skill import dependencies are required")
	}
	return &SkillImportService{store: store, attachments: attachments, sealer: sealer, now: time.Now}, nil
}

func (s *SkillImportService) Preview(ctx context.Context, principal identity.Principal,
	command SkillImportPreviewCommand) (SkillImportPreviewView, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return SkillImportPreviewView{}, err
	}
	if ctx == nil || ctx.Err() != nil || !domain.ValidOperationID(command.IdempotencyKey) ||
		len(command.Files) == 0 || len(command.Files) > skillimport.MaxFiles {
		return SkillImportPreviewView{}, domain.InvalidArgument("skill_import_preview", "skill import preview request is invalid")
	}
	paths := make([]string, len(command.Files))
	seen := make(map[string]struct{}, len(command.Files))
	for index, selection := range command.Files {
		normalized, err := skillimport.NormalizePath(selection.Path)
		if err != nil || !personal.ValidPersonalAttachmentID(selection.AttachmentID) {
			return SkillImportPreviewView{}, domain.InvalidArgument("files", "skill import file selection is invalid")
		}
		key := strings.ToLower(normalized)
		if _, exists := seen[key]; exists {
			return SkillImportPreviewView{}, domain.InvalidArgument("files", "skill import file paths must be unique")
		}
		seen[key] = struct{}{}
		paths[index] = normalized
	}

	inputs := make([]skillimport.FileInput, 0, len(command.Files))
	defer func() { clearSkillInputs(inputs) }()
	var totalBytes int64
	for index, selection := range command.Files {
		reader, metadata, err := s.attachments.OpenPersonalAttachment(ctx, principal, selection.AttachmentID)
		if err != nil {
			return SkillImportPreviewView{}, err
		}
		if reader == nil {
			return SkillImportPreviewView{}, domain.NewError(domain.CodeInvalidState, "personal Skill attachment reader is unavailable")
		}
		if metadata.AttachmentID != selection.AttachmentID || metadata.ObjectType != personal.ObjectTypeLibraryItem ||
			personal.ValidateAttachmentMetadata(metadata) != nil {
			_ = reader.Close()
			return SkillImportPreviewView{}, domain.NewError(domain.CodeInvalidState, "personal Skill attachment metadata is invalid")
		}
		if metadata.SizeBytes > skillimport.MaxFileBytes || totalBytes > skillimport.MaxBundleBytes-metadata.SizeBytes {
			_ = reader.Close()
			return SkillImportPreviewView{}, domain.NewError(domain.CodeRequestTooLarge, "skill package exceeds the import size limits")
		}
		content, readErr := io.ReadAll(io.LimitReader(reader, skillimport.MaxFileBytes+1))
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil {
			clear(content)
			return SkillImportPreviewView{}, fmt.Errorf("read personal Skill attachment: %w", firstError(readErr, closeErr))
		}
		if int64(len(content)) != metadata.SizeBytes || int64(len(content)) > skillimport.MaxFileBytes ||
			!matchesAttachmentDigest(content, metadata.SHA256) {
			clear(content)
			return SkillImportPreviewView{}, domain.NewError(domain.CodeInvalidState, "personal Skill attachment content does not match its stored metadata")
		}
		totalBytes += int64(len(content))
		inputs = append(inputs, skillimport.FileInput{Path: paths[index], Content: content})
	}
	bundle, files, digest, totalBytes, err := skillimport.NormalizeBundle(inputs)
	if err != nil {
		return SkillImportPreviewView{}, domain.InvalidArgument("files", "skill package contents are invalid")
	}
	defer clearSkillBundle(bundle)
	encoded, err := json.Marshal(bundle.Files)
	if err != nil {
		return SkillImportPreviewView{}, fmt.Errorf("encode personal Skill package: %w", err)
	}
	previewID, err := skillimport.NewPreviewID()
	if err != nil {
		return SkillImportPreviewView{}, fmt.Errorf("generate personal Skill preview ID: %w", err)
	}
	now := s.now().UTC()
	ciphertext, err := s.sealer.SealWithAAD(encoded, skillImportPreviewAAD(principal.UserID, string(previewID), digest))
	clear(encoded)
	if err != nil {
		return SkillImportPreviewView{}, fmt.Errorf("seal personal Skill preview: %w", err)
	}
	preview := skillimport.Preview{
		ID: previewID, OwnerID: principal.UserID, IdempotencyKey: command.IdempotencyKey,
		ManifestSHA256: digest, Files: files, FileCount: len(files), TotalBytes: totalBytes,
		Ciphertext: ciphertext, State: skillimport.PreviewPending, ExpiresAt: now.Add(skillimport.PreviewTTL),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := skillimport.ValidatePreview(preview); err != nil {
		return SkillImportPreviewView{}, domain.NewError(domain.CodeInternal, "personal Skill preview is invalid")
	}
	created, replay, err := s.store.CreateSkillImportPreview(ctx, preview)
	if err != nil {
		return SkillImportPreviewView{}, err
	}
	if skillimport.ValidatePreview(created) != nil || created.OwnerID != principal.UserID || created.IdempotencyKey != command.IdempotencyKey ||
		created.ManifestSHA256 != digest || !sameSkillFileInfo(created.Files, files) {
		return SkillImportPreviewView{}, domain.NewError(domain.CodeInternal, "stored personal Skill preview is invalid")
	}
	return skillImportPreviewView(created, replay), nil
}

func (s *SkillImportService) Confirm(ctx context.Context, principal identity.Principal,
	command SkillImportConfirmCommand) (SkillImportView, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return SkillImportView{}, err
	}
	if ctx == nil || ctx.Err() != nil || skillimport.ValidateConfirm(principal.UserID, command.PreviewID,
		command.ManifestSHA256, command.IdempotencyKey) != nil {
		return SkillImportView{}, domain.InvalidArgument("skill_import_confirmation", "skill import confirmation is invalid")
	}
	preview, err := s.store.GetSkillImportPreview(ctx, principal.UserID, command.PreviewID)
	if err != nil {
		return SkillImportView{}, err
	}
	if skillimport.ValidatePreview(preview) != nil || preview.OwnerID != principal.UserID ||
		preview.ManifestSHA256 != command.ManifestSHA256 {
		return SkillImportView{}, domain.NewError(domain.CodeConflict, "personal Skill preview changed or does not match")
	}
	if preview.State == skillimport.PreviewExpired {
		return SkillImportView{}, domain.NewError(domain.CodeTransferExpired, "personal Skill preview has expired")
	}
	confirmation := skillimport.Confirmation{
		OwnerID: principal.UserID, PreviewID: command.PreviewID,
		ManifestSHA256: command.ManifestSHA256, IdempotencyKey: command.IdempotencyKey,
	}
	if preview.State == skillimport.PreviewPending {
		bundle, plain, err := s.openPreviewBundle(preview)
		if err != nil {
			return SkillImportView{}, err
		}
		defer clear(plain)
		defer clearSkillBundle(bundle)
		encoded, err := json.Marshal(bundle.Files)
		if err != nil {
			return SkillImportView{}, fmt.Errorf("encode personal Skill version: %w", err)
		}
		skillID, err := skillimport.NewSkillID()
		if err != nil {
			clear(encoded)
			return SkillImportView{}, fmt.Errorf("generate personal Skill ID: %w", err)
		}
		now := s.now().UTC()
		ciphertext, err := s.sealer.SealWithAAD(encoded, skillImportVersionAAD(principal.UserID, string(skillID), 1, preview.ManifestSHA256))
		clear(encoded)
		if err != nil {
			return SkillImportView{}, fmt.Errorf("seal personal Skill version: %w", err)
		}
		skill := skillimport.Skill{
			ID: skillID, OwnerID: principal.UserID, Version: 1, Digest: preview.ManifestSHA256,
			Name: bundle.Name, Description: bundle.Description, Enabled: false, Revision: 1, CreatedAt: now, UpdatedAt: now,
		}
		version := skillimport.VersionContent{
			OwnerID: principal.UserID, SkillID: skillID, Version: 1, Digest: preview.ManifestSHA256,
			Ciphertext: ciphertext, Name: bundle.Name, Description: bundle.Description, CreatedAt: now,
		}
		if skillimport.ValidateSkill(skill) != nil || skillimport.ValidateVersionContent(version) != nil {
			return SkillImportView{}, domain.NewError(domain.CodeInternal, "personal Skill version is invalid")
		}
		confirmation.Skill = skill
		confirmation.Version = version
	}
	result, replay, err := s.store.CommitSkillImport(ctx, confirmation)
	if err != nil {
		return SkillImportView{}, err
	}
	if skillimport.ValidateSkill(result) != nil || result.OwnerID != principal.UserID || (result.Enabled && !replay) {
		return SkillImportView{}, domain.NewError(domain.CodeInternal, "personal Skill import result is invalid")
	}
	return skillImportView(result, replay), nil
}

func (s *SkillImportService) ListActive(ctx context.Context, principal identity.Principal) ([]SkillImportView, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return nil, err
	}
	if ctx == nil || ctx.Err() != nil {
		return nil, domain.InvalidArgument("personal_skill", "active personal Skill request is invalid")
	}
	values, err := s.store.ListActiveSkillImports(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	results := make([]SkillImportView, 0, len(values))
	for _, value := range values {
		if skillimport.ValidateSkill(value) != nil || value.OwnerID != principal.UserID || !value.Enabled {
			return nil, domain.NewError(domain.CodeInternal, "stored active personal Skill is invalid")
		}
		results = append(results, skillImportView(value, false))
	}
	return results, nil
}

// List returns owner-scoped Skill metadata for management. It includes
// disabled Skills and never returns package contents.
func (s *SkillImportService) List(ctx context.Context, principal identity.Principal) ([]SkillImportView, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return nil, err
	}
	if ctx == nil || ctx.Err() != nil {
		return nil, domain.InvalidArgument("personal_skill", "personal Skill list request is invalid")
	}
	values, err := s.store.ListSkillImports(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	results := make([]SkillImportView, 0, len(values))
	for _, value := range values {
		if skillimport.ValidateSkill(value) != nil || value.OwnerID != principal.UserID {
			return nil, domain.NewError(domain.CodeInternal, "stored personal Skill metadata is invalid")
		}
		results = append(results, skillImportView(value, false))
	}
	return results, nil
}

// ReadActive returns the exact active version identified by the caller. It
// never resolves aliases to a newer version and does not grant tool rights.
func (s *SkillImportService) ReadActive(ctx context.Context, principal identity.Principal,
	skillID string, version int64, expectedDigest string) (skillimport.Bundle, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return skillimport.Bundle{}, err
	}
	if ctx == nil || ctx.Err() != nil || !skillimport.ValidSkillID(skillID) || version < 1 || !skillimport.ValidDigest(expectedDigest) {
		return skillimport.Bundle{}, domain.InvalidArgument("personal_skill", "personal Skill version request is invalid")
	}
	content, err := s.store.GetActiveSkillImportContent(ctx, principal.UserID, skillID, version)
	if err != nil {
		return skillimport.Bundle{}, err
	}
	if skillimport.ValidateVersionContent(content) != nil || content.OwnerID != principal.UserID ||
		string(content.SkillID) != skillID || content.Version != version || content.Digest != expectedDigest {
		return skillimport.Bundle{}, domain.NewError(domain.CodeConflict, "personal Skill version changed or is no longer active")
	}
	plain, err := s.sealer.OpenWithAAD(content.Ciphertext, skillImportVersionAAD(principal.UserID, skillID, version, content.Digest))
	if err != nil {
		return skillimport.Bundle{}, domain.NewError(domain.CodeInvalidState, "personal Skill version authentication failed")
	}
	defer clear(plain)
	bundle, err := skillimport.DecodeBundle(plain, content.Digest)
	if err != nil || bundle.Name != content.Name || bundle.Description != content.Description {
		return skillimport.Bundle{}, domain.NewError(domain.CodeInvalidState, "personal Skill version contents are invalid")
	}
	return bundle, nil
}

func (s *SkillImportService) SetEnabled(ctx context.Context, principal identity.Principal,
	skillID string, expectedRevision int64, enabled bool) (SkillImportView, error) {
	if err := validateSkillImportPrincipal(principal); err != nil {
		return SkillImportView{}, err
	}
	if ctx == nil || ctx.Err() != nil || skillimport.ValidateActivation(principal.UserID, skillID, expectedRevision) != nil {
		return SkillImportView{}, domain.InvalidArgument("personal_skill", "personal Skill activation request is invalid")
	}
	result, err := s.store.SetSkillImportEnabled(ctx, principal.UserID, skillID, expectedRevision, enabled)
	if err != nil {
		return SkillImportView{}, err
	}
	if skillimport.ValidateSkill(result) != nil || result.OwnerID != principal.UserID || result.Enabled != enabled {
		return SkillImportView{}, domain.NewError(domain.CodeInternal, "personal Skill activation result is invalid")
	}
	return skillImportView(result, false), nil
}

func (s *SkillImportService) openPreviewBundle(preview skillimport.Preview) (skillimport.Bundle, []byte, error) {
	plain, err := s.sealer.OpenWithAAD(preview.Ciphertext,
		skillImportPreviewAAD(preview.OwnerID, string(preview.ID), preview.ManifestSHA256))
	if err != nil {
		return skillimport.Bundle{}, nil, domain.NewError(domain.CodeInvalidState, "personal Skill preview authentication failed")
	}
	bundle, err := skillimport.DecodeBundle(plain, preview.ManifestSHA256)
	if err != nil {
		clear(plain)
		return skillimport.Bundle{}, nil, domain.NewError(domain.CodeInvalidState, "personal Skill preview contents are invalid")
	}
	if !matchesSkillBundleManifest(bundle, preview.Files, preview.TotalBytes) || bundle.Name == "" {
		clear(plain)
		return skillimport.Bundle{}, nil, domain.NewError(domain.CodeInvalidState, "personal Skill preview manifest changed")
	}
	return bundle, plain, nil
}

func validateSkillImportPrincipal(principal identity.Principal) error {
	if principal.Kind != identity.KindSession && principal.Kind != identity.KindClient {
		return domain.NewError(domain.CodeForbidden, "personal Skill import requires a user session")
	}
	if err := validatePrincipal(principal); err != nil {
		return err
	}
	return nil
}

func matchesAttachmentDigest(content []byte, expected string) bool {
	if !skillimport.ValidDigest(expected) {
		return false
	}
	want, err := hex.DecodeString(expected)
	if err != nil {
		return false
	}
	actual := sha256.Sum256(content)
	return subtle.ConstantTimeCompare(actual[:], want) == 1
}

func sameSkillFileInfo(a, b []skillimport.FileInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

func matchesSkillBundleManifest(bundle skillimport.Bundle, expected []skillimport.FileInfo, expectedTotal int64) bool {
	if len(bundle.Files) == 0 || len(bundle.Files) != len(expected) || expectedTotal < 1 || expectedTotal > skillimport.MaxBundleBytes {
		return false
	}
	var total int64
	for index, file := range bundle.Files {
		info := expected[index]
		if file.Path != info.Path || int64(len(file.Content)) != info.Size ||
			!matchesAttachmentDigest(file.Content, info.SHA256) || total > skillimport.MaxBundleBytes-int64(len(file.Content)) {
			return false
		}
		total += int64(len(file.Content))
	}
	return total == expectedTotal
}

func skillImportPreviewView(value skillimport.Preview, replay bool) SkillImportPreviewView {
	return SkillImportPreviewView{PreviewID: string(value.ID), ManifestSHA256: value.ManifestSHA256,
		Files: append([]skillimport.FileInfo(nil), value.Files...), FileCount: value.FileCount,
		TotalBytes: value.TotalBytes, ExpiresAt: value.ExpiresAt, State: value.State, Replay: replay}
}

func skillImportView(value skillimport.Skill, replay bool) SkillImportView {
	return SkillImportView{SkillID: string(value.ID), Version: value.Version, Digest: value.Digest,
		Name: value.Name, Description: value.Description, Enabled: value.Enabled, Revision: value.Revision,
		CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt, Replay: replay}
}

func skillImportPreviewAAD(ownerID, previewID, digest string) []byte {
	return []byte("morde/personal-skill-import-preview/v1\n" + ownerID + "\n" + previewID + "\n" + digest)
}

func skillImportVersionAAD(ownerID, skillID string, version int64, digest string) []byte {
	return []byte(fmt.Sprintf("morde/personal-skill-version/v1\n%s\n%s\n%d\n%s", ownerID, skillID, version, digest))
}

func clearSkillInputs(inputs []skillimport.FileInput) {
	for index := range inputs {
		clear(inputs[index].Content)
	}
}

func clearSkillBundle(bundle skillimport.Bundle) {
	for index := range bundle.Files {
		clear(bundle.Files[index].Content)
	}
}

func firstError(primary, secondary error) error {
	if primary != nil {
		return primary
	}
	return secondary
}
