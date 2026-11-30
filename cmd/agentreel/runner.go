package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"sync/atomic"
	"time"

	"github.com/Gnanesh-2007/agentreel/internal/firewall"
	"github.com/Gnanesh-2007/agentreel/internal/pricing"
	"github.com/Gnanesh-2007/agentreel/internal/proxy"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
	"github.com/Gnanesh-2007/agentreel/internal/snapshot"
)

// runSpec describes one recorded execution: a plain `run`, or a `fork` (spec.fork != nil).
type runSpec struct {
	dir      string
	command  []string
	cwd      string // where the command runs, and the workspace that gets snapshotted
	oai, ant string
	snap     *snapshot.Snapshotter // nil = no snapshots
	fork     *proxy.ForkConfig
	parent   string
	forkStep int

	// Guardrails (all optional).
	maxCost   float64 // dollars; 0 = unlimited
	prices    *pricing.Table
	guard     *firewall.Detector
	guardMode string // "block" or "warn"
}

type runResult struct {
	run     *runstore.Run
	exit    int
	px      *proxy.Proxy
	tripped string // non-empty when the spend cap stopped the agent
}

// executeRun starts the recording proxy, runs the command with its base URLs pointed at it,
// and finishes the run's metadata and final snapshot.
func executeRun(s runSpec) (*runResult, error) {
	run, err := runstore.Create(s.dir)
	if err != nil {
		return nil, err
	}
	var cmdRef atomic.Pointer[exec.Cmd] // set once the agent is started; the spend cap kills it
	cfg := proxy.Config{
		Run: run, OpenAIUpstream: s.oai, AnthropicUpstream: s.ant, Fork: s.fork,
		Prices: s.prices, Guard: s.guard, GuardMode: s.guardMode,
		Logf: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) },
	}
	if s.maxCost > 0 {
		cfg.Budget = &proxy.Budget{MaxUSD: s.maxCost, OnTrip: func(string) { killTree(cmdRef.Load()) }}
	}
	if s.snap != nil {
		cfg.Snapshot = func() (string, error) {
			id, _, err := s.snap.Take()
			return id, err
		}
	}
	px, err := proxy.New(cfg)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{Handler: px}
	go func() { _ = srv.Serve(ln) }()
	base := "http://" + ln.Addr().String()

	meta := runstore.Meta{
		ID: run.ID, Command: s.command, Cwd: s.cwd, StartedAt: time.Now().UTC(),
		ParentRun: s.parent, ForkStep: s.forkStep,
	}
	if s.snap != nil {
		t0 := time.Now()
		id, m, err := s.snap.Take()
		if err != nil {
			_ = srv.Close()
			return nil, fmt.Errorf("initial snapshot: %w", err)
		}
		meta.Workspace, meta.InitialSnapshot = s.cwd, id
		fmt.Fprintf(os.Stderr, "agentreel: snapshot %s of %s: %d files in %dms\n",
			short(id), s.cwd, len(m.Entries), time.Since(t0).Milliseconds())
	}
	_ = run.WriteMeta(meta)

	cmd := exec.Command(s.command[0], s.command[1:]...)
	cmd.Dir = s.cwd
	prepareCmd(cmd)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(),
		"OPENAI_BASE_URL="+base+"/v1",
		"OPENAI_API_BASE="+base+"/v1",
		"ANTHROPIC_BASE_URL="+base,
		"AGENTREEL_PROXY="+base,
		"AGENTREEL_RUN_ID="+run.ID,
	)

	// Ctrl+C reaches the child through the shared console; we stay alive to finish the recording.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	go func() {
		for range sig {
			interruptTree(cmd)
		}
	}()

	fmt.Fprintf(os.Stderr, "agentreel: recording run %s (proxy %s)\n", run.ID, base)
	exit := 0
	if err := cmd.Start(); err != nil {
		_ = srv.Close()
		return nil, fmt.Errorf("starting %q: %w", s.command[0], err)
	}
	cmdRef.Store(cmd)
	if err := cmd.Wait(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			_ = srv.Close()
			return nil, fmt.Errorf("waiting for %q: %w", s.command[0], err)
		}
		exit = ee.ExitCode()
	}

	// Let in-flight responses finish being written before the proxy goes away.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = srv.Shutdown(shutdownCtx)
	cancel()

	if s.snap != nil {
		if id, _, err := s.snap.Take(); err != nil {
			fmt.Fprintf(os.Stderr, "agentreel: final snapshot failed: %v\n", err)
		} else {
			meta.FinalSnapshot = id
		}
	}
	meta.EndedAt, meta.ExitCode = time.Now().UTC(), exit
	_ = run.WriteMeta(meta)
	return &runResult{run: run, exit: exit, px: px, tripped: px.Tripped()}, nil
}
