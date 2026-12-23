package sync

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recordedHash stands in for a hash saved at the last sync. It is not the hash of any test file's content, so a
// result equal to it shows the file was not read.
const recordedHash = "hash-recorded-at-last-sync"

const sessionPath = "session.jsonl"

// writeFileAt writes content to path and sets its modification time to modifiedAt.
func writeFileAt(t *testing.T, path, content string, modifiedAt time.Time) os.FileInfo {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chtimes(path, modifiedAt, modifiedAt); err != nil {
		t.Fatalf("set modification time of %s: %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info
}

// stateWithRecord returns a state holding record under sessionPath, or no record when record is nil.
func stateWithRecord(record *FileState) *SyncState {
	state := NewState()
	if record != nil {
		record.Path = sessionPath
		state.Files[sessionPath] = record
	}
	return state
}

func TestCurrentHash(t *testing.T) {
	const content = "line one\n"
	contentHash := hashBytes([]byte(content))

	cases := []struct {
		name     string
		record   func(info os.FileInfo) *FileState
		expected string
	}{
		{
			name: "settled record with the same size and time is reused",
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime(), Uploaded: info.ModTime().Add(time.Minute)}
			},
			expected: recordedHash,
		},
		{
			name: "record settled by a verification is reused",
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime(), Uploaded: info.ModTime(), HashVerifiedAt: info.ModTime().Add(time.Minute)}
			},
			expected: recordedHash,
		},
		{
			name:     "no record",
			record:   func(os.FileInfo) *FileState { return nil },
			expected: contentHash,
		},
		{
			name: "size differs",
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size() + 1, ModTime: info.ModTime(), Uploaded: info.ModTime().Add(time.Minute)}
			},
			expected: contentHash,
		},
		{
			name: "modification time differs",
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime().Add(-time.Second), Uploaded: info.ModTime().Add(time.Minute)}
			},
			expected: contentHash,
		},
		{
			name: "record made within the settle window",
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime(), Uploaded: info.ModTime().Add(settledRecordAge)}
			},
			expected: contentHash,
		},
		{
			name: "verified within the settle window",
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime(), HashVerifiedAt: info.ModTime().Add(settledRecordAge)}
			},
			expected: contentHash,
		},
		{
			name: "never synced",
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime()}
			},
			expected: contentHash,
		},
		{
			name: "no recorded hash",
			record: func(info os.FileInfo) *FileState {
				return &FileState{Size: info.Size(), ModTime: info.ModTime(), Uploaded: info.ModTime().Add(time.Minute)}
			},
			expected: contentHash,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), sessionPath)
			info := writeFileAt(t, path, content, time.Now().Add(-time.Hour))
			state := stateWithRecord(testCase.record(info))

			hash, err := state.CurrentHash(sessionPath, path)
			if err != nil {
				t.Fatalf("CurrentHash: %v", err)
			}
			if hash != testCase.expected {
				t.Errorf("CurrentHash = %q, expected %q", hash, testCase.expected)
			}
		})
	}
}

func TestCurrentHashReportsMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deleted.jsonl")
	for _, record := range []*FileState{
		{Hash: recordedHash, Size: 1, ModTime: time.Now().Add(-time.Hour), Uploaded: time.Now()},
		{Hash: recordedHash, Size: 1, ModTime: time.Now().Add(-time.Hour), Uploaded: time.Now().Add(-time.Hour)},
		nil,
	} {
		if _, err := stateWithRecord(record).CurrentHash(sessionPath, path); err == nil {
			t.Errorf("record %+v: expected an error for a file that does not exist", record)
		}
	}
}

// A pulled file is recorded moments after it is written, so its record cannot be trusted at first. CurrentHash
// reads it once, confirms the record, and does not read it again.
func TestCurrentHashVerifiesAPulledFileOnce(t *testing.T) {
	const content = "line one\n"
	path := filepath.Join(t.TempDir(), sessionPath)
	writtenAt := time.Now().Add(-time.Hour)
	info := writeFileAt(t, path, content, writtenAt)
	state := stateWithRecord(&FileState{Hash: hashBytes([]byte(content)), Size: info.Size(), ModTime: info.ModTime(), Uploaded: info.ModTime().Add(time.Millisecond)})

	before := time.Now()
	hash, err := state.CurrentHash(sessionPath, path)
	if err != nil || hash != hashBytes([]byte(content)) {
		t.Fatalf("first CurrentHash = %q, %v; expected the content's hash", hash, err)
	}
	record := state.GetFile(sessionPath)
	if record.HashVerifiedAt.Before(before) || record.HashVerifiedAt.After(time.Now()) || !state.HasUnsavedVerifications() {
		t.Fatalf("record after the first read = %+v (unsaved %v), expected it verified now", record, state.HasUnsavedVerifications())
	}

	// A same-size rewrite with the old modification time put back is invisible without reading the file, so
	// getting the old hash back shows the second call did not read it.
	writeFileAt(t, path, "line two\n", writtenAt)
	hash, err = state.CurrentHash(sessionPath, path)
	if err != nil || hash != hashBytes([]byte(content)) {
		t.Errorf("second CurrentHash = %q, %v; expected the verified record's hash without a read", hash, err)
	}
}

// A file whose modification time moved but whose content did not (rewritten with the same bytes) gets its record
// moved to the new time, so it is not read on every run.
func TestCurrentHashMovesTheRecordOfAFileRewrittenUnchanged(t *testing.T) {
	const content = "line one\n"
	path := filepath.Join(t.TempDir(), sessionPath)
	syncedAt := time.Now().Add(-2 * time.Hour)
	info := writeFileAt(t, path, content, syncedAt)
	state := stateWithRecord(&FileState{Hash: hashBytes([]byte(content)), Size: info.Size(), ModTime: info.ModTime(), Uploaded: syncedAt.Add(time.Minute)})

	rewrittenAt := time.Now().Add(-time.Hour)
	rewritten := writeFileAt(t, path, content, rewrittenAt)
	if _, err := state.CurrentHash(sessionPath, path); err != nil {
		t.Fatalf("CurrentHash: %v", err)
	}
	record := state.GetFile(sessionPath)
	if !record.ModTime.Equal(rewritten.ModTime()) || record.HashVerifiedAt.IsZero() || !record.Uploaded.Equal(syncedAt.Add(time.Minute)) {
		t.Fatalf("record = %+v, expected the new modification time, a verification and the same upload time", record)
	}

	writeFileAt(t, path, "line two\n", rewrittenAt)
	if hash, err := state.CurrentHash(sessionPath, path); err != nil || hash != hashBytes([]byte(content)) {
		t.Errorf("CurrentHash = %q, %v; expected the moved record's hash without a read", hash, err)
	}
}

func TestCurrentHashLeavesTheRecordWhenItCannotVerify(t *testing.T) {
	const content = "line one\n"
	contentHash := hashBytes([]byte(content))
	cases := []struct {
		name       string
		modifiedAt time.Time
		record     func(info os.FileInfo) *FileState
	}{
		{
			name:       "content differs from the record",
			modifiedAt: time.Now().Add(-time.Hour),
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime(), Uploaded: info.ModTime()}
			},
		},
		{
			name:       "written moments ago",
			modifiedAt: time.Now(),
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: contentHash, Size: info.Size(), ModTime: info.ModTime(), Uploaded: info.ModTime()}
			},
		},
		{
			name:       "grew since the record",
			modifiedAt: time.Now().Add(-time.Hour),
			record: func(info os.FileInfo) *FileState {
				return &FileState{Hash: recordedHash, Size: info.Size() - 1, ModTime: info.ModTime().Add(-time.Minute), Uploaded: info.ModTime()}
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), sessionPath)
			info := writeFileAt(t, path, content, testCase.modifiedAt)
			original := testCase.record(info)
			state := stateWithRecord(original)

			if hash, err := state.CurrentHash(sessionPath, path); err != nil || hash != contentHash {
				t.Fatalf("CurrentHash = %q, %v; expected the content's hash", hash, err)
			}
			if state.GetFile(sessionPath) != original || !original.HashVerifiedAt.IsZero() || state.HasUnsavedVerifications() {
				t.Errorf("record = %+v (unsaved %v), expected it left as it was", state.GetFile(sessionPath), state.HasUnsavedVerifications())
			}
		})
	}
}

// A record replaced while CurrentHash was reading (a pull downloading the file) must not be overwritten.
func TestRecordHashVerifiedKeepsAReplacedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), sessionPath)
	info := writeFileAt(t, path, "line one\n", time.Now().Add(-time.Hour))
	read := &FileState{Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime()}
	state := stateWithRecord(read)

	state.UpdateFile(sessionPath, info, "hash-of-the-downloaded-file")
	state.recordHashVerified(sessionPath, read, info, time.Now())

	if record := state.GetFile(sessionPath); record.Hash != "hash-of-the-downloaded-file" || !record.HashVerifiedAt.IsZero() || state.HasUnsavedVerifications() {
		t.Errorf("record = %+v, expected the replacement left as it was", record)
	}
}

func TestHashVerificationSurvivesSaveAndLoad(t *testing.T) {
	stateDir := t.TempDir()
	state, err := LoadStateFromDir(stateDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	modifiedAt := time.Now().Add(-time.Hour)
	verifiedAt := time.Now()
	state.Files["verified.jsonl"] = &FileState{Path: "verified.jsonl", Hash: recordedHash, Size: 9, ModTime: modifiedAt, Uploaded: modifiedAt, HashVerifiedAt: verifiedAt}
	state.Files["unverified.jsonl"] = &FileState{Path: "unverified.jsonl", Hash: recordedHash, Size: 9, ModTime: modifiedAt, Uploaded: modifiedAt}
	state.hasUnsavedVerifications = true
	if err := state.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if state.HasUnsavedVerifications() {
		t.Error("Save left the verifications marked unsaved")
	}

	data, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatalf("read saved state: %v", err)
	}
	if count := strings.Count(string(data), `"hash_verified_at"`); count != 1 {
		t.Errorf("saved state has hash_verified_at %d times, expected only on the verified record", count)
	}

	loaded, err := LoadStateFromDir(stateDir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if record := loaded.GetFile("verified.jsonl"); !record.HashVerifiedAt.Equal(verifiedAt) || !record.isSettled() {
		t.Errorf("reloaded record = %+v, expected the verification kept", record)
	}
	if record := loaded.GetFile("unverified.jsonl"); record.isSettled() {
		t.Errorf("reloaded record = %+v, expected it still unsettled", record)
	}
}

// A state written by a build without hash_verified_at loads with every record unverified.
func TestStateWithoutHashVerificationLoads(t *testing.T) {
	stateDir := t.TempDir()
	modifiedAt := time.Now().Add(-time.Hour).UTC()
	legacy := map[string]any{
		"files": map[string]any{
			"history.jsonl": map[string]any{"path": "history.jsonl", "hash": recordedHash, "size": 9, "mod_time": modifiedAt, "uploaded": modifiedAt},
		},
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), data, 0600); err != nil {
		t.Fatalf("write: %v", err)
	}
	state, err := LoadStateFromDir(stateDir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if record := state.GetFile("history.jsonl"); record == nil || !record.HashVerifiedAt.IsZero() || record.isSettled() {
		t.Errorf("record = %+v, expected it loaded unverified and unsettled", record)
	}
}

// DetectChanges must not read a file whose settled record still matches it, and must read it again once its
// modification time moves, even when its size stays the same.
func TestDetectChangesReusesSettledRecord(t *testing.T) {
	claudeDir := t.TempDir()
	path := filepath.Join(claudeDir, "CLAUDE.md")
	lastWrite := time.Now().Add(-time.Hour).Truncate(time.Second)
	info := writeFileAt(t, path, "first", lastWrite)
	state := NewState()
	state.Files["CLAUDE.md"] = &FileState{Path: "CLAUDE.md", Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime(), Uploaded: time.Now()}

	changes, err := state.DetectChanges(claudeDir, []string{"CLAUDE.md"})
	if err != nil {
		t.Fatalf("DetectChanges: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("expected no change for a file matching its settled record, got %+v", changes)
	}

	writeFileAt(t, path, "other", lastWrite.Add(time.Minute))
	changes, err = state.DetectChanges(claudeDir, []string{"CLAUDE.md"})
	if err != nil {
		t.Fatalf("DetectChanges: %v", err)
	}
	if len(changes) != 1 || changes[0].Action != "modify" || changes[0].LocalHash != hashBytes([]byte("other")) {
		t.Fatalf("expected one modify of the same-size rewrite, got %+v", changes)
	}
}

// Push records the hash of the bytes it uploaded, so the next push finds nothing to do and a later edit is pushed.
func TestPushRecordsHashOfUploadedContent(t *testing.T) {
	syncer, _, claudeDir := testSyncer(t)
	ctx := context.Background()
	createTestFile(t, claudeDir, "CLAUDE.md", "# Settings")

	if _, err := syncer.Push(ctx); err != nil {
		t.Fatalf("first push: %v", err)
	}
	record := syncer.state.GetFile("CLAUDE.md")
	if record == nil || record.Hash != hashBytes([]byte("# Settings")) || record.Size != int64(len("# Settings")) {
		t.Fatalf("record after push = %+v, expected the uploaded content's hash and size", record)
	}

	result, err := syncer.Push(ctx)
	if err != nil {
		t.Fatalf("second push: %v", err)
	}
	if len(result.Uploaded) != 0 {
		t.Errorf("second push uploaded %v, expected nothing", result.Uploaded)
	}

	createTestFile(t, claudeDir, "CLAUDE.md", "# Settings\nmore")
	result, err = syncer.Push(ctx)
	if err != nil {
		t.Fatalf("third push: %v", err)
	}
	if len(result.Uploaded) != 1 || result.Uploaded[0] != "CLAUDE.md" {
		t.Errorf("third push uploaded %v, expected CLAUDE.md", result.Uploaded)
	}
}

// A push with nothing to upload still saves the records it verified, so a pulled file is read by one run only.
func TestPushWithNothingToUploadSavesVerifiedRecords(t *testing.T) {
	syncer, _, claudeDir := testSyncer(t)
	const content = "# Settings"
	path := filepath.Join(claudeDir, "CLAUDE.md")
	info := writeFileAt(t, path, content, time.Now().Add(-time.Hour))
	// As a pull records it: moments after the file was written.
	syncer.state.Files["CLAUDE.md"] = &FileState{Path: "CLAUDE.md", Hash: hashBytes([]byte(content)), Size: info.Size(), ModTime: info.ModTime(), Uploaded: info.ModTime().Add(time.Millisecond)}

	result, err := syncer.Push(context.Background())
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if len(result.Uploaded) != 0 || len(result.Deleted) != 0 {
		t.Fatalf("push uploaded %v and deleted %v, expected nothing", result.Uploaded, result.Deleted)
	}

	saved, err := LoadStateFromDir(filepath.Dir(syncer.state.savePath))
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if record := saved.GetFile("CLAUDE.md"); record == nil || record.HashVerifiedAt.IsZero() || !record.isSettled() {
		t.Errorf("saved record = %+v, expected the verification written to disk", record)
	}
}
