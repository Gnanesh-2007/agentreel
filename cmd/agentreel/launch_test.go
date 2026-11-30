package main

import (
	"strings"
	"testing"
)

func TestDoubleClickHelpTellsYouWhatToDo(t *testing.T) {
	h := doubleClickHelp()
	for _, want := range []string{"command-line tool", "Command Prompt", "cd /d", "agentreel.exe help", "Press Enter"} {
		if !strings.Contains(h, want) {
			t.Errorf("help is missing %q:\n%s", want, h)
		}
	}
}

func TestRunningFromATestIsNotADoubleClick(t *testing.T) {
	// `go test` is started by a shell or the go tool, never by Explorer. If this were wrongly
	// true, running the program with no arguments in a terminal would hang waiting for Enter.
	if launchedFromExplorer() {
		t.Error("launchedFromExplorer reported true under go test")
	}
}
