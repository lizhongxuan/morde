package skillimport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"morde/server/internal/domain"
)

const (
	PreviewTTL           = 10 * time.Minute
	MaxFiles             = 32
	MaxFileBytes   int64 = 512 << 10
	MaxBundleBytes       = 2 << 20
	// MaxEncodedBundleBytes accounts for JSON and base64 expansion of the
	// maximum allowed package while keeping every decode explicitly bounded.
	MaxEncodedBundleBytes = 3 << 20
	MaxSkillFileBytes     = 128 << 10
	MaxPathBytes          = 240
	MaxSkillNameBytes     = 80
	MaxDescriptionBytes   = 240
)

type PreviewID string
type SkillID string
type PreviewState string

const (
	PreviewPending   PreviewState = "pending"
	PreviewConfirmed PreviewState = "confirmed"
	PreviewExpired   PreviewState = "expired"
)

type FileInput struct {
	Path    string
	Content []byte
}

type File struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
}

type FileInfo struct {
	Path   string `json:"path"`
	Size   int64  `json:"size_bytes"`
	SHA256 string `json:"sha256"`
}

type Bundle struct {
	Files       []File
	Name        string
	Description string
}

type Preview struct {
	ID             PreviewID
	OwnerID        string
	IdempotencyKey string
	ManifestSHA256 string
	Files          []FileInfo
	FileCount      int
	TotalBytes     int64
	Ciphertext     []byte
	State          PreviewState
	ExpiresAt      time.Time
	ConfirmKey     string
	SkillID        SkillID
	SkillVersion   int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type Skill struct {
	ID          SkillID
	OwnerID     string
	Version     int64
	Digest      string
	Name        string
	Description string
	Enabled     bool
	Revision    int64
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type VersionContent struct {
	OwnerID     string
	SkillID     SkillID
	Version     int64
	Digest      string
	Ciphertext  []byte
	Name        string
	Description string
	CreatedAt   time.Time
}

type Confirmation struct {
	OwnerID        string
	PreviewID      string
	ManifestSHA256 string
	IdempotencyKey string
	Skill          Skill
	Version        VersionContent
}

var (
	markdownDestinationPattern = regexp.MustCompile(`(?i)!?\[[^\]]*\]\(\s*<?([^\s)>]+)>?`)
	markdownReferencePattern   = regexp.MustCompile(`(?im)^\s*\[[^\]]+\]:\s*<?([^\s>]+)>?`)
	htmlTagPattern             = regexp.MustCompile(`(?is)<\s*([a-z][a-z0-9-]*)\b([^>]*)>`)
	htmlAttributePattern       = regexp.MustCompile(`(?is)\b(src|href|xlink:href|data|srcset|poster|style|srcdoc)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	cssURLPattern              = regexp.MustCompile(`(?is)url\(\s*['"]?([^'"\s)]+)`)
	cssImportPattern           = regexp.MustCompile(`(?is)@import\s+(?:url\(\s*)?['"]([^'"]+)['"]`)
	unsafeHTMLTagPattern       = regexp.MustCompile(`(?i)^(script|iframe|object|embed|base|form|link|meta|style|foreignobject)$`)
	unsafeHTMLAttributePattern = regexp.MustCompile(`(?i)\bon[a-z0-9_-]+\s*=|\b(style|srcdoc)\s*=`)
	unsafeURINamePattern       = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*:`)
)

func NewPreviewID() (PreviewID, error) {
	value, err := domain.NewOperationID()
	if err != nil {
		return "", err
	}
	return PreviewID(value), nil
}

func ValidPreviewID(value string) bool { return domain.ValidOperationID(value) }

func NewSkillID() (SkillID, error) {
	value, err := domain.NewOperationID()
	if err != nil {
		return "", err
	}
	return SkillID("si_" + value[1:]), nil
}

func ValidSkillID(value string) bool {
	if len(value) != len("si_")+7 || !strings.HasPrefix(value, "si_") {
		return false
	}
	for _, char := range value[len("si_"):] {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func ValidDigest(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func ValidateOwner(ownerID string) error {
	if !domain.ValidUserID(ownerID) {
		return domain.InvalidArgument("owner_id", "skill owner is invalid")
	}
	return nil
}

// NormalizePath folds harmless dot and repeated-separator components while
// rejecting absolute paths, traversal, alternate platform separators, and
// control characters. The normalized value is the only path persisted.
func NormalizePath(value string) (string, error) {
	if !utf8.ValidString(value) || value == "" || len(value) > MaxPathBytes || strings.TrimSpace(value) != value ||
		strings.ContainsRune(value, '\x00') || strings.Contains(value, `\`) || strings.HasPrefix(value, "/") ||
		strings.Contains(value, ":") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", errors.New("skill import path is invalid")
	}
	parts := strings.Split(value, "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", errors.New("skill import path escapes its package")
		default:
			clean = append(clean, part)
		}
	}
	if len(clean) == 0 {
		return "", errors.New("skill import path is invalid")
	}
	result := strings.Join(clean, "/")
	if len(result) > MaxPathBytes || path.IsAbs(result) || result == ".." || strings.HasPrefix(result, "../") {
		return "", errors.New("skill import path is invalid")
	}
	return result, nil
}

func NormalizeBundle(inputs []FileInput) (Bundle, []FileInfo, string, int64, error) {
	if len(inputs) == 0 || len(inputs) > MaxFiles {
		return Bundle{}, nil, "", 0, errors.New("skill package file count is outside the allowed range")
	}
	files := make([]File, 0, len(inputs))
	seen := make(map[string]struct{}, len(inputs))
	var total int64
	skillFileCount, rootSkillFileCount := 0, 0
	for _, input := range inputs {
		relativePath, err := NormalizePath(input.Path)
		if err != nil {
			return Bundle{}, nil, "", 0, err
		}
		key := strings.ToLower(relativePath)
		if _, exists := seen[key]; exists {
			return Bundle{}, nil, "", 0, errors.New("skill package contains duplicate normalized paths")
		}
		seen[key] = struct{}{}
		if int64(len(input.Content)) > MaxFileBytes {
			return Bundle{}, nil, "", 0, errors.New("skill package file exceeds the size limit")
		}
		if total > MaxBundleBytes-int64(len(input.Content)) {
			return Bundle{}, nil, "", 0, errors.New("skill package exceeds the total size limit")
		}
		total += int64(len(input.Content))
		if strings.EqualFold(path.Base(relativePath), "SKILL.md") {
			skillFileCount++
		}
		if relativePath == "SKILL.md" {
			rootSkillFileCount++
			if len(input.Content) == 0 || int64(len(input.Content)) > MaxSkillFileBytes {
				return Bundle{}, nil, "", 0, errors.New("SKILL.md exceeds the size limit")
			}
		}
		files = append(files, File{Path: relativePath, Content: append([]byte(nil), input.Content...)})
	}
	if skillFileCount != 1 || rootSkillFileCount != 1 {
		return Bundle{}, nil, "", 0, errors.New("skill package must contain exactly one root SKILL.md")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	if err := validateResourceReferences(files); err != nil {
		return Bundle{}, nil, "", 0, err
	}
	name, description := parseSkillMetadata(files[findFile(files, "SKILL.md")].Content)
	infos := make([]FileInfo, 0, len(files))
	for _, file := range files {
		digest := sha256.Sum256(file.Content)
		infos = append(infos, FileInfo{Path: file.Path, Size: int64(len(file.Content)), SHA256: hex.EncodeToString(digest[:])})
	}
	encoded, err := json.Marshal(files)
	if err != nil {
		return Bundle{}, nil, "", 0, fmt.Errorf("encode skill package manifest: %w", err)
	}
	manifestDigest := sha256.Sum256(encoded)
	return Bundle{Files: files, Name: name, Description: description}, infos, hex.EncodeToString(manifestDigest[:]), total, nil
}

func DecodeBundle(encoded []byte, expectedDigest string) (Bundle, error) {
	if len(encoded) == 0 || len(encoded) > MaxEncodedBundleBytes || !ValidDigest(expectedDigest) {
		return Bundle{}, errors.New("skill package encoding is invalid")
	}
	var files []FileInput
	if err := json.Unmarshal(encoded, &files); err != nil {
		return Bundle{}, errors.New("skill package encoding is invalid")
	}
	bundle, _, digest, _, err := NormalizeBundle(files)
	if err != nil || digest != expectedDigest {
		return Bundle{}, errors.New("skill package digest or contents are invalid")
	}
	return bundle, nil
}

func ValidatePreview(value Preview) error {
	if !ValidPreviewID(string(value.ID)) || ValidateOwner(value.OwnerID) != nil || !domain.ValidOperationID(value.IdempotencyKey) ||
		!ValidDigest(value.ManifestSHA256) || value.FileCount < 1 || value.FileCount > MaxFiles ||
		value.TotalBytes < 1 || value.TotalBytes > MaxBundleBytes ||
		!value.ExpiresAt.After(value.CreatedAt) || value.ExpiresAt.Sub(value.CreatedAt) > PreviewTTL ||
		(value.State != PreviewPending && value.State != PreviewConfirmed && value.State != PreviewExpired) {
		return errors.New("skill import preview is invalid")
	}
	if value.UpdatedAt.IsZero() || value.UpdatedAt.Before(value.CreatedAt) || len(value.Files) != value.FileCount {
		return errors.New("skill import preview file metadata is invalid")
	}
	var fileBytes int64
	skillFileCount, rootSkillFileCount := 0, 0
	previousPath := ""
	seen := make(map[string]struct{}, len(value.Files))
	for _, file := range value.Files {
		normalizedPath, err := NormalizePath(file.Path)
		if err != nil || normalizedPath != file.Path || !ValidDigest(file.SHA256) || file.Size < 0 || file.Size > MaxFileBytes ||
			(previousPath != "" && file.Path <= previousPath) {
			return errors.New("skill import preview file metadata is invalid")
		}
		key := strings.ToLower(file.Path)
		if _, exists := seen[key]; exists {
			return errors.New("skill import preview file metadata contains a duplicate path")
		}
		seen[key] = struct{}{}
		previousPath = file.Path
		if strings.EqualFold(path.Base(file.Path), "SKILL.md") {
			skillFileCount++
		}
		if file.Path == "SKILL.md" {
			rootSkillFileCount++
			if file.Size < 1 || file.Size > MaxSkillFileBytes {
				return errors.New("skill import preview SKILL.md metadata is invalid")
			}
		}
		if fileBytes > MaxBundleBytes-file.Size {
			return errors.New("skill import preview size is invalid")
		}
		fileBytes += file.Size
	}
	if skillFileCount != 1 || rootSkillFileCount != 1 || fileBytes != value.TotalBytes {
		return errors.New("skill import preview file totals are invalid")
	}
	if value.State == PreviewPending && (len(value.Ciphertext) < 28 || value.ConfirmKey != "" || value.SkillID != "" || value.SkillVersion != 0) {
		return errors.New("pending skill import preview has a confirmation result")
	}
	if value.State == PreviewConfirmed && (!domain.ValidOperationID(value.ConfirmKey) || !ValidSkillID(string(value.SkillID)) || value.SkillVersion != 1) {
		return errors.New("confirmed skill import preview has no valid result")
	}
	if value.State == PreviewExpired && (value.ConfirmKey != "" || value.SkillID != "" || value.SkillVersion != 0) {
		return errors.New("expired skill import preview has a confirmation result")
	}
	if value.State != PreviewPending && len(value.Ciphertext) != 0 {
		return errors.New("completed skill import preview retains package content")
	}
	return nil
}

func ValidateSkill(value Skill) error {
	if !ValidSkillID(string(value.ID)) || ValidateOwner(value.OwnerID) != nil || value.Version < 1 || !ValidDigest(value.Digest) ||
		!validMetadata(value.Name, value.Description) || value.Revision < 1 || value.CreatedAt.IsZero() || value.UpdatedAt.IsZero() ||
		value.UpdatedAt.Before(value.CreatedAt) {
		return errors.New("personal skill record is invalid")
	}
	return nil
}

func ValidateVersionContent(value VersionContent) error {
	if ValidateOwner(value.OwnerID) != nil || !ValidSkillID(string(value.SkillID)) || value.Version < 1 ||
		!ValidDigest(value.Digest) || len(value.Ciphertext) < 28 || len(value.Ciphertext) > MaxEncodedBundleBytes ||
		!validMetadata(value.Name, value.Description) || value.CreatedAt.IsZero() {
		return errors.New("personal skill version is invalid")
	}
	return nil
}

func ValidateConfirm(ownerID, previewID, manifestSHA256, idempotencyKey string) error {
	if ValidateOwner(ownerID) != nil || !ValidPreviewID(previewID) || !ValidDigest(manifestSHA256) || !domain.ValidOperationID(idempotencyKey) {
		return domain.InvalidArgument("skill_import_confirmation", "skill import confirmation is invalid")
	}
	return nil
}

func ValidateConfirmation(value Confirmation) error {
	if err := ValidateConfirm(value.OwnerID, value.PreviewID, value.ManifestSHA256, value.IdempotencyKey); err != nil {
		return err
	}
	if value.Skill.ID == "" && value.Version.SkillID == "" {
		return nil
	}
	if ValidateSkill(value.Skill) != nil || ValidateVersionContent(value.Version) != nil ||
		value.Skill.OwnerID != value.OwnerID || value.Version.OwnerID != value.OwnerID ||
		value.Skill.ID != value.Version.SkillID || value.Skill.Version != value.Version.Version ||
		value.Skill.Version != 1 || value.Skill.Digest != value.ManifestSHA256 || value.Version.Digest != value.ManifestSHA256 ||
		value.Skill.Name != value.Version.Name || value.Skill.Description != value.Version.Description || value.Skill.Enabled {
		return errors.New("skill import confirmation content is invalid")
	}
	return nil
}

func ValidateActivation(ownerID, skillID string, expectedRevision int64) error {
	if ValidateOwner(ownerID) != nil || !ValidSkillID(skillID) || expectedRevision < 1 {
		return domain.InvalidArgument("personal_skill", "personal skill activation request is invalid")
	}
	return nil
}

func validMetadata(name, description string) bool {
	return len(name) >= 1 && len(name) <= MaxSkillNameBytes && utf8.ValidString(name) && strings.TrimSpace(name) == name &&
		len(description) <= MaxDescriptionBytes && utf8.ValidString(description) && strings.TrimSpace(description) == description &&
		!strings.ContainsRune(name, '\x00') && !strings.ContainsRune(description, '\x00')
}

func validateResourceReferences(files []File) error {
	available := make(map[string]struct{}, len(files))
	for _, file := range files {
		available[file.Path] = struct{}{}
	}
	for _, file := range files {
		extension := strings.ToLower(path.Ext(file.Path))
		isMarkdown := extension == ".md"
		isMarkup := isMarkdown || extension == ".html" || extension == ".htm" || extension == ".svg"
		isCSS := extension == ".css"
		if !isMarkdown && !isMarkup && !isCSS {
			continue
		}
		if !utf8.Valid(file.Content) {
			return errors.New("skill package text resource is not valid UTF-8")
		}
		text := html.UnescapeString(string(file.Content))
		if isMarkdown {
			for _, matches := range markdownDestinationPattern.FindAllStringSubmatch(text, -1) {
				if err := validateLocalResource(file.Path, matches[1], available); err != nil {
					return err
				}
			}
			for _, matches := range markdownReferencePattern.FindAllStringSubmatch(text, -1) {
				if err := validateLocalResource(file.Path, matches[1], available); err != nil {
					return err
				}
			}
		}
		if isMarkup {
			for _, matches := range htmlTagPattern.FindAllStringSubmatch(text, -1) {
				if unsafeHTMLTagPattern.MatchString(matches[1]) {
					return errors.New("skill package contains an unsafe HTML resource tag")
				}
				if unsafeHTMLAttributePattern.MatchString(matches[2]) {
					return errors.New("skill package contains an unsafe HTML resource attribute")
				}
				for _, attribute := range htmlAttributePattern.FindAllStringSubmatch(matches[2], -1) {
					value := attribute[2]
					if value == "" {
						value = attribute[3]
					}
					if value == "" {
						value = attribute[4]
					}
					if strings.EqualFold(attribute[1], "srcset") {
						for _, candidate := range strings.Split(value, ",") {
							fields := strings.Fields(candidate)
							if len(fields) > 0 {
								if err := validateLocalResource(file.Path, fields[0], available); err != nil {
									return err
								}
							}
						}
						continue
					}
					if err := validateLocalResource(file.Path, value, available); err != nil {
						return err
					}
				}
			}
		}
		if isCSS {
			for _, matches := range cssImportPattern.FindAllStringSubmatch(text, -1) {
				if err := validateLocalResource(file.Path, matches[1], available); err != nil {
					return err
				}
			}
			for _, matches := range cssURLPattern.FindAllStringSubmatch(text, -1) {
				if err := validateLocalResource(file.Path, matches[1], available); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateLocalResource(fromPath, raw string, available map[string]struct{}) error {
	value := strings.TrimSpace(html.UnescapeString(raw))
	if value == "" || strings.HasPrefix(value, "#") {
		return nil
	}
	if strings.ContainsAny(value, "\\\x00\r\n") || strings.HasPrefix(value, "//") || strings.HasPrefix(value, "/") ||
		unsafeURINamePattern.MatchString(value) {
		return errors.New("skill package contains an external or unsafe resource reference")
	}
	if parsed := strings.IndexAny(value, "?#"); parsed >= 0 {
		value = value[:parsed]
	}
	if value == "" {
		return nil
	}
	resolved := path.Clean(path.Join(path.Dir(fromPath), value))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || path.IsAbs(resolved) {
		return errors.New("skill package resource reference escapes its package")
	}
	if _, ok := available[resolved]; !ok {
		return errors.New("skill package references a missing local resource")
	}
	return nil
}

func parseSkillMetadata(content []byte) (string, string) {
	lines := strings.Split(string(content), "\n")
	name, description := "", ""
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for _, line := range lines[1:] {
			if strings.TrimSpace(line) == "---" {
				break
			}
			key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
			if !ok {
				continue
			}
			value = strings.TrimSpace(value)
			if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
				value = value[1 : len(value)-1]
			}
			switch strings.TrimSpace(key) {
			case "name":
				name = value
			case "description":
				description = value
			}
		}
	}
	if name == "" {
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "# ") {
				name = strings.TrimSpace(strings.TrimPrefix(line, "# "))
				break
			}
		}
	}
	name = strings.TrimSpace(name)
	description = strings.TrimSpace(description)
	if !validMetadata(name, description) {
		return "Imported skill", ""
	}
	return name, description
}

func findFile(files []File, name string) int {
	for index := range files {
		if files[index].Path == name {
			return index
		}
	}
	return 0
}
