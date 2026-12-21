package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// recordedHash stands in for a hash saved at the last sync. It is not the hash of any test file's content, so a
// result equal to it shows the file was not read.
const recordedHash = "hash-recorded-at-last-sync"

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
			path := filepath.Join(t.TempDir(), "session.jsonl")
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}

			hash, err := CurrentHash(path, testCase.record(info))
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
	record := &FileState{Hash: recordedHash, Size: 1, ModTime: time.Now().Add(-time.Hour), Uploaded: time.Now()}
	if _, err := CurrentHash(path, record); err == nil {
		t.Error("expected an error for a file that does not exist")
	}
}

// DetectChanges must not read a file whose settled record still matches it, and must read it again once its
// modification time moves, even when its size stays the same.
func TestDetectChangesReusesSettledRecord(t *testing.T) {
	claudeDir := t.TempDir()
	path := filepath.Join(claudeDir, "CLAUDE.md")
	if err := os.WriteFile(path, []byte("first"), 0600); err != nil {
		t.Fatalf("write: %v", err)
	}
	lastWrite := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, lastWrite, lastWrite); err != nil {
		t.Fatalf("set modification time: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	state := NewState()
	state.Files["CLAUDE.md"] = &FileState{Path: "CLAUDE.md", Hash: recordedHash, Size: info.Size(), ModTime: info.ModTime(), Uploaded: time.Now()}

	changes, err := state.DetectChanges(claudeDir, []string{"CLAUDE.md"})
	if err != nil {
		t.Fatalf("DetectChanges: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("expected no change for a file matching its settled record, got %+v", changes)
	}

	if err := os.WriteFile(path, []byte("other"), 0600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	laterWrite := lastWrite.Add(time.Minute)
	if err := os.Chtimes(path, laterWrite, laterWrite); err != nil {
		t.Fatalf("set modification time: %v", err)
	}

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
