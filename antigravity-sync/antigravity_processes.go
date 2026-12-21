package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A pull replaces conversation files, so nothing that holds them open may run meanwhile: Antigravity would
// keep the old file open and later write its WAL into the new one. Two kinds of process hold them:
//   - the Antigravity app, which the user closes;
//   - the agy hub that editor extensions start (agy --hub --app_data_dir=antigravity), which can be stopped
//     with --stop-antigravity. An editor whose Antigravity panel is open starts it again within a second or two.
// The hub lists only the conversations it found in ~/.gemini/antigravity/conversations when it started, so after a
// pull that changed files it has to start again to show them (refreshAntigravityAfterPull).

type antigravityProcess struct {
	processID   int
	description string
	isHub       bool
}

func findAntigravityProcesses() ([]antigravityProcess, error) {
	if runtime.GOOS == "windows" {
		return findWindowsAntigravityProcesses()
	}
	return findUnixAntigravityProcesses()
}

func findUnixAntigravityProcesses() ([]antigravityProcess, error) {
	output, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	var processes []antigravityProcess
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		processID, err := strconv.Atoi(fields[0])
		if err != nil || processID == os.Getpid() {
			continue
		}
		command := strings.Join(fields[1:], " ")
		switch {
		case strings.Contains(command, "Antigravity.app/"):
			processes = append(processes, antigravityProcess{processID: processID, description: "Antigravity app"})
		case filepath.Base(fields[1]) == "agy" && usesAntigravityDataDirectory(fields[2:]):
			processes = append(processes, antigravityProcess{processID: processID, description: "agy hub", isHub: true})
		}
	}
	return processes, nil
}

// usesAntigravityDataDirectory reports whether agy's arguments point it at ~/.gemini/antigravity, the folder
// this tool syncs. A plain agy CLI session uses ~/.gemini/antigravity-cli and is left alone.
func usesAntigravityDataDirectory(arguments []string) bool {
	for i, argument := range arguments {
		if argument == "--app_data_dir=antigravity" || (argument == "--app_data_dir" && i+1 < len(arguments) && arguments[i+1] == "antigravity") {
			return true
		}
	}
	return false
}

// windowsProcessQuery prints the Antigravity app and agy processes, with their command lines, as a JSON array.
// tasklist shows no command lines, and only its arguments tell an agy hub from an agy CLI session. The script
// holds no double quote, so Go's Windows argument quoting passes it to PowerShell unchanged.
const windowsProcessQuery = `[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false; ` +
	`ConvertTo-Json -Compress -InputObject @(Get-CimInstance Win32_Process ` +
	`-Filter 'Name = ''agy.exe'' OR Name = ''Antigravity.exe''' | Select-Object ProcessId, Name, CommandLine)`

type windowsProcess struct {
	ProcessID   int    `json:"ProcessId"`
	Name        string `json:"Name"`
	CommandLine string `json:"CommandLine"`
}

func findWindowsAntigravityProcesses() ([]antigravityProcess, error) {
	output, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", windowsProcessQuery).Output()
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	return parseWindowsProcesses(output, os.Getpid())
}

// parseWindowsProcesses reads windowsProcessQuery's output, leaving out ownProcessID.
func parseWindowsProcesses(output []byte, ownProcessID int) ([]antigravityProcess, error) {
	var listed []windowsProcess
	if err := json.Unmarshal(bytes.TrimSpace(output), &listed); err != nil {
		return nil, fmt.Errorf("read process list: %w", err)
	}
	var processes []antigravityProcess
	for _, process := range listed {
		if process.ProcessID == ownProcessID {
			continue
		}
		switch strings.ToLower(process.Name) {
		case "antigravity.exe":
			processes = append(processes, antigravityProcess{processID: process.ProcessID, description: "Antigravity app"})
		case "agy.exe":
			if usesAntigravityDataDirectory(strings.Fields(process.CommandLine)) {
				processes = append(processes, antigravityProcess{processID: process.ProcessID, description: "agy hub", isHub: true})
			}
		}
	}
	return processes, nil
}

// listAntigravityProcesses and stopAntigravityProcess are the system calls the functions below make; tests
// replace them.
var (
	listAntigravityProcesses = findAntigravityProcesses
	stopAntigravityProcess   = stopProcess
)

// hubExitTimeout is how long ensureAntigravityStopped waits for the hubs it stopped to exit; tests shorten it.
var hubExitTimeout = 10 * time.Second

// ensureAntigravityStopped returns nil when a pull may replace the conversation files. Without shouldStopHub
// that means no Antigravity process runs. With it, the running agy hubs are stopped and waited for, up to
// hubExitTimeout; a hub that an editor panel starts again meanwhile has a new process ID and does not block the
// pull, because it has at most the conversation its panel shows open (on Windows replacing that one fails and is
// reported; elsewhere the hub keeps its old copy) and refreshAntigravityAfterPull restarts it once the files are
// in place. The Antigravity app is never closed for the user.
func ensureAntigravityStopped(shouldStopHub bool) error {
	processes, err := listAntigravityProcesses()
	if err != nil {
		return err
	}
	stoppedHubIDs := map[int]bool{}
	if shouldStopHub {
		for _, process := range processes {
			if process.isHub {
				stoppedHubIDs[process.processID] = true
			}
		}
		stopHubs(processes)
		for deadline := time.Now().Add(hubExitTimeout); ; time.Sleep(500 * time.Millisecond) {
			if processes, err = listAntigravityProcesses(); err != nil {
				return err
			}
			if !includesAnyProcess(processes, stoppedHubIDs) || !time.Now().Before(deadline) {
				break
			}
		}
	}
	blocking := blockingProcesses(processes, shouldStopHub, stoppedHubIDs)
	if len(blocking) == 0 {
		return nil
	}
	hint := "close Antigravity first"
	if !shouldStopHub && hasHub(blocking) {
		hint = "close Antigravity first, or run with --stop-antigravity to stop the agy hub (its editor panel starts it again)"
	}
	return fmt.Errorf("Antigravity is running: %s; %s", describeProcesses(blocking), hint)
}

// blockingProcesses returns the processes a pull must not run beside: the Antigravity app, every hub when hubs
// are not being stopped, and otherwise the hubs that were stopped (stoppedHubIDs) but have not exited yet.
func blockingProcesses(processes []antigravityProcess, shouldStopHub bool, stoppedHubIDs map[int]bool) []antigravityProcess {
	var blocking []antigravityProcess
	for _, process := range processes {
		if process.isHub && shouldStopHub && !stoppedHubIDs[process.processID] {
			continue
		}
		blocking = append(blocking, process)
	}
	return blocking
}

func includesAnyProcess(processes []antigravityProcess, processIDs map[int]bool) bool {
	for _, process := range processes {
		if processIDs[process.processID] {
			return true
		}
	}
	return false
}

// stopHubs stops each agy hub among processes, warning about each it could not stop, and returns those.
func stopHubs(processes []antigravityProcess) []antigravityProcess {
	var notStopped []antigravityProcess
	for _, process := range processes {
		if !process.isHub {
			continue
		}
		if err := stopAntigravityProcess(process.processID); err != nil {
			warnf("stop %s (pid %d): %v", process.description, process.processID, err)
			notStopped = append(notStopped, process)
		}
	}
	return notStopped
}

// refreshAntigravityAfterPull makes Antigravity list what a pull changed. With shouldStopHub it stops the running
// agy hubs, which an open editor panel starts again at once and any other panel when it is next used; the hub
// indexes the conversations folder as it starts. Whatever it leaves running is reported, to be restarted by hand,
// and returned.
func refreshAntigravityAfterPull(shouldStopHub bool, out io.Writer) []antigravityProcess {
	processes, err := listAntigravityProcesses()
	if err != nil {
		warnf("look for running Antigravity processes: %v; restart Antigravity to see the pulled conversations", err)
		return nil
	}
	var leftRunning []antigravityProcess
	stoppedCount := 0
	if shouldStopHub {
		notStopped := stopHubs(processes)
		leftRunning = append(leftRunning, notStopped...)
		for _, process := range processes {
			if process.isHub {
				stoppedCount++
			}
		}
		stoppedCount -= len(notStopped)
	}
	for _, process := range processes {
		if !process.isHub || !shouldStopHub {
			leftRunning = append(leftRunning, process)
		}
	}
	if stoppedCount > 0 {
		fmt.Fprintf(out, "antigravity-sync: restarted %d agy hub(s) so Antigravity lists the pulled conversations (the editor panel starts them again)\n", stoppedCount)
	}
	if len(leftRunning) > 0 {
		warnf("still running from before the pull's changes: %s; restart it to see the pulled conversations", describeProcesses(leftRunning))
	}
	return leftRunning
}

func describeProcesses(processes []antigravityProcess) string {
	var descriptions []string
	for _, process := range processes {
		descriptions = append(descriptions, fmt.Sprintf("%s (pid %d)", process.description, process.processID))
	}
	return strings.Join(descriptions, ", ")
}

func hasHub(processes []antigravityProcess) bool {
	for _, process := range processes {
		if process.isHub {
			return true
		}
	}
	return false
}

// stopProcess sends SIGTERM on Unix. On Windows the hub is a console process with no window, which taskkill
// can end only with /F; SQLite's journal keeps the conversation files consistent when a process ends that way.
func stopProcess(processID int) error {
	if runtime.GOOS == "windows" {
		output, err := exec.Command("taskkill", "/F", "/PID", strconv.Itoa(processID)).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
		}
		return nil
	}
	process, err := os.FindProcess(processID)
	if err != nil {
		return err
	}
	return process.Signal(syscall.SIGTERM)
}
