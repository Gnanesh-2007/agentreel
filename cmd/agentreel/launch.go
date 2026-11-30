package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
)

// doubleClickHelp is what someone sees if they double-click the exe: agentreel has no window of
// its own, so say how to use it and wait, instead of flashing and vanishing.
func doubleClickHelp() string {
	dir := "<the folder this file is in>"
	if exe, err := os.Executable(); err == nil {
		dir = filepath.Dir(exe)
	}
	return fmt.Sprintf(`agentreel %s

agentreel is a command-line tool, so it has no window of its own.

To use it:
  1. Open Command Prompt: press the Windows key, type  cmd  and press Enter.
  2. Go to this folder:
       cd /d "%s"
  3. Run:
       agentreel.exe help

More: https://github.com/Gnanesh-2007/agentreel

Press Enter to close this window.
`, version, dir)
}

func showDoubleClickHelp() {
	fmt.Print(doubleClickHelp())
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}
