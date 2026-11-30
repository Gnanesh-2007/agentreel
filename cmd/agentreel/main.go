// Command agentreel records AI agent runs: LLM calls through a local reverse proxy (M1)
// and workspace snapshots at every step boundary (M2).
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/Gnanesh-2007/agentreel/internal/runstore"
	"github.com/Gnanesh-2007/agentreel/internal/snapshot"
)

// version is set at build time for releases: go build -ldflags "-X main.version=0.1.2".
// A plain `go build` reports "dev".
var version = "dev"

// usage is the help text, headed by the version.
func usage() string { return "agentreel " + version + "\n" + usageBody }

const usageBody = `
Usage:
  agentreel run [flags] -- <command...>        run a command, recording LLM calls and workspace snapshots
  agentreel steps [run-id|latest]              list the recorded steps of a run
  agentreel diff [run-id] <step> [-stat]       files changed during a step (0 = nothing before the first step)
  agentreel restore [run-id] <step> [flags]    put the workspace back to the state before a step
  agentreel fork [run-id] -from N [flags]      replay steps 1..N-1 from the recording, go live at step N
  agentreel compare <run-a> <run-b>            side-by-side timelines and final file differences
  agentreel export [run-id] [-o FILE]          pack a run into one shareable .agenttrace file
  agentreel import FILE.agenttrace             unpack a bundle into this .agentreel
  agentreel inspect FILE.agenttrace            show what a bundle contains without unpacking it
  (anywhere a run-id is accepted, a .agenttrace file works too and is imported on the fly)
  agentreel runs                               list recorded runs
  agentreel version

Flags for run:
  -dir DIR                  where runs are stored (default ./.agentreel)
  -openai-upstream URL      default: $OPENAI_BASE_URL (minus /v1) or https://api.openai.com
  -anthropic-upstream URL   default: $ANTHROPIC_BASE_URL or https://api.anthropic.com
  -no-snapshots             record LLM calls only
  -max-file-size MB         larger files are listed but not stored (default 25)
  -max-cost USD             hard spend cap: stop the agent once estimated spend reaches it (0 = off)
  -prices FILE              JSON price table replacing the built-in approximate one
  -secrets block|warn|off   scan outgoing requests for .env values and known key formats (default block)
  -secrets-file A,B         extra .env-style files to guard

Flags for restore:
  -after           restore the state after the step instead of before it
  -snapshot ID     restore a specific snapshot id instead of a step
  -workspace DIR   directory to restore (default: the run's workspace)
  -yes             actually apply; without it restore only shows what it would do

Flags for export:
  -o FILE            output file (default <run-id>.agenttrace)
  -allow-redacted    export even if secrets were found: they are replaced in messages, and files
                     containing them are left out. Without it, any finding blocks the export (exit 5).
  -secrets-file A,B  extra .env-style files whose values must not leave the machine

Flags for fork:
  -workspace DIR        where to restore and re-run (required for a bundle from another machine, use an empty dir)
  -force                allow deleting files in the workspace that the recording does not have
  -from N               first step to run live (required); steps before it cost nothing
  -model M              use this model for step N and after
  -system FILE          replace the system prompt for step N and after
  -edit-prompt FILE     replace the text of the last message, step N only
  -inject-error MSG     replace the last tool result with this error, step N only
  -on-diverge fail|live what to do if the agent's requests stop matching the recording (default fail)
  -realtime             replay streamed responses with their original timing
  -yes                  actually fork; without it only the plan is shown
  Volatile text that changes between runs can be masked with regexes, one per line, in .agentreel/normalize.txt.

Snapshots skip .git, .agentreel, node_modules, __pycache__, .venv, secret files (.env and
.env.* except templates, *.pem, id_rsa, id_ed25519), everything in .gitignore, and anything in
.agentreelignore (same syntax; "!" re-includes, e.g. "!.env").
`

func main() {
	if len(os.Args) < 2 {
		if launchedFromExplorer() {
			showDoubleClickHelp()
			os.Exit(0)
		}
		fmt.Fprint(os.Stderr, usage())
		os.Exit(2)
	}
	var code int
	switch os.Args[1] {
	case "run":
		code = cmdRun(os.Args[2:])
	case "steps":
		code = cmdSteps(os.Args[2:])
	case "diff":
		code = cmdDiff(os.Args[2:])
	case "fork":
		code = cmdFork(os.Args[2:])
	case "export":
		code = cmdExport(os.Args[2:])
	case "import":
		code = cmdImport(os.Args[2:])
	case "inspect":
		code = cmdInspect(os.Args[2:])
	case "compare":
		code = cmdCompare(os.Args[2:])
	case "restore":
		code = cmdRestore(os.Args[2:])
	case "runs":
		code = cmdRuns(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println("agentreel", version)
	case "help", "-h", "--help":
		fmt.Print(usage())
	default:
		fmt.Fprintf(os.Stderr, "agentreel: unknown command %q\n\n%s", os.Args[1], usage())
		code = 2
	}
	os.Exit(code)
}

func fail(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "agentreel: "+format+"\n", args...)
	return 1
}

// usd formats a dollar amount so that small ones (a few tokens' worth) are not shown as $0.0000.
func usd(c float64) string {
	switch {
	case c == 0:
		return "$0"
	case c < 0.0001:
		return fmt.Sprintf("$%.6f", c)
	}
	return fmt.Sprintf("$%.4f", c)
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// upstreamFromEnv reuses a custom base URL the user already had (Azure, Ollama, a gateway)
// as the proxy's upstream, so recording does not change where requests really go.
func upstreamFromEnv(envVar, def string) string {
	v := strings.TrimRight(os.Getenv(envVar), "/")
	if v == "" {
		return def
	}
	return strings.TrimSuffix(v, "/v1") // clients append /v1/... themselves
}

// parseInterleaved lets flags appear before or after positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func absDir(dir string) string {
	if a, err := filepath.Abs(dir); err == nil {
		return a
	}
	return dir
}

// newSnapshotter snapshots workspace into the store under dir, keeping the store itself out of the snapshot.
func newSnapshotter(dir, workspace string, maxMB int) *snapshot.Snapshotter {
	store := absDir(dir)
	var extra []string
	if rel, ok := snapshot.UnderWorkspace(workspace, store); ok {
		extra = []string{"/" + rel + "/"}
	}
	return snapshot.New(snapshot.NewStore(store), snapshot.Options{
		Workspace: workspace, MaxFileSize: int64(maxMB) << 20, ExtraIgnore: extra,
	})
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	oai := fs.String("openai-upstream", upstreamFromEnv("OPENAI_BASE_URL", "https://api.openai.com"), "")
	ant := fs.String("anthropic-upstream", upstreamFromEnv("ANTHROPIC_BASE_URL", "https://api.anthropic.com"), "")
	noSnap := fs.Bool("no-snapshots", false, "")
	maxMB := fs.Int("max-file-size", 25, "")
	gf := addGuardFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	command := fs.Args()
	if len(command) == 0 {
		fmt.Fprintln(os.Stderr, "agentreel run: missing command, e.g. agentreel run -- python agent.py")
		return 2
	}

	cwd, _ := os.Getwd()
	spec := runSpec{dir: *dir, command: command, cwd: cwd, oai: *oai, ant: *ant}
	if !*noSnap {
		spec.snap = newSnapshotter(*dir, cwd, *maxMB)
	}
	if err := gf.apply(&spec, cwd); err != nil {
		return fail("%v", err)
	}
	res, err := executeRun(spec)
	if err != nil {
		return fail("%v", err)
	}

	events, _ := res.run.Events()
	if len(events) == 0 {
		fmt.Fprintf(os.Stderr, "agentreel: run %s finished, but no LLM calls were captured.\n"+
			"  The agent may ignore OPENAI_BASE_URL / ANTHROPIC_BASE_URL, or use an endpoint we don't record yet.\n", res.run.ID)
	} else {
		fmt.Fprintf(os.Stderr, "agentreel: run %s finished (exit %d), %d LLM step(s) recorded. See: agentreel steps %s\n",
			res.run.ID, res.exit, len(events), res.run.ID)
	}
	if code := reportGuard(res); code != 0 {
		return code
	}
	return res.exit
}

// stepSnapshots finds the before/after snapshot ids of each lane-0 event.
func stepSnapshots(events []runstore.Event, meta runstore.Meta) map[int][2]string {
	var lane0 []runstore.Event
	for _, e := range events {
		if e.Lane == 0 {
			lane0 = append(lane0, e)
		}
	}
	out := map[int][2]string{}
	for i, e := range lane0 {
		after := meta.FinalSnapshot
		if i+1 < len(lane0) {
			after = lane0[i+1].SnapshotBefore
		}
		out[e.Seq] = [2]string{e.SnapshotBefore, after}
	}
	return out
}

func cmdSteps(args []string) int {
	fs := flag.NewFlagSet("steps", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}
	id := ""
	if len(pos) > 0 {
		id = pos[0]
	}
	cwd, _ := os.Getwd()
	if id, err = resolveRunArg(*dir, id, cwd); err != nil {
		return fail("%v", err)
	}
	run, err := runstore.Open(*dir, id)
	if err != nil {
		return fail("%v", err)
	}
	events, err := run.Events()
	if err != nil {
		return fail("%v", err)
	}
	meta, _ := run.ReadMeta()
	if len(meta.Command) > 0 {
		fmt.Printf("run %s  $ %s\n\n", run.ID, strings.Join(meta.Command, " "))
	}
	if len(events) == 0 {
		fmt.Println("no steps recorded")
		return 0
	}
	store := snapshot.NewStore(absDir(*dir))
	snaps := stepSnapshots(events, meta)

	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "STEP\tLANE\tPROVIDER\tMODEL\tIN\tOUT\tCOST\tSTATUS\tTIME\tSTREAM\tFILES\tNOTE")
	var in, out int
	var cost float64
	approx := false
	for _, e := range events {
		files := "-"
		if s, ok := snaps[e.Seq]; ok && s[0] != "" && s[1] != "" {
			a, errA := store.GetManifest(s[0])
			b, errB := store.GetManifest(s[1])
			if errA == nil && errB == nil {
				files = strconv.Itoa(len(snapshot.Compare(a, b)))
			}
		}
		note := strings.TrimSpace(strings.Join([]string{e.Origin, e.Override, e.CostNote, e.Error}, " "))
		if len(e.Findings) > 0 {
			note = strings.TrimSpace(note + " secrets: " + strings.Join(e.Findings, "; "))
		}
		fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t%d\t%d\t%s\t%d\t%dms\t%v\t%s\t%s\n",
			e.Step, e.Lane, e.Provider, e.Model, e.InputTokens, e.OutputTokens, usd(e.CostUSD), e.Status, e.DurationMs, e.Streamed, files, note)
		in += e.InputTokens
		out += e.OutputTokens
		cost += e.CostUSD
		approx = approx || e.CostNote != ""
	}
	_ = tw.Flush()
	suffix := ""
	if approx {
		suffix = " (some steps estimated or priced with the fallback)"
	}
	fmt.Printf("\n%d call(s), %d input / %d output tokens, ~%s%s\n", len(events), in, out, usd(cost), suffix)
	return 0
}

// openRunStep resolves "[run-id] <step>" positional arguments.
func openRunStep(dir string, pos []string) (*runstore.Run, int, error) {
	switch len(pos) {
	case 1, 2:
		id, stepArg := "", pos[0]
		if len(pos) == 2 {
			id, stepArg = pos[0], pos[1]
		}
		step, err := strconv.Atoi(stepArg)
		if err != nil || step < 0 {
			return nil, 0, fmt.Errorf("step must be a number >= 0, got %q", stepArg)
		}
		cwd, _ := os.Getwd()
		if id, err = resolveRunArg(dir, id, cwd); err != nil {
			return nil, 0, err
		}
		run, err := runstore.Open(dir, id)
		return run, step, err
	}
	return nil, 0, errors.New("expected: [run-id] <step>")
}

func cmdDiff(args []string) int {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	stat := fs.Bool("stat", false, "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}
	run, step, err := openRunStep(*dir, pos)
	if err != nil {
		return fail("%v", err)
	}
	beforeID, afterID, err := run.StepSnapshots(step)
	if err != nil {
		return fail("%v", err)
	}
	store := snapshot.NewStore(absDir(*dir))
	a, err := store.GetManifest(beforeID)
	if err != nil {
		return fail("%v", err)
	}
	b, err := store.GetManifest(afterID)
	if err != nil {
		return fail("%v", err)
	}
	changes := snapshot.Compare(a, b)
	fmt.Printf("run %s, step %d: %s -> %s, %d file(s) changed\n", run.ID, step, short(beforeID), short(afterID), len(changes))
	for _, c := range changes {
		fmt.Printf("%s  %s\n", map[snapshot.ChangeKind]string{snapshot.Added: "A", snapshot.Modified: "M", snapshot.Deleted: "D"}[c.Kind], c.Path)
	}
	if *stat {
		return 0
	}
	for _, c := range changes {
		text, err := store.FileDiff(c)
		if err != nil {
			return fail("%v", err)
		}
		fmt.Printf("\n%s", text)
	}
	return 0
}

func cmdRestore(args []string) int {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	after := fs.Bool("after", false, "")
	snapID := fs.String("snapshot", "", "")
	workspace := fs.String("workspace", "", "")
	yes := fs.Bool("yes", false, "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}

	store := snapshot.NewStore(absDir(*dir))
	target, ws, label := *snapID, *workspace, ""
	if target != "" {
		label = "snapshot " + short(target)
	} else {
		run, step, err := openRunStep(*dir, pos)
		if err != nil {
			return fail("%v", err)
		}
		before, afterID, err := run.StepSnapshots(step)
		if err != nil {
			return fail("%v", err)
		}
		target, label = before, fmt.Sprintf("run %s, before step %d", run.ID, step)
		if *after {
			target, label = afterID, fmt.Sprintf("run %s, after step %d", run.ID, step)
		}
		if ws == "" {
			if meta, err := run.ReadMeta(); err == nil {
				ws = meta.Workspace
			}
		}
	}
	if ws == "" {
		ws, _ = os.Getwd()
	}
	ws = absDir(ws)

	m, err := store.GetManifest(target)
	if err != nil {
		return fail("%v", err)
	}
	snap := newSnapshotter(*dir, ws, snapshot.DefaultMaxFileSize>>20)
	plan, err := snap.PlanRestore(m)
	if err != nil {
		return fail("%v", err)
	}

	fmt.Printf("restore %s into %s\n", label, ws)
	const show = 40
	n := 0
	for _, e := range plan.Write {
		if n++; n <= show {
			fmt.Printf("  write   %s\n", e.Path)
		}
	}
	for _, p := range plan.Delete {
		if n++; n <= show {
			fmt.Printf("  delete  %s\n", p)
		}
	}
	if n > show {
		fmt.Printf("  ... and %d more\n", n-show)
	}
	fmt.Printf("%d to write, %d to delete, %d already identical\n", len(plan.Write), len(plan.Delete), plan.Unchanged)
	if plan.Empty() {
		fmt.Println("workspace already matches; nothing to do")
		return 0
	}
	if !*yes {
		fmt.Println("dry run: nothing changed. Re-run with -yes to apply.")
		return 0
	}

	// Save the current state first so a restore can itself be undone.
	if backup, _, err := snap.Take(); err != nil {
		return fail("could not save current state, not restoring: %v", err)
	} else {
		fmt.Printf("current state saved as snapshot %s (undo with: agentreel restore -snapshot %s -yes)\n", short(backup), short(backup))
	}
	if err := snap.ApplyRestore(plan); err != nil {
		return fail("restore failed part-way: %v", err)
	}
	if check, err := snap.PlanRestore(m); err != nil || !check.Empty() {
		return fail("restore finished but workspace does not match the snapshot (%v)", err)
	}
	fmt.Println("restored; workspace matches the snapshot")
	return 0
}

func cmdRuns(args []string) int {
	fs := flag.NewFlagSet("runs", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ids, err := runstore.List(*dir)
	if err != nil || len(ids) == 0 {
		fmt.Println("no recorded runs")
		return 0
	}
	for _, id := range ids {
		run, _ := runstore.Open(*dir, id)
		evs, _ := run.Events()
		cmdline := ""
		if m, err := run.ReadMeta(); err == nil {
			cmdline = strings.Join(m.Command, " ")
		}
		fork := ""
		if m, err := run.ReadMeta(); err == nil && m.ParentRun != "" {
			fork = fmt.Sprintf("  (fork of %s at step %d)", m.ParentRun, m.ForkStep)
		}
		fmt.Printf("%s  %2d steps  %s%s\n", id, len(evs), cmdline, fork)
	}
	return 0
}
