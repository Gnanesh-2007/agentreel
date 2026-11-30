//go:build windows

package main

import (
	"os/exec"
	"strconv"
)

// The agent shares our console, so Ctrl+C already reaches it.
func prepareCmd(cmd *exec.Cmd) {}

func interruptTree(cmd *exec.Cmd) {}

// killTree stops the agent and everything it started (shells, tools, subagents).
func killTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
}
