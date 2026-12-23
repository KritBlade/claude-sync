package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func sessionPromptLine(text, timestamp string) string {
	return fmt.Sprintf(`{"type":"user","sessionId":"S1","timestamp":%q,"cwd":"/p","message":{"content":%q}}`, timestamp, text)
}

// assistantLine is a session-file line holding no prompt, about length bytes long.
func assistantLine(length int) string {
	return `{"type":"assistant","sessionId":"S1","message":{"content":"` + strings.Repeat("x", length) + `"}}`
}

type promptCacheFixture struct {
	projectsDir string
	sessionPath string
	cachePath   string
}

func newPromptCacheFixture(t *testing.T) promptCacheFixture {
	t.Helper()
	projectsDir := filepath.Join(t.TempDir(), "projects")
	if err := os.MkdirAll(filepath.Join(projectsDir, "-p"), 0o755); err != nil {
		t.Fatal(err)
	}
	return promptCacheFixture{
		projectsDir: projectsDir,
		sessionPath: filepath.Join(projectsDir, "-p", "S1.jsonl"),
		cachePath:   filepath.Join(t.TempDir(), SessionPromptCacheFile),
	}
}

// collect runs one rebuild's prompt collection the way RebuildHistory does: load the cache, collect, save.
func (fixture promptCacheFixture) collect(t *testing.T) ([]string, *RebuildHistoryResult) {
	t.Helper()
	result := &RebuildHistoryResult{}
	cache := loadSessionPromptCache(fixture.cachePath, result)
	prompts, err := cache.collectPrompts(fixture.projectsDir, result)
	if err != nil {
		t.Fatalf("collectPrompts: %v", err)
	}
	if err := cache.save(fixture.cachePath); err != nil {
		t.Fatalf("save: %v", err)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("warnings: %v", result.Warnings)
	}
	displays := make([]string, len(prompts))
	for i, prompt := range prompts {
		displays[i] = prompt.Display
	}
	return displays, result
}

func expectPrompts(t *testing.T, step string, displays, expected []string) {
	t.Helper()
	if !slices.Equal(displays, expected) {
		t.Errorf("%s: prompts = %q, expected %q", step, displays, expected)
	}
}

func expectCounts(t *testing.T, step string, result *RebuildHistoryResult, readInFull, continued, unchanged int) {
	t.Helper()
	if result.SessionFilesReadInFull != readInFull || result.SessionFilesContinued != continued || result.SessionFilesUnchanged != unchanged {
		t.Errorf("%s: read in full %d, continued %d, unchanged %d; expected %d, %d, %d", step,
			result.SessionFilesReadInFull, result.SessionFilesContinued, result.SessionFilesUnchanged, readInFull, continued, unchanged)
	}
}

func lines(parts ...string) string {
	return strings.Join(parts, "\n") + "\n"
}

// After lines are added, only they are read. The prompt in the middle is changed here only to show it is not read
// again; Claude Code never changes earlier lines.
func TestSessionPromptCacheReadsOnlyAddedLines(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	original := lines(
		sessionPromptLine("prompt A", "2026-07-20T00:00:01Z"),
		assistantLine(100_000),
		sessionPromptLine("prompt B", "2026-07-20T00:00:02Z"),
		assistantLine(100_000),
	)
	writeFileAt(t, fixture.sessionPath, original, time.Now().Add(-time.Hour))
	displays, result := fixture.collect(t)
	expectPrompts(t, "first rebuild", displays, []string{"prompt A", "prompt B"})
	expectCounts(t, "first rebuild", result, 1, 0, 0)

	grown := strings.Replace(original, "prompt B", "prompt X", 1) + lines(sessionPromptLine("prompt C", "2026-07-20T00:00:03Z"))
	writeFileAt(t, fixture.sessionPath, grown, time.Now())
	displays, result = fixture.collect(t)
	expectPrompts(t, "after lines were added", displays, []string{"prompt A", "prompt B", "prompt C"})
	expectCounts(t, "after lines were added", result, 0, 1, 0)
}

func TestSessionPromptCacheSkipsAnUnchangedFile(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	modifiedAt := time.Now().Add(-time.Hour)
	content := lines(sessionPromptLine("prompt A", "2026-07-20T00:00:01Z"))
	writeFileAt(t, fixture.sessionPath, content, modifiedAt)
	fixture.collect(t)

	// Same size and modification time: getting the old prompt back shows the file was not read.
	writeFileAt(t, fixture.sessionPath, strings.Replace(content, "prompt A", "prompt X", 1), modifiedAt)
	displays, result := fixture.collect(t)
	expectPrompts(t, "unchanged", displays, []string{"prompt A"})
	expectCounts(t, "unchanged", result, 0, 0, 1)
}

func TestSessionPromptCacheReadsInFullWhenTheStartChanged(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	content := lines(sessionPromptLine("prompt A", "2026-07-20T00:00:01Z"))
	writeFileAt(t, fixture.sessionPath, content, time.Now().Add(-time.Hour))
	fixture.collect(t)

	changed := strings.Replace(content, "prompt A", "prompt X", 1) + lines(sessionPromptLine("prompt C", "2026-07-20T00:00:03Z"))
	writeFileAt(t, fixture.sessionPath, changed, time.Now())
	displays, result := fixture.collect(t)
	expectPrompts(t, "start changed", displays, []string{"prompt X", "prompt C"})
	expectCounts(t, "start changed", result, 1, 0, 0)
}

func TestSessionPromptCacheReadsInFullWhenTheFileShrank(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	writeFileAt(t, fixture.sessionPath, lines(
		sessionPromptLine("prompt A", "2026-07-20T00:00:01Z"),
		sessionPromptLine("prompt B", "2026-07-20T00:00:02Z"),
	), time.Now().Add(-time.Hour))
	fixture.collect(t)

	writeFileAt(t, fixture.sessionPath, lines(sessionPromptLine("prompt A", "2026-07-20T00:00:01Z")), time.Now())
	displays, result := fixture.collect(t)
	expectPrompts(t, "shrank", displays, []string{"prompt A"})
	expectCounts(t, "shrank", result, 1, 0, 0)
}

// A file that changed without growing is read in full, even where its fingerprints still match: the change here
// sits between the two fingerprinted ranges.
func TestSessionPromptCacheReadsInFullWhenRewrittenAtTheSameSize(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	content := lines(
		sessionPromptLine("prompt A", "2026-07-20T00:00:01Z"),
		assistantLine(100_000),
		sessionPromptLine("prompt B", "2026-07-20T00:00:02Z"),
		assistantLine(100_000),
	)
	writeFileAt(t, fixture.sessionPath, content, time.Now().Add(-time.Hour))
	fixture.collect(t)

	writeFileAt(t, fixture.sessionPath, strings.Replace(content, "prompt B", "prompt X", 1), time.Now().Add(-time.Minute))
	displays, result := fixture.collect(t)
	expectPrompts(t, "same size, new time", displays, []string{"prompt A", "prompt X"})
	expectCounts(t, "same size, new time", result, 1, 0, 0)
}

// A last line with no newline may still be being written: it counts every time, but only once it ends is it
// cached, so it is never counted twice.
func TestSessionPromptCacheReadsAnUnfinishedLineUntilItEnds(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	unfinished := lines(sessionPromptLine("prompt A", "2026-07-20T00:00:01Z")) + sessionPromptLine("prompt B", "2026-07-20T00:00:02Z")
	writeFileAt(t, fixture.sessionPath, unfinished, time.Now().Add(-time.Hour))
	displays, _ := fixture.collect(t)
	expectPrompts(t, "first rebuild", displays, []string{"prompt A", "prompt B"})

	displays, result := fixture.collect(t)
	expectPrompts(t, "unchanged", displays, []string{"prompt A", "prompt B"})
	expectCounts(t, "unchanged", result, 0, 0, 1)

	writeFileAt(t, fixture.sessionPath, unfinished+"\n"+lines(sessionPromptLine("prompt C", "2026-07-20T00:00:03Z")), time.Now())
	displays, result = fixture.collect(t)
	expectPrompts(t, "after the line ended", displays, []string{"prompt A", "prompt B", "prompt C"})
	expectCounts(t, "after the line ended", result, 0, 1, 0)
}

// A file read moments after it was written is not trusted by its size and time alone: the next rebuild checks
// its fingerprints, so a change that kept both is still found.
func TestSessionPromptCacheChecksAFileReadMomentsAfterItWasWritten(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	modifiedAt := time.Now()
	content := lines(sessionPromptLine("prompt A", "2026-07-20T00:00:01Z"))
	writeFileAt(t, fixture.sessionPath, content, modifiedAt)
	fixture.collect(t)

	displays, result := fixture.collect(t)
	expectPrompts(t, "unchanged", displays, []string{"prompt A"})
	expectCounts(t, "unchanged", result, 0, 1, 0)

	writeFileAt(t, fixture.sessionPath, strings.Replace(content, "prompt A", "prompt X", 1), modifiedAt)
	displays, result = fixture.collect(t)
	expectPrompts(t, "changed within the same modification time", displays, []string{"prompt X"})
	expectCounts(t, "changed within the same modification time", result, 1, 0, 0)
}

// A line too long to hold is skipped but still counted in the offset the next rebuild continues from.
func TestSessionPromptCacheContinuesAfterALineTooLongToKeep(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	content := lines(
		sessionPromptLine("prompt A", "2026-07-20T00:00:01Z"),
		assistantLine(maxHistoryLineBytes+1024),
		sessionPromptLine("prompt B", "2026-07-20T00:00:02Z"),
	)
	writeFileAt(t, fixture.sessionPath, content, time.Now().Add(-time.Hour))
	displays, _ := fixture.collect(t)
	expectPrompts(t, "first rebuild", displays, []string{"prompt A", "prompt B"})

	writeFileAt(t, fixture.sessionPath, content+lines(sessionPromptLine("prompt C", "2026-07-20T00:00:03Z")), time.Now())
	displays, result := fixture.collect(t)
	expectPrompts(t, "after a line was added", displays, []string{"prompt A", "prompt B", "prompt C"})
	expectCounts(t, "after a line was added", result, 0, 1, 0)
}

func TestSessionPromptCacheDropsDeletedSessionFiles(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	otherPath := filepath.Join(fixture.projectsDir, "-p", "S2.jsonl")
	writeFileAt(t, fixture.sessionPath, lines(sessionPromptLine("prompt A", "2026-07-20T00:00:01Z")), time.Now().Add(-time.Hour))
	writeFileAt(t, otherPath, lines(sessionPromptLine("prompt B", "2026-07-20T00:00:02Z")), time.Now().Add(-time.Hour))
	fixture.collect(t)

	if err := os.Remove(otherPath); err != nil {
		t.Fatal(err)
	}
	displays, _ := fixture.collect(t)
	expectPrompts(t, "after a deletion", displays, []string{"prompt A"})
	saved := loadSessionPromptCache(fixture.cachePath, &RebuildHistoryResult{})
	if _, isKept := saved.SessionFiles["-p/S2.jsonl"]; isKept || len(saved.SessionFiles) != 1 {
		t.Errorf("saved cache keeps %v, expected only -p/S1.jsonl", saved.SessionFiles)
	}
}

// A cache made under other prompt rules is dropped without a warning, and every session file is read in full.
func TestSessionPromptCacheDropsACacheMadeUnderOtherRules(t *testing.T) {
	fixture := newPromptCacheFixture(t)
	writeFileAt(t, fixture.sessionPath, lines(sessionPromptLine("prompt A", "2026-07-20T00:00:01Z")), time.Now().Add(-time.Hour))
	fixture.collect(t)

	saved := loadSessionPromptCache(fixture.cachePath, &RebuildHistoryResult{})
	saved.RulesVersion = sessionPromptRulesVersion + 1
	saved.SessionFiles["-p/S1.jsonl"].Prompts = []HistoryEntry{{Display: "found under other rules"}}
	if err := saved.save(fixture.cachePath); err != nil {
		t.Fatal(err)
	}
	displays, result := fixture.collect(t)
	expectPrompts(t, "other rules", displays, []string{"prompt A"})
	expectCounts(t, "other rules", result, 1, 0, 0)
}

func TestRebuildHistoryRecoversFromADamagedPromptCache(t *testing.T) {
	claudeDir := t.TempDir()
	sessionDir := filepath.Join(claudeDir, "projects", "-p")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFileAt(t, filepath.Join(sessionDir, "S1.jsonl"), lines(sessionPromptLine("prompt A", "2026-07-20T00:00:01Z")), time.Now().Add(-time.Hour))
	cachePath := filepath.Join(t.TempDir(), SessionPromptCacheFile)
	if err := os.WriteFile(cachePath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := RebuildHistory(claudeDir, cachePath)
	if err != nil {
		t.Fatalf("RebuildHistory: %v", err)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "damaged") {
		t.Errorf("warnings = %q, expected one naming the damaged cache", result.Warnings)
	}
	if result.Reconstructed != 1 || result.SessionFilesReadInFull != 1 {
		t.Errorf("result = %+v, expected the session file read in full", result)
	}

	result, err = RebuildHistory(claudeDir, cachePath)
	if err != nil {
		t.Fatalf("second RebuildHistory: %v", err)
	}
	if len(result.Warnings) != 0 || result.SessionFilesUnchanged != 1 || result.Merged != 1 {
		t.Errorf("second result = %+v, expected the saved cache used and history unchanged", result)
	}
}

func TestScanLinesReportsWhereTheLastCompleteLineEnds(t *testing.T) {
	type call struct {
		line         string
		isTerminated bool
	}
	cases := []struct {
		input          string
		expectedCalls  []call
		expectedLength int64
	}{
		{"a\n\n  b  \nc", []call{{"a", true}, {"b", true}, {"c", false}}, int64(len("a\n\n  b  \n"))},
		{"a\nb\n", []call{{"a", true}, {"b", true}}, 4},
		{"", nil, 0},
		{"unfinished", []call{{"unfinished", false}}, 0},
	}
	for _, testCase := range cases {
		var calls []call
		length, err := scanLines(strings.NewReader(testCase.input), func(line []byte, isTerminated bool) {
			calls = append(calls, call{string(line), isTerminated})
		})
		if err != nil {
			t.Fatalf("%q: %v", testCase.input, err)
		}
		if !slices.Equal(calls, testCase.expectedCalls) || length != testCase.expectedLength {
			t.Errorf("%q: calls %v, length %d; expected %v, %d", testCase.input, calls, length, testCase.expectedCalls, testCase.expectedLength)
		}
	}
}
