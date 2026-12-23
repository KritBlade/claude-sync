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
	"time"
)

// Claude Code only ever adds lines to the end of a session file. So rebuild-history keeps, for each session file,
// the prompts found in its complete lines and the offset where those lines end, and the next rebuild reads only
// what was added after that offset. Before continuing a file it checks that the file is still the one it read:
// not smaller, not changed at the same size, and with the same bytes at its start and just before the stored
// offset (the fingerprints). Otherwise the file is read in full again. A change only in the middle of a file,
// leaving both fingerprinted ranges alone, goes unnoticed; Claude Code makes no such change.

// SessionPromptCacheFile is the file in ~/.claude-sync that keeps the prompts found in each session file.
const SessionPromptCacheFile = "session-prompts.json"

// sessionPromptRulesVersion names the rules promptFromSessionLine (with extractDisplay and contentText) uses to
// find prompts. Change it whenever those rules change: a cache made under other rules is dropped, and every
// session file is read in full once.
const sessionPromptRulesVersion = 1

// fingerprintLength is how many bytes each fingerprint of a session file covers.
const fingerprintLength = 64 * 1024

type sessionPromptCache struct {
	RulesVersion int `json:"rules_version"`
	// SessionFiles is keyed by the session file's path under projects/, written with "/".
	SessionFiles map[string]*cachedSessionFile `json:"session_files"`
}

// cachedSessionFile is what the last rebuild found in one session file.
type cachedSessionFile struct {
	Size             int64          `json:"size"`
	ModTime          time.Time      `json:"mod_time"`
	ReadAt           time.Time      `json:"read_at"`      // when the read that recorded Size and ModTime began
	CompleteEnd      int64          `json:"complete_end"` // offset just past the last newline read
	StartFingerprint string         `json:"start_fingerprint"`
	EndFingerprint   string         `json:"end_fingerprint"`
	Prompts          []HistoryEntry `json:"prompts"` // found in the lines before CompleteEnd
}

func newSessionPromptCache() *sessionPromptCache {
	return &sessionPromptCache{RulesVersion: sessionPromptRulesVersion, SessionFiles: map[string]*cachedSessionFile{}}
}

// loadSessionPromptCache returns the cache saved at path, or an empty one when path is empty, the file does not
// exist yet, or it was made under other prompt rules. A file it cannot read or parse also gives an empty cache,
// with a warning in result.
func loadSessionPromptCache(path string, result *RebuildHistoryResult) *sessionPromptCache {
	if path == "" {
		return newSessionPromptCache()
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return newSessionPromptCache()
	}
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("could not read %s, so every session file is read in full: %v", path, err))
		return newSessionPromptCache()
	}
	var cache sessionPromptCache
	if err := json.Unmarshal(data, &cache); err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s is damaged, so every session file is read in full: %v", path, err))
		return newSessionPromptCache()
	}
	if cache.RulesVersion != sessionPromptRulesVersion || cache.SessionFiles == nil {
		return newSessionPromptCache()
	}
	return &cache
}

// collectPrompts returns the prompts in every session file under projectsDir, in file order, reading each file
// only from where the cache says the last rebuild stopped when that is safe. It replaces the cache's entries with
// those for the files it found, so deleted session files drop out.
func (cache *sessionPromptCache) collectPrompts(projectsDir string, result *RebuildHistoryResult) ([]HistoryEntry, error) {
	found := make(map[string]*cachedSessionFile)
	defer func() { cache.SessionFiles = found }()

	projects, err := os.ReadDir(projectsDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", projectsDir, err)
	}

	var entries []HistoryEntry
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		projectDir := filepath.Join(projectsDir, project.Name())
		sessions, err := os.ReadDir(projectDir)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("skipped the session files in %s: %v", projectDir, err))
			continue
		}
		for _, session := range sessions {
			if session.IsDir() || !strings.HasSuffix(session.Name(), ".jsonl") {
				continue
			}
			key := project.Name() + "/" + session.Name()
			path := filepath.Join(projectDir, session.Name())
			prompts, entry, err := cache.sessionFilePrompts(key, path, result)
			if err != nil {
				// One unreadable session file must not abort the rebuild.
				result.Warnings = append(result.Warnings, fmt.Sprintf("skipped %s: %v", path, err))
				continue
			}
			found[key] = entry
			entries = append(entries, prompts...)
		}
	}
	return entries, nil
}

// sessionFilePrompts returns the prompts in the session file at path, which the cache keeps under key, and the
// cache entry describing what was read.
func (cache *sessionPromptCache) sessionFilePrompts(key, path string, result *RebuildHistoryResult) ([]HistoryEntry, *cachedSessionFile, error) {
	readStart := time.Now()
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}

	cached := cache.SessionFiles[key]
	isFromCache := false
	if cached != nil && cached.CompleteEnd <= info.Size() {
		isUnchanged := info.Size() == cached.Size && info.ModTime().Equal(cached.ModTime)
		switch {
		case isUnchanged && cached.ReadAt.Sub(cached.ModTime) > settledRecordAge:
			// Unchanged since a read that began after any write sharing this modification time.
			isFromCache = true
			result.SessionFilesUnchanged++
		case isUnchanged || info.Size() > cached.Size:
			isSame, err := cached.hasSameFingerprints(path)
			if err != nil {
				return nil, nil, err
			}
			if isSame {
				isFromCache = true
				result.SessionFilesContinued++
			}
		}
	}
	if !isFromCache {
		result.SessionFilesReadInFull++
	}

	read := sessionFileRead{}
	var prompts []HistoryEntry
	if isFromCache {
		read.completeEnd = cached.CompleteEnd
		prompts = append(prompts, cached.Prompts...)
	}
	if read.completeEnd < info.Size() {
		if read, err = readSessionFile(path, read.completeEnd); err != nil {
			return nil, nil, err
		}
	}
	prompts = append(prompts, read.completePrompts...)

	entry := &cachedSessionFile{Size: info.Size(), ModTime: info.ModTime(), ReadAt: readStart, CompleteEnd: read.completeEnd, Prompts: prompts}
	if isFromCache && read.completeEnd == cached.CompleteEnd {
		entry.StartFingerprint, entry.EndFingerprint = cached.StartFingerprint, cached.EndFingerprint
	} else if entry.StartFingerprint, entry.EndFingerprint, err = sessionFileFingerprints(path, read.completeEnd); err != nil {
		return nil, nil, err
	}

	// The prompts of an unfinished last line are returned but not cached: the line is read again until it ends.
	all := make([]HistoryEntry, 0, len(prompts)+len(read.trailingPrompts))
	all = append(all, prompts...)
	all = append(all, read.trailingPrompts...)
	return all, entry, nil
}

// hasSameFingerprints reports whether the session file at path still has the bytes this entry fingerprinted.
func (cached *cachedSessionFile) hasSameFingerprints(path string) (bool, error) {
	start, end, err := sessionFileFingerprints(path, cached.CompleteEnd)
	if err != nil {
		return false, err
	}
	return start == cached.StartFingerprint && end == cached.EndFingerprint, nil
}

// sessionFileFingerprints returns the SHA-256 of the session file's first fingerprintLength bytes before end, and of
// the fingerprintLength bytes just before end. A file shorter than end gives fingerprints no full file matches.
func sessionFileFingerprints(path string, end int64) (string, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = f.Close() }()

	start, err := hashFileRange(f, 0, min(end, fingerprintLength))
	if err != nil {
		return "", "", err
	}
	endStart := max(0, end-fingerprintLength)
	last, err := hashFileRange(f, endStart, end-endStart)
	if err != nil {
		return "", "", err
	}
	return start, last, nil
}

// hashFileRange returns the SHA-256 of length bytes of f from offset, followed by how many bytes it found there,
// so a range the file no longer fully holds never matches a full one.
func hashFileRange(f *os.File, offset, length int64) (string, error) {
	h := sha256.New()
	copied, err := io.Copy(h, io.NewSectionReader(f, offset, length))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%d", hex.EncodeToString(h.Sum(nil)), copied), nil
}

// save writes the cache to path, replacing the previous file in one step.
func (cache *sessionPromptCache) save(path string) error {
	data, err := json.Marshal(cache)
	if err != nil {
		return fmt.Errorf("serialize: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".session-prompts-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op after a successful rename

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
