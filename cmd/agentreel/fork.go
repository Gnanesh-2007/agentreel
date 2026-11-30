package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Gnanesh-2007/agentreel/internal/override"
	"github.com/Gnanesh-2007/agentreel/internal/proxy"
	"github.com/Gnanesh-2007/agentreel/internal/replay"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
	"github.com/Gnanesh-2007/agentreel/internal/snapshot"
)

func readText(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

// loadNormalizer builds the request normalizer: workspace paths plus any regexes (one per line)
// in <dir>/normalize.txt, for volatile text the built-in rules don't know about.
func loadNormalizer(dir string, paths ...string) (*replay.Normalizer, error) {
	n := &replay.Normalizer{WorkspacePaths: paths}
	f, err := os.Open(filepath.Join(dir, "normalize.txt"))
	if err != nil {
		return n, nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		re, err := regexp.Compile(line)
		if err != nil {
			return nil, fmt.Errorf("%s: bad pattern %q: %v", filepath.Join(dir, "normalize.txt"), line, err)
		}
		n.Extra = append(n.Extra, re)
	}
	return n, sc.Err()
}

func cmdFork(args []string) int {
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	from := fs.Int("from", 0, "")
	model := fs.String("model", "", "")
	systemFile := fs.String("system", "", "")
	editFile := fs.String("edit-prompt", "", "")
	injectErr := fs.String("inject-error", "", "")
	onDiverge := fs.String("on-diverge", "fail", "")
	realtime := fs.Bool("realtime", false, "")
	yes := fs.Bool("yes", false, "")
	gf := addGuardFlags(fs)
	wsFlag := fs.String("workspace", "", "")
	force := fs.Bool("force", false, "")
	oai := fs.String("openai-upstream", upstreamFromEnv("OPENAI_BASE_URL", "https://api.openai.com"), "")
	ant := fs.String("anthropic-upstream", upstreamFromEnv("ANTHROPIC_BASE_URL", "https://api.anthropic.com"), "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}
	if *from < 1 {
		return fail("fork needs -from N (the first step to run live, 1 or higher)")
	}
	if *onDiverge != "fail" && *onDiverge != "live" {
		return fail("-on-diverge must be fail or live")
	}
	id := ""
	if len(pos) > 0 {
		id = pos[0]
	}
	here, _ := os.Getwd()
	workspace := absDir(*wsFlag)
	if *wsFlag == "" {
		workspace = here
	}
	if id, err = resolveRunArg(*dir, id, workspace); err != nil {
		return fail("%v", err)
	}
	src, err := runstore.Open(*dir, id)
	if err != nil {
		return fail("%v", err)
	}
	meta, err := src.ReadMeta()
	if err != nil {
		return fail("reading run metadata: %v", err)
	}
	if meta.InitialSnapshot == "" || meta.Workspace == "" {
		return fail("run %s was recorded with -no-snapshots, so there is no disk state to fork from", src.ID)
	}
	if len(meta.Command) == 0 {
		return fail("run %s has no recorded command", src.ID)
	}
	if _, _, err := src.StepSnapshots(*from); err != nil {
		return fail("%v", err)
	}

	ov := override.Options{Model: *model, InjectError: *injectErr}
	if *systemFile != "" {
		if ov.System, err = readText(*systemFile); err != nil {
			return fail("%v", err)
		}
	}
	if *editFile != "" {
		if ov.EditLast, err = readText(*editFile); err != nil {
			return fail("%v", err)
		}
	}
	// A run recorded here forks in its own workspace; one from a bundle (or with -workspace) forks
	// where the user says, defaulting to the current directory.
	elsewhere := meta.Imported || *wsFlag != ""
	if !elsewhere {
		workspace = meta.Workspace
	}
	norm, err := loadNormalizer(absDir(*dir), workspace)
	if err != nil {
		return fail("%v", err)
	}
	var recordedNorm *replay.Normalizer
	if meta.Imported {
		// Its prompts mention the machine it was recorded on, not this one.
		if recordedNorm, err = loadNormalizer(absDir(*dir), meta.OrigWorkspace, meta.OrigCwd); err != nil {
			return fail("%v", err)
		}
	}

	snap := newSnapshotter(*dir, workspace, snapshot.DefaultMaxFileSize>>20)
	store := snap.Store()
	initial, err := store.GetManifest(meta.InitialSnapshot)
	if err != nil {
		return fail("%v", err)
	}
	plan, err := snap.PlanRestore(initial)
	if err != nil {
		return fail("%v", err)
	}

	fmt.Printf("fork %s at step %d\n", src.ID, *from)
	fmt.Printf("  workspace   %s\n", workspace)
	fmt.Printf("  command     %s\n", strings.Join(meta.Command, " "))
	fmt.Printf("  1. restore the workspace to the run's starting state (%d to write, %d to delete)\n", len(plan.Write), len(plan.Delete))
	if len(plan.Withheld) > 0 {
		fmt.Printf("     note: %d file(s) were left out of the bundle because they contained secrets and stay as they are here\n", len(plan.Withheld))
	}
	if *from == 2 {
		fmt.Printf("  2. re-run the command; step 1 is answered from the recording (no API calls, no cost)\n")
	} else {
		fmt.Printf("  2. re-run the command; steps 1-%d are answered from the recording (no API calls, no cost)\n", *from-1)
	}
	fmt.Printf("     (the agent's own tools re-execute for real)\n")
	if d := ov.Describe(true); d != "" {
		fmt.Printf("  3. step %d goes live with: %s\n", *from, d)
	} else {
		fmt.Printf("  3. step %d goes live, unchanged\n", *from)
	}
	if elsewhere && len(plan.Delete) > 0 && !*force {
		return fail("%s holds %d file(s) that are not part of the recording and the fork would delete them.\n"+
			"  Use an empty directory (-workspace DIR), or pass -force if that is what you want.", workspace, len(plan.Delete))
	}
	if !*yes {
		fmt.Println("dry run: nothing changed. Re-run with -yes to fork.")
		return 0
	}

	if !plan.Empty() {
		backup, _, err := snap.Take()
		if err != nil {
			return fail("could not save the current workspace, not forking: %v", err)
		}
		fmt.Printf("current workspace saved as snapshot %s (undo with: agentreel restore -snapshot %s -yes)\n", short(backup), short(backup))
		if err := snap.ApplyRestore(plan); err != nil {
			return fail("restoring the starting state failed part-way: %v", err)
		}
	}

	fc := &proxy.ForkConfig{
		Source: src, ForkStep: *from, Overrides: ov, OnDiverge: *onDiverge, Realtime: *realtime, Normalizer: norm, RecordedNormalizer: recordedNorm,
		Restore: func(snapID string) ([]string, error) {
			m, err := store.GetManifest(snapID)
			if err != nil {
				return nil, err
			}
			p, err := snap.PlanRestore(m)
			if err != nil {
				return nil, err
			}
			var files []string
			for _, e := range p.Write {
				files = append(files, e.Path)
			}
			files = append(files, p.Delete...)
			if len(files) > 50 {
				files = files[:50]
			}
			return files, snap.ApplyRestore(p)
		},
	}
	cwd := workspace
	spec := runSpec{
		dir: *dir, command: meta.Command, cwd: cwd, oai: *oai, ant: *ant,
		snap: snap, fork: fc, parent: src.ID, forkStep: *from,
	}
	if err := gf.apply(&spec, workspace); err != nil {
		return fail("%v", err)
	}
	if spec.guard != nil {
		det := spec.guard
		fc.Redact = func(b []byte) []byte { out, _ := det.RedactJSON(b); return out }
	}
	res, err := executeRun(spec)
	if err != nil {
		return fail("%v", err)
	}
	return summarizeFork(src, res, *from, *dir)
}

func summarizeFork(src *runstore.Run, res *runResult, forkStep int, dir string) int {
	events, _ := res.run.Events()
	var replayed, live int
	var replayMs int64
	var liveIn, liveOut, savedIn, savedOut int
	var drift []string
	for _, e := range events {
		switch e.Origin {
		case "replayed":
			replayed++
			replayMs += e.DurationMs
			savedIn += e.InputTokens
			savedOut += e.OutputTokens
		case "forked", "live":
			live++
			liveIn += e.InputTokens
			liveOut += e.OutputTokens
		}
		drift = append(drift, e.Drift...)
	}

	fmt.Fprintf(os.Stderr, "\nagentreel: fork %s finished (exit %d)\n", res.run.ID, res.exit)
	fmt.Fprintf(os.Stderr, "  replayed  %d step(s) from the recording in %dms, %d in / %d out tokens not re-spent\n", replayed, replayMs, savedIn, savedOut)
	fmt.Fprintf(os.Stderr, "  live      %d step(s), %d in / %d out tokens\n", live, liveIn, liveOut)
	if len(drift) > 0 {
		fmt.Fprintf(os.Stderr, "  drift     replaying produced a different disk state before step %d; restored %d file(s) to the recording\n", forkStep, len(drift))
	}
	if res.px.Diverged() {
		fmt.Fprintf(os.Stderr, "  note      the agent's requests diverged from the recording; later steps ran live\n")
	}
	if f := res.px.Fatal(); f != "" {
		fmt.Fprintf(os.Stderr, "\nagentreel: fork stopped: %s\n", f)
		return 3
	}
	fmt.Fprintf(os.Stderr, "  compare   agentreel compare %s %s\n", src.ID, res.run.ID)
	if code := reportGuard(res); code != 0 {
		return code
	}
	return res.exit
}
