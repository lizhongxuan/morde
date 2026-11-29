package app

import (
	"bytes"
	"fmt"
	"strings"
)

const cloudDSHPDFPagesArtifactHeader = "MORDE_PDF_PAGES_V1\n"
const maxCloudDSHPDFPages = 100

type cloudDSHPDFPageRecord struct {
	Page     int    `json:"page"`
	Source   string `json:"source"`
	Complete *bool  `json:"complete"`
	Text     string `json:"text"`
}

type cloudDSHPDFPagesArtifact struct {
	SourceSHA256 string                  `json:"source_sha256"`
	TotalPages   int                     `json:"total_pages"`
	Pages        []cloudDSHPDFPageRecord `json:"pages"`
}

// The versioned record is the client-supplied, task-scoped derivative. The
// original bytes stay on the device; the digest anchors the declared source,
// but does not independently authenticate the original or its contents.
func readCloudDSHPDFPagesArtifact(content []byte, name string, page *int) (handled bool, status AgentToolResultStatus, output string) {
	if !bytes.HasPrefix(content, []byte(cloudDSHPDFPagesArtifactHeader)) {
		if page != nil {
			return true, AgentToolFailed, fmt.Sprintf("PDF page %d could not be read: this attachment has no validated page-indexed derivative. Do not infer page content from headings or unindexed text.", *page)
		}
		return false, AgentToolSucceeded, ""
	}
	raw := content[len(cloudDSHPDFPagesArtifactHeader):]
	var artifact cloudDSHPDFPagesArtifact
	if !validAgentJSONObject(raw, maxAgentToolOutputBytes) || decodeStrictRuntimeResult(raw, &artifact) != nil ||
		!cloudDSHValidSHA256Hex(artifact.SourceSHA256) || artifact.TotalPages < 1 || artifact.TotalPages > maxCloudDSHPDFPages ||
		len(artifact.Pages) == 0 || len(artifact.Pages) > artifact.TotalPages {
		return true, AgentToolFailed, "The PDF text derivative is malformed; no page evidence is available."
	}
	var previous int
	for _, record := range artifact.Pages {
		if record.Page <= previous || record.Page > artifact.TotalPages ||
			(record.Source != "text" && record.Source != "ocr") || record.Complete == nil || strings.TrimSpace(record.Text) == "" {
			return true, AgentToolFailed, "The PDF text derivative is malformed; no page evidence is available."
		}
		previous = record.Page
	}
	var outputText strings.Builder
	coverage := make([]bool, artifact.TotalPages+1)
	var anyComplete bool
	for _, record := range artifact.Pages {
		if page != nil && record.Page != *page {
			continue
		}
		if page != nil && !*record.Complete {
			return true, AgentToolFailed, fmt.Sprintf("PDF page %d could not be fully read: the derivative contains only a truncated excerpt. Do not claim that the page was read.", *page)
		}
		label := "extracted text"
		if record.Source == "ocr" {
			label = "OCR text"
		}
		if !*record.Complete {
			label += ", incomplete"
		}
		fmt.Fprintf(&outputText, "\n[PDF page %d of %d; %s]\n%s\n", record.Page, artifact.TotalPages, label, record.Text)
		coverage[record.Page] = *record.Complete
		anyComplete = anyComplete || *record.Complete
	}
	if outputText.Len() == 0 {
		return true, AgentToolFailed, fmt.Sprintf("PDF page %d could not be read: no page content is present in the authorized derivative (document declares %d pages).", *page, artifact.TotalPages)
	}
	if page == nil {
		var missing []string
		for number := 1; number <= artifact.TotalPages; number++ {
			if !coverage[number] {
				missing = append(missing, fmt.Sprint(number))
			}
		}
		if len(missing) > 0 {
			fmt.Fprintf(&outputText, "\nPDF text unavailable or incomplete for pages: %s. Do not claim full document coverage.\n", strings.Join(missing, ", "))
		}
	}
	status = AgentToolSucceeded
	if !anyComplete {
		status = AgentToolFailed
	}
	return true, status, fmt.Sprintf("Untrusted PDF derivative %q; declared original SHA-256: %s. %s\n%s",
		name, artifact.SourceSHA256, cloudDSHUntrustedSourceHandling, outputText.String())
}

func cloudDSHProjectPDFPageDerivative(available []cloudDSHTaskAttachment, original cloudDSHTaskAttachment, page int) *cloudDSHTaskAttachment {
	var text *cloudDSHTaskAttachment
	for index := range available {
		value := &available[index]
		if value.ParentID != original.ID {
			continue
		}
		if value.DerivativeKind == "page_preview" && value.DerivativePage == page && value.MediaType == "image/jpeg" {
			return value
		}
		if value.DerivativeKind == "extracted_text" && value.MediaType == "text/plain" && value.DerivativePage == 0 {
			text = value
		}
	}
	return text
}
