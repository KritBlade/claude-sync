package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// StateKey returns the key the state records the file at fullPath under, as GetLocalFiles produces it: the path
// relative to claudeDir, written with "/", with its project folder in canonical spelling.
func StateKey(claudeDir, fullPath string) (string, error) {
	relativePath, err := filepath.Rel(claudeDir, fullPath)
	if err != nil {
		return "", err
	}
	relativePath = filepath.ToSlash(relativePath)
	if relativePath == "." || relativePath == ".." || strings.HasPrefix(relativePath, "../") {
		return "", fmt.Errorf("%s is not inside %s", fullPath, claudeDir)
	}
	return canonicalRelPath(relativePath), nil
}

// ResolveConflict settles a conflict pull left behind: conflictPath holds the cloud's version of the file at
// originalPath, saved when both had changed. With isKeepingRemote the copy replaces the original; otherwise the
// copy is deleted and the original stays. Either way the state then records the original as holding the cloud's
// version as of when the copy was saved, so the next push uploads the original only when it differs from that
// version (always after keeping a different local one), and the next pull fetches only a newer cloud version.
// Nothing changes when the copy cannot be read.
func (s *SyncState) ResolveConflict(claudeDir, originalPath, conflictPath string, isKeepingRemote bool) error {
	originalKey, err := StateKey(claudeDir, originalPath)
	if err != nil {
		return err
	}
	conflictKey, err := StateKey(claudeDir, conflictPath)
	if err != nil {
		return err
	}
	cloudInfo, err := os.Stat(conflictPath)
	if err != nil {
		return fmt.Errorf("read the conflict copy: %w", err)
	}
	cloudHash, err := HashFile(conflictPath)
	if err != nil {
		return fmt.Errorf("read the conflict copy: %w", err)
	}

	if isKeepingRemote {
		if err := os.Rename(conflictPath, originalPath); err != nil {
			return err
		}
	} else if err := os.Remove(conflictPath); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Pull wrote the copy from the cloud, so its modification time is when this device last had the cloud's version.
	s.Files[originalKey] = &FileState{
		Path:     originalKey,
		Hash:     cloudHash,
		Size:     cloudInfo.Size(),
		ModTime:  cloudInfo.ModTime(),
		Uploaded: cloudInfo.ModTime(),
	}
	// A copy still holding what pull saved was never uploaded, so its record names only a file that is now gone. A
	// copy changed since may have been pushed; its record stays, and the next push deletes that cloud copy.
	if record := s.Files[conflictKey]; record != nil && record.Hash == cloudHash {
		delete(s.Files, conflictKey)
	}
	return nil
}
