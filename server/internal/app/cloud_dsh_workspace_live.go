package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func (t *cloudDSHWorkspaceTools) validateLiveRevision(ctx context.Context, current task.Task, revision int64) error {
	if !cloudDSHWorkspaceToolsEligible(current) || revision < *current.InputRevision || current.WorkspaceCheckpointRevision == nil || revision > *current.WorkspaceCheckpointRevision {
		return domain.NewError(domain.CodeWorkspaceConflict, "requested Workspace checkpoint is outside this task")
	}
	value, err := t.workspaces.store.GetWorkspace(ctx, current.WorkspaceID)
	if err != nil {
		return err
	}
	if value.OwnerID != taskWorkspaceOwner(current) || value.State != workspace.StateReady || value.DeletedAt != nil || revision > value.Revision {
		return domain.NewError(domain.CodeNotFound, "Workspace not found")
	}
	return nil
}

func (t *cloudDSHWorkspaceTools) listLive(ctx context.Context, current task.Task, arguments cloudDSHWorkspaceListArguments) (AgentToolResult, error) {
	if err := t.validateLiveRevision(ctx, current, arguments.ExpectedRevision); err != nil {
		return cloudDSHWorkspaceFailure(err), nil
	}
	entries := make([]cloudDSHWorkspaceListEntry, 0)
	var walk func(string) error
	walk = func(relative string) error {
		values, err := t.workspaces.currentDirectory.ReadDirectory(taskWorkspaceOwner(current), current.WorkspaceID, relative)
		if err != nil {
			return domain.NewError(domain.CodeWorkspaceUnavailable, "live Workspace directory could not be read")
		}
		for _, value := range values {
			entryPath := value.Name
			if relative != "" {
				entryPath = relative + "/" + value.Name
			}
			if !cloudDSHWorkspacePathIsSensitive(entryPath) && workspacePathWithinPrefix(entryPath, arguments.Prefix) && entryPath > arguments.AfterPath {
				entries = append(entries, cloudDSHWorkspaceListEntry{Path: entryPath, Kind: value.Kind, SizeBytes: value.SizeBytes})
			}
			if value.Kind == "directory" && (arguments.Prefix == "" || workspacePathWithinPrefix(entryPath, arguments.Prefix) || strings.HasPrefix(arguments.Prefix, entryPath+"/")) {
				if err := walk(entryPath); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(""); err != nil {
		return cloudDSHWorkspaceFailure(err), nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	limit := min(arguments.Limit, cloudDSHWorkspaceListMaxItems)
	if limit < 1 {
		limit = 1
	}
	output := cloudDSHWorkspaceListOutput{WorkspaceID: current.WorkspaceID, Revision: arguments.ExpectedRevision,
		Entries: append([]cloudDSHWorkspaceListEntry(nil), entries[:min(limit, len(entries))]...)}
	if len(entries) > limit {
		output.NextAfterPath = entries[limit-1].Path
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return AgentToolResult{}, err
	}
	if len(encoded) > maxAgentToolOutputBytes {
		return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "Workspace list output exceeds the task limit")
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: string(encoded)}, nil
}

func (t *cloudDSHWorkspaceTools) readLive(ctx context.Context, current task.Task, arguments cloudDSHWorkspaceReadArguments) (AgentToolResult, error) {
	if err := t.validateLiveRevision(ctx, current, arguments.ExpectedRevision); err != nil {
		return cloudDSHWorkspaceFailure(err), nil
	}
	file, info, err := t.workspaces.currentDirectory.OpenRegularFile(taskWorkspaceOwner(current), current.WorkspaceID, arguments.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeNotFound, "Workspace file not found")), nil
		}
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeWorkspaceUnavailable, "live Workspace file could not be opened")), nil
	}
	defer func() { _ = file.Close() }()
	if info.Size() < 0 || info.Size() > cloudDSHWorkspaceReadMaxBytes {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeRequestTooLarge, "Workspace file exceeds the read limit")), nil
	}
	content, err := io.ReadAll(io.LimitReader(file, cloudDSHWorkspaceReadMaxBytes+1))
	if err != nil {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeWorkspaceUnavailable, "live Workspace file could not be read")), nil
	}
	if int64(len(content)) > cloudDSHWorkspaceReadMaxBytes {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeRequestTooLarge, "Workspace file exceeds the read limit")), nil
	}
	if !utf8.Valid(content) {
		return AgentToolResult{}, domain.NewError(domain.CodeWorkspaceConflict, "Workspace file is not valid UTF-8 text")
	}
	digest := sha256.Sum256(content)
	encoded, err := json.Marshal(cloudDSHWorkspaceReadOutput{WorkspaceID: current.WorkspaceID, Revision: arguments.ExpectedRevision,
		SourceMode: cloudDSHWorkspaceSourceModeLiveDirectory, Path: arguments.Path, SizeBytes: int64(len(content)),
		SHA256: hex.EncodeToString(digest[:]), Content: string(content)})
	if err != nil {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: string(encoded)}, nil
}

func (t *cloudDSHWorkspaceTools) readRangeLive(ctx context.Context, current task.Task, arguments cloudDSHWorkspaceReadRangeArguments) (AgentToolResult, error) {
	if err := t.validateLiveRevision(ctx, current, arguments.ExpectedRevision); err != nil {
		return cloudDSHWorkspaceFailure(err), nil
	}
	file, info, err := t.workspaces.currentDirectory.OpenRegularFile(taskWorkspaceOwner(current), current.WorkspaceID, arguments.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeNotFound, "Workspace file not found")), nil
		}
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeWorkspaceUnavailable, "live Workspace file could not be opened")), nil
	}
	defer func() { _ = file.Close() }()
	if info == nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > cloudDSHWorkspaceReadRangeMaxFileBytes {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeRequestTooLarge, "Workspace file is not regular or exceeds the range read limit")), nil
	}
	if arguments.StartByte > info.Size() {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeInvalidArgument, "Workspace range starts beyond the file")), nil
	}
	windowStart, windowEnd, requestedEnd := cloudDSHWorkspaceRangeWindow(arguments.StartByte, arguments.MaxBytes, info.Size())
	window := make([]byte, windowEnd-windowStart)
	fileHasher := sha256.New()
	buffer := make([]byte, 32<<10)
	for offset := int64(0); offset < info.Size(); {
		if err := ctx.Err(); err != nil {
			return AgentToolResult{}, err
		}
		count := int64(min(int64(len(buffer)), info.Size()-offset))
		chunk := buffer[:count]
		read, readErr := file.ReadAt(chunk, offset)
		if read != len(chunk) || readErr != nil && !errors.Is(readErr, io.EOF) {
			return AgentToolResult{}, domain.NewError(domain.CodeWorkspaceConflict, "live Workspace file changed while reading its range")
		}
		_, _ = fileHasher.Write(chunk)
		chunkStart, chunkEnd := offset, offset+int64(read)
		copyStart, copyEnd := max(chunkStart, windowStart), min(chunkEnd, windowEnd)
		if copyStart < copyEnd {
			copy(window[copyStart-windowStart:copyEnd-windowStart], chunk[copyStart-chunkStart:copyEnd-chunkStart])
		}
		offset = chunkEnd
	}
	currentInfo, err := file.Stat()
	if err != nil || !os.SameFile(info, currentInfo) || currentInfo.Size() != info.Size() || !currentInfo.ModTime().Equal(info.ModTime()) {
		return AgentToolResult{}, domain.NewError(domain.CodeWorkspaceConflict, "live Workspace file changed while reading its range")
	}
	actualStart, actualEnd, content, err := alignCloudDSHWorkspaceRange(window, windowStart, arguments.StartByte, requestedEnd, info.Size())
	if err != nil {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeWorkspaceConflict, "Workspace range is not valid UTF-8 text")), nil
	}
	fileSHA256 := hex.EncodeToString(fileHasher.Sum(nil))
	if arguments.ExpectedFileSHA256 != "" && arguments.ExpectedFileSHA256 != fileSHA256 {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeWorkspaceConflict, "live Workspace file no longer matches the expected digest")), nil
	}
	return encodeCloudDSHWorkspaceReadRange(cloudDSHWorkspaceReadRangeOutput{WorkspaceID: current.WorkspaceID, Revision: arguments.ExpectedRevision,
		SourceMode: cloudDSHWorkspaceSourceModeLiveDirectory, Path: arguments.Path, SizeBytes: info.Size(), FileSHA256: fileSHA256,
		RequestedStart: arguments.StartByte, StartByte: actualStart, EndByteExclusive: actualEnd,
		RangeSHA256: sha256Hex(content), Content: string(content)})
}

func cloudDSHWorkspaceRangeWindow(startByte int64, maxBytes int, sizeBytes int64) (int64, int64, int64) {
	requestedEnd := min(sizeBytes, startByte+int64(maxBytes))
	windowStart := max(int64(0), startByte-(utf8.UTFMax-1))
	windowEnd := min(sizeBytes, requestedEnd+(utf8.UTFMax-1))
	return windowStart, windowEnd, requestedEnd
}

func cloudDSHUTF8SequenceLength(first byte) int {
	switch {
	case first <= 0x7f:
		return 1
	case first >= 0xc2 && first <= 0xdf:
		return 2
	case first >= 0xe0 && first <= 0xef:
		return 3
	case first >= 0xf0 && first <= 0xf4:
		return 4
	default:
		return 0
	}
}

func alignCloudDSHWorkspaceRange(window []byte, windowStart, requestedStart, requestedEnd, sizeBytes int64) (int64, int64, []byte, error) {
	startIndex, endIndex := requestedStart-windowStart, requestedEnd-windowStart
	if windowStart < 0 || startIndex < 0 || endIndex < startIndex || endIndex > int64(len(window)) || requestedEnd > sizeBytes {
		return 0, 0, nil, errors.New("invalid Workspace range window")
	}
	actualStart, actualEnd := requestedStart, requestedEnd
	if requestedStart < sizeBytes && startIndex < int64(len(window)) && window[startIndex]&0xc0 == 0x80 {
		leadIndex := startIndex - 1
		for leadIndex >= 0 && window[leadIndex]&0xc0 == 0x80 && startIndex-leadIndex <= utf8.UTFMax-1 {
			leadIndex--
		}
		if leadIndex < 0 {
			return 0, 0, nil, errors.New("requested Workspace range begins within an invalid UTF-8 sequence")
		}
		width := cloudDSHUTF8SequenceLength(window[leadIndex])
		runeEnd := leadIndex + int64(width)
		if width < 2 || runeEnd <= startIndex || runeEnd > int64(len(window)) || !utf8.Valid(window[leadIndex:runeEnd]) {
			return 0, 0, nil, errors.New("requested Workspace range begins within an invalid UTF-8 sequence")
		}
		actualStart = windowStart + runeEnd
	}
	if requestedEnd < sizeBytes && endIndex < int64(len(window)) && window[endIndex]&0xc0 == 0x80 {
		leadIndex := endIndex - 1
		for leadIndex >= 0 && window[leadIndex]&0xc0 == 0x80 && endIndex-leadIndex <= utf8.UTFMax-1 {
			leadIndex--
		}
		if leadIndex < 0 {
			return 0, 0, nil, errors.New("requested Workspace range ends within an invalid UTF-8 sequence")
		}
		width := cloudDSHUTF8SequenceLength(window[leadIndex])
		runeEnd := leadIndex + int64(width)
		if width < 2 || runeEnd <= endIndex || runeEnd > int64(len(window)) || !utf8.Valid(window[leadIndex:runeEnd]) {
			return 0, 0, nil, errors.New("requested Workspace range ends within an invalid UTF-8 sequence")
		}
		actualEnd = windowStart + leadIndex
	}
	if actualEnd < actualStart {
		actualEnd = actualStart
	}
	contentStart, contentEnd := actualStart-windowStart, actualEnd-windowStart
	if contentStart < 0 || contentEnd < contentStart || contentEnd > int64(len(window)) || !utf8.Valid(window[contentStart:contentEnd]) {
		return 0, 0, nil, errors.New("requested Workspace range contains invalid UTF-8 text")
	}
	return actualStart, actualEnd, append([]byte(nil), window[contentStart:contentEnd]...), nil
}

func encodeCloudDSHWorkspaceReadRange(output cloudDSHWorkspaceReadRangeOutput) (AgentToolResult, error) {
	content := []byte(output.Content)
	for {
		encoded, err := json.Marshal(output)
		if err != nil {
			return AgentToolResult{}, fmt.Errorf("encode Workspace range read result: %w", err)
		}
		if len(encoded) <= maxAgentToolOutputBytes {
			return AgentToolResult{Status: AgentToolSucceeded, Output: string(encoded)}, nil
		}
		if len(content) == 0 {
			return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "Workspace range read output exceeds the task limit")
		}
		remove := max(1, len(encoded)-maxAgentToolOutputBytes)
		keep := max(0, len(content)-remove)
		for keep > 0 && !utf8.RuneStart(content[keep]) {
			keep--
		}
		content = content[:keep]
		output.Content = string(content)
		output.EndByteExclusive = output.StartByte + int64(keep)
		output.RangeSHA256 = sha256Hex(content)
	}
}

func (t *cloudDSHWorkspaceTools) searchLive(ctx context.Context, current task.Task, arguments cloudDSHWorkspaceSearchArguments) (AgentToolResult, error) {
	if err := t.validateLiveRevision(ctx, current, arguments.ExpectedRevision); err != nil {
		return cloudDSHWorkspaceFailure(err), nil
	}
	output := cloudDSHWorkspaceSearchOutput{WorkspaceID: current.WorkspaceID, Revision: arguments.ExpectedRevision,
		SourceMode: cloudDSHWorkspaceSourceModeLiveDirectory, Complete: true,
		Matches: make([]cloudDSHWorkspaceSearchMatch, 0)}
	query := strings.ToLower(strings.TrimSpace(arguments.Query))
	maxResults := arguments.MaxResults
	if maxResults == 0 {
		maxResults = 20
	}
	bytesScanned := int64(0)
	var walk func(string) error
	walk = func(relative string) error {
		values, err := t.workspaces.currentDirectory.ReadDirectory(taskWorkspaceOwner(current), current.WorkspaceID, relative)
		if err != nil {
			return domain.NewError(domain.CodeWorkspaceUnavailable, "live Workspace directory could not be read")
		}
		for _, value := range values {
			filePath := value.Name
			if relative != "" {
				filePath = relative + "/" + value.Name
			}
			if value.Kind == "directory" {
				if arguments.Prefix == "" || workspacePathWithinPrefix(filePath, arguments.Prefix) || strings.HasPrefix(arguments.Prefix, filePath+"/") {
					if err := walk(filePath); err != nil {
						return err
					}
				}
				continue
			}
			if value.Kind != "file" || cloudDSHWorkspacePathIsSensitive(filePath) || !workspacePathWithinPrefix(filePath, arguments.Prefix) {
				continue
			}
			if value.SizeBytes > cloudDSHWorkspaceReadMaxBytes || output.FilesScanned >= cloudDSHWorkspaceSearchMaxFiles || bytesScanned+value.SizeBytes > cloudDSHWorkspaceSearchMaxBytes {
				output.SkippedFiles++
				output.Complete = false
				if output.FilesScanned >= cloudDSHWorkspaceSearchMaxFiles || bytesScanned+value.SizeBytes > cloudDSHWorkspaceSearchMaxBytes {
					return errWorkspaceSearchLimit
				}
				continue
			}
			file, info, err := t.workspaces.currentDirectory.OpenRegularFile(taskWorkspaceOwner(current), current.WorkspaceID, filePath)
			if err != nil {
				output.SkippedFiles++
				output.Complete = false
				continue
			}
			content, readErr := io.ReadAll(io.LimitReader(file, cloudDSHWorkspaceReadMaxBytes+1))
			closeErr := file.Close()
			if readErr != nil || closeErr != nil || info.Size() != int64(len(content)) || !utf8.Valid(content) {
				output.SkippedFiles++
				output.Complete = false
				continue
			}
			output.FilesScanned++
			bytesScanned += int64(len(content))
			fileDigest := sha256.Sum256(content)
			fileSHA256 := hex.EncodeToString(fileDigest[:])
			for lineNumber, line := range strings.Split(string(content), "\n") {
				if !strings.Contains(strings.ToLower(line), query) {
					continue
				}
				output.Matches = append(output.Matches, cloudDSHWorkspaceSearchMatch{Path: filePath, Line: lineNumber + 1,
					ContentSHA256: fileSHA256,
					Text:          truncateWorkspaceSearchSnippet(strings.TrimSpace(line), cloudDSHWorkspaceSearchMaxSnippetRunes)})
				if len(output.Matches) >= maxResults {
					output.Complete = false
					return errWorkspaceSearchLimit
				}
			}
		}
		return nil
	}
	if err := walk(""); err != nil && !errors.Is(err, errWorkspaceSearchLimit) {
		return cloudDSHWorkspaceFailure(err), nil
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return AgentToolResult{}, err
	}
	if len(encoded) > maxAgentToolOutputBytes {
		return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "Workspace search output exceeds the task limit")
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: string(encoded)}, nil
}

func (t *cloudDSHWorkspaceTools) writeLive(ctx context.Context, current task.Task, call ModelToolCall, rawArguments json.RawMessage,
	arguments cloudDSHWorkspaceWriteArguments, approval *task.PendingRequest) (AgentToolResult, error) {
	requestHash, err := agentOperationHash(call.Name, rawArguments)
	if err != nil {
		return AgentToolResult{}, err
	}
	if !hostlessWorkspaceWriteApprovalMatches(current, call, requestHash[:], approval) {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeForbidden, "Workspace write approval does not match the current Task revision and tool call")), nil
	}
	operationKey := agentOperationKey(call.CallID)
	findReceipt := func() (TaskWorkspacePublishReceipt, bool, error) {
		receipt, err := t.workspaces.FindTaskWorkspacePublishReceipt(ctx, current.OwnerID, current.ID, current.WorkspaceID, operationKey)
		if domain.CodeOf(err) == domain.CodeNotFound {
			return TaskWorkspacePublishReceipt{}, false, nil
		}
		if err != nil {
			return TaskWorkspacePublishReceipt{}, false, err
		}
		if receipt.WorkspaceID != current.WorkspaceID || !receipt.DirectDirectorySource || receipt.RequestHash != hex.EncodeToString(requestHash[:]) ||
			receipt.BaseRevision != arguments.ExpectedRevision || !taskWorkspacePublishReceiptMatchesApproval(receipt, call, approval) {
			return TaskWorkspacePublishReceipt{}, false, domain.NewError(domain.CodeConflict, "Workspace operation key was reused with a different request")
		}
		return receipt, true, nil
	}
	pendingReceipt := false
	if receipt, found, err := findReceipt(); err != nil {
		return cloudDSHWorkspacePublishFailure(err), nil
	} else if found && receipt.State != TaskWorkspacePublishPending {
		return cloudDSHWorkspaceReceiptResult(receipt, operationKey), nil
	} else {
		pendingReceipt = found
	}
	command := TaskWorkspacePublishCommand{
		OwnerID: current.OwnerID, TaskID: current.ID, WorkspaceID: current.WorkspaceID, LeaseOwner: current.Lease.Owner,
		ProjectID: current.ProjectID, InitiatorID: current.InitiatorID, WorkspaceOwnerID: taskWorkspaceOwner(current),
		LeaseVersion: current.Lease.Version, InputRevision: *current.InputRevision, BaseRevision: arguments.ExpectedRevision,
		InputManifestSHA256: hex.EncodeToString(current.ContextDigest), OperationKey: operationKey, RequestHash: requestHash[:],
		TaskRevision: *approval.TaskRevision, CallID: approval.CallID, ToolName: approval.ToolName,
		ApprovalID: approval.ID, ApprovalVersion: approval.Version, ApprovalRequestHash: append([]byte(nil), approval.RequestHash...),
		DirectDirectorySource: true,
	}
	rejectConflict := func(message string) (AgentToolResult, error) {
		conflict := domain.NewError(domain.CodeWorkspaceConflict, message)
		if pendingReceipt {
			if rejectErr := t.workspaces.RejectTaskWorkspacePublishConflict(ctx, command); rejectErr != nil {
				return AgentToolResult{}, errors.Join(conflict, rejectErr)
			}
			if receipt, found, findErr := findReceipt(); findErr != nil {
				return AgentToolResult{}, findErr
			} else if found {
				return cloudDSHWorkspaceReceiptResult(receipt, operationKey), nil
			}
		}
		return cloudDSHWorkspaceFailure(conflict), nil
	}
	if current.WorkspaceCheckpointRevision == nil || arguments.ExpectedRevision != *current.WorkspaceCheckpointRevision {
		return rejectConflict("Workspace write checkpoint is stale")
	}
	baseline, err := t.readSnapshot(ctx, current, arguments.ExpectedRevision)
	if err != nil {
		if pendingReceipt {
			return AgentToolResult{Status: AgentToolUnknown}, nil
		}
		return cloudDSHWorkspaceFailure(err), nil
	}
	workspaceValue, err := t.workspaces.store.GetWorkspace(ctx, current.WorkspaceID)
	if err != nil {
		if pendingReceipt {
			return AgentToolResult{Status: AgentToolUnknown}, nil
		}
		return AgentToolResult{}, err
	}
	if workspaceValue.OwnerID != taskWorkspaceOwner(current) || workspaceValue.State != workspace.StateReady || workspaceValue.DeletedAt != nil ||
		workspaceValue.Revision != arguments.ExpectedRevision {
		return rejectConflict("Workspace changed since the task checkpoint")
	}
	live, err := readWorkspaceLiveSnapshot(ctx, t.workspaces.currentDirectory, taskWorkspaceOwner(current), current.WorkspaceID, t.workspaces.maxOwnerBytes)
	if err != nil {
		if pendingReceipt {
			return AgentToolResult{Status: AgentToolUnknown}, nil
		}
		return cloudDSHWorkspaceFailure(err), nil
	}
	for blocked := range live.blockedPaths {
		if workspaceFilePathContains(blocked, arguments.Path) || workspaceFilePathContains(arguments.Path, blocked) {
			return rejectConflict("Workspace path contains an unsupported filesystem entry")
		}
	}
	baseFile, baseExists := workspaceFileByPath(baseline.files, arguments.Path)
	liveFile, liveExists := workspaceFileByPath(live.files, arguments.Path)
	desiredSHA := sha256Hex([]byte(arguments.Content))
	if liveExists && liveFile.SHA256 != desiredSHA && (!baseExists || liveFile.SHA256 != baseFile.SHA256) || baseExists && !liveExists {
		return rejectConflict("Workspace file changed since the task checkpoint")
	}
	cloudSnapshot := cloudDSHWorkspaceSnapshot{workspaceID: current.WorkspaceID, revision: arguments.ExpectedRevision,
		files: live.files, emptyDirectories: live.emptyDirectories, directories: live.directories, manifestSHA256: live.manifestSHA256}
	newFile, err := workspaceSnapshotWriteFile(cloudSnapshot, arguments.Path, []byte(arguments.Content))
	if err != nil {
		if domain.CodeOf(err) == domain.CodeWorkspaceConflict {
			return rejectConflict("Workspace file changed since the task checkpoint")
		}
		return cloudDSHWorkspaceFailure(err), nil
	}
	receipt, err := t.workspaces.ReserveTaskWorkspacePublish(ctx, command)
	if err != nil {
		foundReceipt, found, findErr := findReceipt()
		if findErr != nil || (found && foundReceipt.State == TaskWorkspacePublishPending) {
			return AgentToolResult{Status: AgentToolUnknown}, nil
		}
		if found {
			return cloudDSHWorkspaceReceiptResult(foundReceipt, operationKey), nil
		}
		return cloudDSHWorkspacePublishFailure(err), nil
	}
	if receipt.State != TaskWorkspacePublishPending {
		if !taskWorkspacePublishReceiptMatchesApproval(receipt, call, approval) {
			return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeConflict, "Workspace publish receipt approval binding changed")), nil
		}
		return cloudDSHWorkspaceReceiptResult(receipt, operationKey), nil
	}
	if !taskWorkspacePublishReceiptMatchesApproval(receipt, call, approval) {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeConflict, "Workspace publish receipt approval binding changed")), nil
	}
	pendingReceipt = true
	if !liveExists || liveFile.SHA256 != desiredSHA {
		mode := newFile.Mode
		expectedSHA := ""
		if liveExists {
			expectedSHA = liveFile.SHA256
		}
		if mode == 0 {
			mode = 0644
		}
		if err := t.workspaces.currentDirectory.WriteRegularFile(ctx, taskWorkspaceOwner(current), current.WorkspaceID,
			arguments.Path, []byte(arguments.Content), mode, expectedSHA); err != nil {
			// The storage adapter can report an error after atomically replacing the
			// file (for example, a parent-directory fsync failure). Keep this exact
			// operation pending so a replay can inspect the live file before retrying.
			return AgentToolResult{Status: AgentToolUnknown}, nil
		}
	}
	updated, err := readWorkspaceLiveSnapshot(ctx, t.workspaces.currentDirectory, taskWorkspaceOwner(current), current.WorkspaceID, t.workspaces.maxOwnerBytes)
	if err != nil {
		return AgentToolResult{Status: AgentToolUnknown}, nil
	}
	receipt, err = t.workspaces.CommitTaskWorkspacePublishDirect(ctx, command, updated.files, updated.emptyDirectories, updated.directories,
		updated.manifestSHA256, func(_ context.Context, digest string) ([]byte, error) {
			return updated.readBlock(t.workspaces.currentDirectory, taskWorkspaceOwner(current), current.WorkspaceID, digest)
		})
	if err != nil {
		foundReceipt, found, findErr := findReceipt()
		if findErr != nil || (found && foundReceipt.State == TaskWorkspacePublishPending) {
			return AgentToolResult{Status: AgentToolUnknown}, nil
		}
		if found {
			return cloudDSHWorkspaceReceiptResult(foundReceipt, operationKey), nil
		}
		return cloudDSHWorkspacePublishFailure(err), nil
	}
	if !taskWorkspacePublishReceiptMatchesApproval(receipt, call, approval) {
		return cloudDSHWorkspaceFailure(domain.NewError(domain.CodeConflict, "Workspace publish receipt approval binding changed")), nil
	}
	return cloudDSHWorkspaceReceiptResult(receipt, operationKey), nil
}

var errWorkspaceSearchLimit = errors.New("workspace search result limit reached")
