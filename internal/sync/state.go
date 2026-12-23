package sync

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tawanorg/claude-sync/internal/config"
)

type FileState struct {
	Path     string    `json:"path"`
	Hash     string    `json:"hash"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"mod_time"`
	Uploaded time.Time `json:"uploaded,omitempty"`
	// HashVerifiedAt is when CurrentHash last read the file at this Size and ModTime and found this Hash.
	HashVerifiedAt time.Time `json:"hash_verified_at,omitzero"`
}

type SyncState struct {
	Files    map[string]*FileState `json:"files"`
	LastSync time.Time             `json:"last_sync"`
	DeviceID string                `json:"device_id"`
	LastPush time.Time             `json:"last_push,omitempty"`
	LastPull time.Time             `json:"last_pull,omitempty"`

	// MCPBaseline stores the last-synced normalized MCP server configs for three-way merge.
	MCPBaseline json.RawMessage `json:"mcp_baseline,omitempty"`

	// savePath is the custom path to save state to (if set)
	savePath string     `json:"-"`
	mu       sync.Mutex `json:"-"`
	// hasUnsavedVerifications is true when CurrentHash updated a record that Save has not written yet.
	hasUnsavedVerifications bool
}

func LoadState() (*SyncState, error) {
	return loadStateFromPath(config.StateFilePath())
}

// LoadStateFromDir loads state from a custom directory (for testing)
func LoadStateFromDir(dir string) (*SyncState, error) {
	statePath := filepath.Join(dir, config.StateFile)
	state, err := loadStateFromPath(statePath)
	if err != nil {
		return nil, err
	}
	state.savePath = statePath
	return state, nil
}

func loadStateFromPath(statePath string) (*SyncState, error) {
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return NewState(), nil
		}
		return nil, fmt.Errorf("failed to read state: %w", err)
	}

	var state SyncState
	if err := json.Unmarshal(data, &state); err != nil {
		// state.json is a regenerable sync cache (hashes, timestamps), not user
		// config. A corrupt cache must never brick push/pull: back it up and start
		// fresh so the next sync simply re-scans, without touching real config.
		backup := fmt.Sprintf("%s.corrupt-%d", statePath, time.Now().Unix())
		if renameErr := os.Rename(statePath, backup); renameErr == nil {
			fmt.Fprintf(os.Stderr, "Warning: state file was corrupt (%v); backed up to %s and starting fresh\n", err, backup)
		} else {
			fmt.Fprintf(os.Stderr, "Warning: state file was corrupt (%v); starting fresh\n", err)
		}
		return NewState(), nil
	}

	if state.Files == nil {
		state.Files = make(map[string]*FileState)
	}

	if err := canonicalizeStateKeys(&state, statePath); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not rewrite state keys to a canonical drive letter (%v); continuing with the keys as recorded\n", err)
	}

	return &state, nil
}

// canonicalizeStateKeys rewrites project keys recorded under an uppercase drive
// letter to the canonical lowercase spelling, once, and saves the result. Keys
// written by an earlier build no longer equal the names the disk walk produces,
// and push compares the two by string: one file would read as both a new upload
// and a deletion of the same remote object, which uploads it and then deletes
// it. The file as it stood is kept beside the new one.
func canonicalizeStateKeys(state *SyncState, statePath string) error {
	needsRewrite := false
	for key := range state.Files {
		if canonicalRelPath(key) != key {
			needsRewrite = true
			break
		}
	}
	if !needsRewrite {
		return nil
	}

	// Keys already canonical are placed first, so a device holding both
	// spellings of one file keeps the entry that matches what it walks today.
	rewritten := make(map[string]*FileState, len(state.Files))
	for key, entry := range state.Files {
		if canonicalRelPath(key) == key {
			rewritten[key] = entry
		}
	}
	rewrittenCount, droppedCount := 0, 0
	for key, entry := range state.Files {
		canonical := canonicalRelPath(key)
		if canonical == key {
			continue
		}
		if _, taken := rewritten[canonical]; taken {
			droppedCount++
			fmt.Fprintf(os.Stderr, "Warning: state recorded both %s and %s; keeping the canonical entry\n", key, canonical)
			continue
		}
		if entry != nil {
			entry.Path = canonical
		}
		rewritten[canonical] = entry
		rewrittenCount++
	}

	// Keep the state as it stood before the first rewrite. A later run must not
	// replace that with an already-rewritten copy, or the original is lost.
	backupPath := statePath + ".bak-drive-letter"
	switch _, err := os.Stat(backupPath); {
	case os.IsNotExist(err):
		previous, readErr := os.ReadFile(statePath)
		if readErr != nil {
			return fmt.Errorf("reading %s to back it up: %w", statePath, readErr)
		}
		if writeErr := os.WriteFile(backupPath, previous, 0600); writeErr != nil {
			return fmt.Errorf("writing %s: %w", backupPath, writeErr)
		}
	case err != nil:
		return fmt.Errorf("checking %s: %w", backupPath, err)
	}

	state.Files = rewritten
	state.savePath = statePath
	if err := state.Save(); err != nil {
		return fmt.Errorf("saving the rewritten state: %w", err)
	}

	fmt.Fprintf(os.Stderr, "Rewrote %d state key(s) to a lowercase drive letter", rewrittenCount)
	if droppedCount > 0 {
		fmt.Fprintf(os.Stderr, ", dropped %d duplicate(s)", droppedCount)
	}
	fmt.Fprintf(os.Stderr, "; the previous state is kept as %s\n", backupPath)
	return nil
}

func NewState() *SyncState {
	hostname, _ := os.Hostname()
	return &SyncState{
		Files:    make(map[string]*FileState),
		DeviceID: hostname,
	}
}

func (s *SyncState) Save() error {
	statePath := s.savePath
	if statePath == "" {
		statePath = config.StateFilePath()
	}

	// Ensure directory exists
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create state directory: %w", err)
	}

	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to serialize state: %w", err)
	}

	// Write atomically: write to a temp file in the same directory, then rename.
	// A crash or concurrent run mid-write can never leave a half-written/corrupt
	// state.json this way (rename is atomic on the same filesystem).
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp state file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op if rename succeeded

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write state: %w", err)
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to set state permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to flush state: %w", err)
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		return fmt.Errorf("failed to write state: %w", err)
	}

	s.mu.Lock()
	s.hasUnsavedVerifications = false
	s.mu.Unlock()
	return nil
}

func (s *SyncState) UpdateFile(relativePath string, info os.FileInfo, hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Files[relativePath] = &FileState{
		Path:    relativePath,
		Hash:    hash,
		Size:    info.Size(),
		ModTime: info.ModTime(),
	}
}

func (s *SyncState) MarkUploaded(relativePath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.Files[relativePath]; ok {
		f.Uploaded = time.Now()
	}
}

func (s *SyncState) GetFile(relativePath string) *FileState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Files[relativePath]
}

func (s *SyncState) RemoveFile(relativePath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.Files, relativePath)
}

// IsEmpty returns true if no files have been synced yet (first sync)
func (s *SyncState) IsEmpty() bool {
	return len(s.Files) == 0 && s.LastSync.IsZero()
}

// GetMCPBaseline returns the last-synced MCP server configs used for three-way merge.
func (s *SyncState) GetMCPBaseline() (MCPServers, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.MCPBaseline) == 0 {
		return nil, nil
	}
	var servers MCPServers
	if err := json.Unmarshal(s.MCPBaseline, &servers); err != nil {
		return nil, fmt.Errorf("failed to parse MCP baseline: %w", err)
	}
	return servers, nil
}

// SetMCPBaseline stores the normalized MCP server configs as the baseline for future merges.
func (s *SyncState) SetMCPBaseline(servers MCPServers) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if servers == nil {
		s.MCPBaseline = nil
		return nil
	}
	data, err := json.Marshal(servers)
	if err != nil {
		return fmt.Errorf("failed to serialize MCP baseline: %w", err)
	}
	s.MCPBaseline = data
	return nil
}

func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// settledRecordAge is how long after a file's recorded modification time its record must have been made for
// CurrentHash to trust it. A write landing within the filesystem's timestamp granularity of the previous write can
// leave the modification time unchanged; two seconds covers FAT, the coarsest filesystem ~/.claude is likely on.
const settledRecordAge = 2 * time.Second

// isSettled reports whether record's hash comes from a read that began more than settledRecordAge after the
// recorded modification time: when the file was last synced (Uploaded) or when CurrentHash last confirmed it
// (HashVerifiedAt). Any write after such a read leaves a later modification time.
func (record *FileState) isSettled() bool {
	return record.Uploaded.Sub(record.ModTime) > settledRecordAge || record.HashVerifiedAt.Sub(record.ModTime) > settledRecordAge
}

// CurrentHash returns the SHA-256 of the file at fullPath, which the state records under relativePath. It returns
// the recorded hash without reading the file when the file's size and modification time still equal the recorded
// ones and the record is settled. Otherwise, and when there is no record, it reads and hashes the file.
//
// A pulled file is recorded moments after it is written, so its record is not settled. When the hash read here
// equals the recorded one and the read began more than settledRecordAge after the file's modification time, the
// record takes the file's size and modification time with HashVerifiedAt set to that moment, which settles it; the
// next Save keeps that, so a later run does not read the file again.
func (s *SyncState) CurrentHash(relativePath, fullPath string) (string, error) {
	record := s.GetFile(relativePath)
	if record == nil || record.Hash == "" {
		return HashFile(fullPath)
	}
	readStart := time.Now()
	info, err := os.Stat(fullPath)
	if err != nil {
		return "", err
	}
	if info.Size() == record.Size && info.ModTime().Equal(record.ModTime) && record.isSettled() {
		return record.Hash, nil
	}
	hash, err := HashFile(fullPath)
	if err != nil {
		return "", err
	}
	if hash == record.Hash && readStart.Sub(info.ModTime()) > settledRecordAge {
		s.recordHashVerified(relativePath, record, info, readStart)
	}
	return hash, nil
}

// recordHashVerified replaces relativePath's record with a copy describing info, verified at verifiedAt, unless
// the record was replaced since CurrentHash read it. Callers may still hold the old record, so it is not changed.
func (s *SyncState) recordHashVerified(relativePath string, record *FileState, info os.FileInfo, verifiedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Files[relativePath] != record {
		return
	}
	verified := *record
	verified.Size = info.Size()
	verified.ModTime = info.ModTime()
	verified.HashVerifiedAt = verifiedAt
	s.Files[relativePath] = &verified
	s.hasUnsavedVerifications = true
}

// HasUnsavedVerifications reports whether CurrentHash updated a record that Save has not written yet.
func (s *SyncState) HasUnsavedVerifications() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasUnsavedVerifications
}

// isWithin reports whether target is root itself or lives underneath it.
// Both are cleaned first so ".." segments cannot slip through.
func isWithin(root, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, "../"))
}

func GetLocalFiles(claudeDir string, syncPaths []string, excludeFn ...func(string) bool) (map[string]os.FileInfo, error) {
	files := make(map[string]os.FileInfo)

	// Use the first exclude function if provided
	var isExcluded func(string) bool
	if len(excludeFn) > 0 && excludeFn[0] != nil {
		isExcluded = excludeFn[0]
	}

	for _, syncPath := range syncPaths {
		fullPath := filepath.Join(claudeDir, syncPath)

		// Sync paths are user-configurable via sync_paths, so a traversing
		// entry could otherwise walk outside the sync root and turn files like
		// ~/.ssh/id_rsa into remote objects. Skip anything that escapes.
		if !isWithin(claudeDir, fullPath) {
			continue
		}

		info, err := os.Stat(fullPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to stat %s: %w", syncPath, err)
		}

		if info.IsDir() {
			err := filepath.Walk(fullPath, func(path string, fi os.FileInfo, err error) error {
				if err != nil {
					return err
				}

				relPath, _ := filepath.Rel(claudeDir, path)
				// Normalize to forward slashes for consistent matching
				relPath = filepath.ToSlash(relPath)

				// Skip excluded directories entirely
				if fi.IsDir() {
					if isExcluded != nil && isExcluded(relPath) {
						return filepath.SkipDir
					}
					return nil
				}
				// Only regular files are synced. The walk reports entries
				// unresolved, so a symlink is skipped, and so is a Windows
				// junction: Go reports one as an irregular file, not a symlink
				// or a directory, and reading it as a file fails with
				// "Incorrect function". Pipes and devices are skipped too.
				if !fi.Mode().IsRegular() {
					return nil
				}
				// Skip excluded files
				if isExcluded != nil && isExcluded(relPath) {
					return nil
				}

				// Record the canonical spelling so a state key always equals
				// what a later walk produces, whichever drive-letter case the
				// folder carries on disk.
				files[canonicalRelPath(relPath)] = fi
				return nil
			})
			if err != nil {
				return nil, fmt.Errorf("failed to walk %s: %w", syncPath, err)
			}
		} else {
			// info comes from os.Stat, which follows a symlink, so a top-level
			// sync path that links to a regular file is synced with its
			// target's content. Anything that is not a regular file is skipped.
			if !info.Mode().IsRegular() {
				continue
			}
			// Skip excluded files
			if isExcluded != nil && isExcluded(syncPath) {
				continue
			}
			files[canonicalRelPath(syncPath)] = info
		}
	}

	return files, nil
}

type FileChange struct {
	Path      string
	Action    string // "add", "modify", "delete"
	LocalHash string
	LocalSize int64
	LocalTime time.Time
}

func (s *SyncState) DetectChanges(claudeDir string, syncPaths []string, excludeFn ...func(string) bool) ([]FileChange, error) {
	var changes []FileChange

	localFiles, err := GetLocalFiles(claudeDir, syncPaths, excludeFn...)
	if err != nil {
		return nil, err
	}

	// Check for new or modified files
	for relPath, info := range localFiles {
		fullPath := filepath.Join(claudeDir, relPath)
		existing := s.GetFile(relPath)
		hash, err := s.CurrentHash(relPath, fullPath)
		if err != nil {
			return nil, fmt.Errorf("failed to hash %s: %w", relPath, err)
		}

		if existing == nil {
			changes = append(changes, FileChange{
				Path:      relPath,
				Action:    "add",
				LocalHash: hash,
				LocalSize: info.Size(),
				LocalTime: info.ModTime(),
			})
		} else if existing.Hash != hash {
			changes = append(changes, FileChange{
				Path:      relPath,
				Action:    "modify",
				LocalHash: hash,
				LocalSize: info.Size(),
				LocalTime: info.ModTime(),
			})
		}
	}

	// Check for deleted files - snapshot keys under lock to avoid race condition
	s.mu.Lock()
	knownPaths := make([]string, 0, len(s.Files))
	for relPath := range s.Files {
		knownPaths = append(knownPaths, relPath)
	}
	s.mu.Unlock()

	for _, relPath := range knownPaths {
		if _, exists := localFiles[relPath]; !exists {
			changes = append(changes, FileChange{
				Path:   relPath,
				Action: "delete",
			})
		}
	}

	return changes, nil
}
