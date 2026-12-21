package main

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	firstHub     = antigravityProcess{processID: 101, description: "agy hub", isHub: true}
	secondHub    = antigravityProcess{processID: 102, description: "agy hub", isHub: true}
	restartedHub = antigravityProcess{processID: 201, description: "agy hub", isHub: true}
	runningApp   = antigravityProcess{processID: 301, description: "Antigravity app"}
)

// fakeProcesses replaces the process list and the stop call for one test. Each list call returns the next of
// listings, the last one repeating. It returns the process IDs the code stopped; stopping one of
// unstoppableIDs fails.
func fakeProcesses(t *testing.T, listings [][]antigravityProcess, unstoppableIDs ...int) *[]int {
	t.Helper()
	originalList, originalStop, originalTimeout := listAntigravityProcesses, stopAntigravityProcess, hubExitTimeout
	t.Cleanup(func() {
		listAntigravityProcesses, stopAntigravityProcess, hubExitTimeout = originalList, originalStop, originalTimeout
	})
	hubExitTimeout = 0
	listCalls := 0
	listAntigravityProcesses = func() ([]antigravityProcess, error) {
		listing := listings[min(listCalls, len(listings)-1)]
		listCalls++
		return listing, nil
	}
	stopped := &[]int{}
	stopAntigravityProcess = func(processID int) error {
		if slices.Contains(unstoppableIDs, processID) {
			return errors.New("access denied")
		}
		*stopped = append(*stopped, processID)
		return nil
	}
	return stopped
}

// An editor with its Antigravity panel open starts the hub again at once; that new hub must not stop the pull.
func TestEnsureAntigravityStoppedAllowsAHubStartedAgainByThePanel(t *testing.T) {
	stopped := fakeProcesses(t, [][]antigravityProcess{{firstHub, secondHub}, {restartedHub}})
	if err := ensureAntigravityStopped(true); err != nil {
		t.Fatalf("ensureAntigravityStopped: %v", err)
	}
	if !slices.Equal(*stopped, []int{101, 102}) {
		t.Errorf("stopped %v, expected both running hubs", *stopped)
	}
}

func TestEnsureAntigravityStoppedRefusesWithoutStoppingHubs(t *testing.T) {
	stopped := fakeProcesses(t, [][]antigravityProcess{{firstHub}})
	err := ensureAntigravityStopped(false)
	if err == nil || !strings.Contains(err.Error(), "--stop-antigravity") {
		t.Errorf("error = %v, expected a refusal naming --stop-antigravity", err)
	}
	if len(*stopped) != 0 {
		t.Errorf("stopped %v without --stop-antigravity", *stopped)
	}
}

func TestEnsureAntigravityStoppedRefusesWhileTheAppRuns(t *testing.T) {
	fakeProcesses(t, [][]antigravityProcess{{firstHub, runningApp}, {runningApp}})
	start := time.Now()
	err := ensureAntigravityStopped(true)
	if err == nil || !strings.Contains(err.Error(), "Antigravity app (pid 301)") {
		t.Errorf("error = %v, expected a refusal naming the app", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("waited %v for an app that is never stopped", elapsed)
	}
}

func TestEnsureAntigravityStoppedRefusesAHubThatKeepsRunning(t *testing.T) {
	fakeProcesses(t, [][]antigravityProcess{{firstHub}}, firstHub.processID)
	if err := ensureAntigravityStopped(true); err == nil || !strings.Contains(err.Error(), "agy hub (pid 101)") {
		t.Errorf("error = %v, expected a refusal naming the hub that could not be stopped", err)
	}
}

// The hub lists only the conversations it found when it started, so after a pull it is stopped again.
func TestRefreshAntigravityAfterPullRestartsTheHubs(t *testing.T) {
	stopped := fakeProcesses(t, [][]antigravityProcess{{firstHub, secondHub}})
	out := &bytes.Buffer{}
	if leftRunning := refreshAntigravityAfterPull(true, out); len(leftRunning) != 0 {
		t.Errorf("left running %v", leftRunning)
	}
	if !slices.Equal(*stopped, []int{101, 102}) {
		t.Errorf("stopped %v, expected both hubs", *stopped)
	}
	if !strings.Contains(out.String(), "restarted 2 agy hub(s)") {
		t.Errorf("output %q does not report the restart", out.String())
	}
}

func TestRefreshAntigravityAfterPullReportsWhatItLeavesRunning(t *testing.T) {
	stopped := fakeProcesses(t, [][]antigravityProcess{{firstHub, secondHub, runningApp}}, secondHub.processID)
	out := &bytes.Buffer{}
	leftRunning := refreshAntigravityAfterPull(true, out)
	if !reflect.DeepEqual(leftRunning, []antigravityProcess{secondHub, runningApp}) {
		t.Errorf("left running %v, expected the hub that could not be stopped and the app", leftRunning)
	}
	if !slices.Equal(*stopped, []int{101}) || !strings.Contains(out.String(), "restarted 1 agy hub(s)") {
		t.Errorf("stopped %v, output %q", *stopped, out.String())
	}

	stopped = fakeProcesses(t, [][]antigravityProcess{{firstHub}})
	if leftRunning := refreshAntigravityAfterPull(false, &bytes.Buffer{}); !reflect.DeepEqual(leftRunning, []antigravityProcess{firstHub}) || len(*stopped) != 0 {
		t.Errorf("without --stop-antigravity: left running %v, stopped %v", leftRunning, *stopped)
	}
}

func TestParseWindowsProcessesKeepsHubsAndAppOnly(t *testing.T) {
	output := []byte(`[` +
		`{"ProcessId":50936,"Name":"agy.exe","CommandLine":"C:\\Users\\Someone\\.gemini\\bin\\agy.exe --hub --hub-port=5229 --app_data_dir=antigravity --add-dir=h:\\Github\\Dev\\Project"},` +
		`{"ProcessId":46264,"Name":"agy.exe","CommandLine":"\"C:\\Program Files\\agy\\agy.exe\" --hub --app_data_dir antigravity"},` +
		`{"ProcessId":31000,"Name":"agy.exe","CommandLine":"C:\\Users\\Someone\\.gemini\\bin\\agy.exe"},` +
		`{"ProcessId":32000,"Name":"agy.exe","CommandLine":null},` +
		`{"ProcessId":33000,"Name":"Antigravity.exe","CommandLine":"C:\\Programs\\Antigravity\\Antigravity.exe"},` +
		`{"ProcessId":72944,"Name":"agy.exe","CommandLine":"agy.exe --hub --app_data_dir=antigravity"}` +
		`]` + "\r\n")

	processes, err := parseWindowsProcesses(output, 72944)
	if err != nil {
		t.Fatalf("parseWindowsProcesses: %v", err)
	}
	expected := []antigravityProcess{
		{processID: 50936, description: "agy hub", isHub: true},
		{processID: 46264, description: "agy hub", isHub: true},
		{processID: 33000, description: "Antigravity app"},
	}
	if !reflect.DeepEqual(processes, expected) {
		t.Errorf("processes = %+v, expected %+v", processes, expected)
	}
}

func TestParseWindowsProcessesReadsAnEmptyList(t *testing.T) {
	processes, err := parseWindowsProcesses([]byte("[]\r\n"), 1)
	if err != nil {
		t.Fatalf("parseWindowsProcesses: %v", err)
	}
	if len(processes) != 0 {
		t.Errorf("processes = %+v, expected none", processes)
	}
}

func TestParseWindowsProcessesRejectsOtherOutput(t *testing.T) {
	if _, err := parseWindowsProcesses([]byte("Get-CimInstance : Access denied"), 1); err == nil {
		t.Error("expected an error for output that is not a JSON array")
	}
}
