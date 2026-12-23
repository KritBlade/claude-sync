package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tawanorg/claude-sync/internal/config"
)

// testDevice is one machine syncing through store, with its own ~/.claude and state.
func testDevice(t *testing.T, store *mockStorage) (*Syncer, string) {
	t.Helper()
	root := t.TempDir()
	claudeDir := filepath.Join(root, ".claude")
	stateDir := filepath.Join(root, ".claude-sync")
	for _, dir := range []string{claudeDir, stateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state, err := LoadStateFromDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	return NewSyncerWith(&config.Config{}, store, testEncryptor(t, stateDir), state, claudeDir, true), claudeDir
}

// conflictedDevices leaves the second device with a conflict copy of CLAUDE.md: both devices changed the file after
// syncing it, and the first device pushed its change first. It returns the second device, its CLAUDE.md path and
// the conflict copy's path, and the first device.
func conflictedDevices(t *testing.T) (second *Syncer, originalPath, conflictPath string, first *Syncer, firstClaudeDir string) {
	t.Helper()
	store := newMockStorage()
	first, firstClaudeDir = testDevice(t, store)
	second, secondClaudeDir := testDevice(t, store)
	createTestFile(t, firstClaudeDir, "CLAUDE.md", "shared start")
	mustPush(t, first)
	mustPull(t, second)

	pause()
	createTestFile(t, firstClaudeDir, "CLAUDE.md", "first device's edit")
	mustPush(t, first)
	pause()
	originalPath = filepath.Join(secondClaudeDir, "CLAUDE.md")
	createTestFile(t, secondClaudeDir, "CLAUDE.md", "second device's edit")
	result := mustPull(t, second)
	if len(result.Conflicts) != 1 {
		t.Fatalf("setup: pull reported conflicts %v, expected CLAUDE.md", result.Conflicts)
	}
	copies, err := filepath.Glob(originalPath + ".conflict.*")
	if err != nil || len(copies) != 1 {
		t.Fatalf("setup: conflict copies %v (%v), expected one", copies, err)
	}
	pause()
	return second, originalPath, copies[0], first, firstClaudeDir
}

// pause lets the clock move on, so times compared with After are never equal.
func pause() { time.Sleep(30 * time.Millisecond) }

func mustPush(t *testing.T, syncer *Syncer) *SyncResult {
	t.Helper()
	result, err := syncer.Push(context.Background())
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("push: %v %v", err, result)
	}
	return result
}

func mustPull(t *testing.T, syncer *Syncer) *SyncResult {
	t.Helper()
	result, err := syncer.Pull(context.Background())
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("pull: %v %v", err, result)
	}
	return result
}

// Keeping the local version sends it to the cloud and to the other device, and causes no new conflict.
func TestResolveConflictKeepingLocalUploadsTheLocalVersion(t *testing.T) {
	second, originalPath, conflictPath, first, firstClaudeDir := conflictedDevices(t)

	if err := second.state.ResolveConflict(second.claudeDir, originalPath, conflictPath, false); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	if _, err := os.Stat(conflictPath); !os.IsNotExist(err) {
		t.Errorf("conflict copy still there: %v", err)
	}
	if result := mustPull(t, second); len(result.Conflicts) != 0 || len(result.Downloaded) != 0 {
		t.Errorf("pull after resolving: conflicts %v, downloaded %v; expected neither", result.Conflicts, result.Downloaded)
	}
	if result := mustPush(t, second); len(result.Uploaded) != 1 || result.Uploaded[0] != "CLAUDE.md" {
		t.Errorf("push after keeping local uploaded %v, expected CLAUDE.md", result.Uploaded)
	}
	mustPull(t, first)
	if content := readFile(t, firstClaudeDir, "CLAUDE.md"); content != "second device's edit" {
		t.Errorf("first device has %q, expected the kept local version", content)
	}
}

// Keeping the remote version takes the cloud's content, uploads nothing, and causes no new conflict.
func TestResolveConflictKeepingRemoteTakesTheCloudVersion(t *testing.T) {
	second, originalPath, conflictPath, _, _ := conflictedDevices(t)

	if err := second.state.ResolveConflict(second.claudeDir, originalPath, conflictPath, true); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	if content := readFile(t, filepath.Dir(originalPath), "CLAUDE.md"); content != "first device's edit" {
		t.Errorf("file holds %q, expected the cloud's version", content)
	}
	if result := mustPull(t, second); len(result.Conflicts) != 0 || len(result.Downloaded) != 0 {
		t.Errorf("pull after resolving: conflicts %v, downloaded %v; expected neither", result.Conflicts, result.Downloaded)
	}
	if result := mustPush(t, second); len(result.Uploaded) != 0 || len(result.Deleted) != 0 {
		t.Errorf("push after keeping remote uploaded %v and deleted %v, expected nothing", result.Uploaded, result.Deleted)
	}
}

// A cloud version pushed after the conflict copy was saved, even before the conflict is resolved, is still pulled.
func TestResolveConflictStillPullsALaterCloudVersion(t *testing.T) {
	second, originalPath, conflictPath, first, firstClaudeDir := conflictedDevices(t)
	createTestFile(t, firstClaudeDir, "CLAUDE.md", "first device's later edit")
	mustPush(t, first)
	pause()
	if err := second.state.ResolveConflict(second.claudeDir, originalPath, conflictPath, true); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}

	if result := mustPull(t, second); len(result.Downloaded) != 1 || len(result.Conflicts) != 0 {
		t.Errorf("pull: downloaded %v, conflicts %v; expected the later version and no conflict", result.Downloaded, result.Conflicts)
	}
	if content := readFile(t, filepath.Dir(originalPath), "CLAUDE.md"); content != "first device's later edit" {
		t.Errorf("file holds %q, expected the later cloud version", content)
	}
}

func TestResolveConflictRecordsUnderTheStateKey(t *testing.T) {
	state := NewState()
	claudeDir := t.TempDir()
	sessionDir := filepath.Join(claudeDir, "projects", "C--Derek-Github-Dev-app")
	originalPath := filepath.Join(sessionDir, "session.jsonl")
	conflictPath := originalPath + ".conflict.20261223-113032"
	createTestFile(t, sessionDir, "session.jsonl", "local")
	createTestFile(t, sessionDir, "session.jsonl.conflict.20261223-113032", "cloud")
	conflictKey := "projects/c--Derek-Github-Dev-app/session.jsonl.conflict.20261223-113032"
	state.Files[conflictKey] = &FileState{Path: conflictKey, Hash: hashBytes([]byte("cloud"))}

	if err := state.ResolveConflict(claudeDir, originalPath, conflictPath, false); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	for key := range state.Files {
		if strings.Contains(key, `\`) {
			t.Errorf("state key %q holds a backslash", key)
		}
	}
	record := state.GetFile("projects/c--Derek-Github-Dev-app/session.jsonl")
	if record == nil || record.Hash != hashBytes([]byte("cloud")) || record.Size != int64(len("cloud")) {
		t.Errorf("record = %+v, expected the cloud version under the canonical key", record)
	}
	if state.GetFile(conflictKey) != nil {
		t.Error("the resolved conflict copy's record was kept")
	}
}

// A conflict copy edited after pull saved it may have been pushed, so its record stays for push to delete.
func TestResolveConflictKeepsTheRecordOfAnEditedCopy(t *testing.T) {
	state := NewState()
	claudeDir := t.TempDir()
	originalPath := filepath.Join(claudeDir, "CLAUDE.md")
	conflictPath := originalPath + ".conflict.20261223-113032"
	createTestFile(t, claudeDir, "CLAUDE.md", "local")
	createTestFile(t, claudeDir, "CLAUDE.md.conflict.20261223-113032", "cloud, then edited")
	state.Files["CLAUDE.md.conflict.20261223-113032"] = &FileState{Hash: hashBytes([]byte("cloud"))}

	if err := state.ResolveConflict(claudeDir, originalPath, conflictPath, false); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	if state.GetFile("CLAUDE.md.conflict.20261223-113032") == nil {
		t.Error("the edited copy's record was removed")
	}
}

func TestResolveConflictChangesNothingWhenTheCopyIsMissing(t *testing.T) {
	state := NewState()
	claudeDir := t.TempDir()
	originalPath := filepath.Join(claudeDir, "CLAUDE.md")
	createTestFile(t, claudeDir, "CLAUDE.md", "local")
	state.Files["CLAUDE.md"] = &FileState{Path: "CLAUDE.md", Hash: "recorded"}

	for _, isKeepingRemote := range []bool{false, true} {
		if err := state.ResolveConflict(claudeDir, originalPath, originalPath+".conflict.20261223-113032", isKeepingRemote); err == nil {
			t.Errorf("keeping remote %v: expected an error for a missing conflict copy", isKeepingRemote)
		}
	}
	if content := readFile(t, filepath.Dir(originalPath), "CLAUDE.md"); content != "local" || state.GetFile("CLAUDE.md").Hash != "recorded" {
		t.Errorf("file %q, record %+v; expected both unchanged", content, state.GetFile("CLAUDE.md"))
	}
}

func TestStateKeyRejectsAPathOutsideTheClaudeDirectory(t *testing.T) {
	claudeDir := t.TempDir()
	for _, path := range []string{claudeDir, filepath.Join(filepath.Dir(claudeDir), "elsewhere.md")} {
		if key, err := StateKey(claudeDir, path); err == nil {
			t.Errorf("StateKey(%s) = %q, expected an error", path, key)
		}
	}
}
