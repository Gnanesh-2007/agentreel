package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/Gnanesh-2007/agentreel/internal/bundle"
	"github.com/Gnanesh-2007/agentreel/internal/firewall"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
	"github.com/Gnanesh-2007/agentreel/internal/snapshot"
)

const exitExportBlocked = 5

func isBundlePath(arg string) bool {
	if strings.HasSuffix(arg, ".agenttrace") {
		return true
	}
	st, err := os.Stat(arg)
	return err == nil && !st.IsDir()
}

// resolveRunArg turns a run id or a .agenttrace file into a run id, importing the file first.
// workspace is where an imported run would be forked on this machine.
func resolveRunArg(dir, arg, workspace string) (string, error) {
	if arg == "" || !isBundlePath(arg) {
		return arg, nil
	}
	f, err := os.Open(arg)
	if err != nil {
		return "", err
	}
	defer f.Close()
	res, err := bundle.Import(f, dir, bundle.ImportOptions{Workspace: workspace})
	switch {
	case errors.Is(err, bundle.ErrExists):
		return res.RunID, nil
	case err != nil:
		return "", fmt.Errorf("%s: %w", arg, err)
	}
	fmt.Fprintf(os.Stderr, "agentreel: imported run %s (%d steps) from %s\n", res.RunID, res.Manifest.Steps, arg)
	return res.RunID, nil
}

func cmdExport(args []string) int {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	out := fs.String("o", "", "")
	allow := fs.Bool("allow-redacted", false, "")
	secretsFile := fs.String("secrets-file", "", "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}
	id := ""
	if len(pos) > 0 {
		id = pos[0]
	}
	run, err := runstore.Open(*dir, id)
	if err != nil {
		return fail("%v", err)
	}
	meta, err := run.ReadMeta()
	if err != nil {
		return fail("reading run metadata: %v", err)
	}
	if *out == "" {
		*out = run.ID + ".agenttrace"
	}

	// Look for this machine's own secrets too: .env values of the recorded workspace.
	det := firewall.New()
	if meta.Workspace != "" {
		det.AddEnvDir(meta.Workspace)
	}
	for _, f := range strings.Split(*secretsFile, ",") {
		if f = strings.TrimSpace(f); f != "" {
			if _, err := det.AddEnvFile(f); err != nil {
				return fail("-secrets-file: %v", err)
			}
		}
	}

	tmp := *out + ".partial"
	f, err := os.Create(tmp)
	if err != nil {
		return fail("%v", err)
	}
	m, err := bundle.Export(bundle.ExportOptions{
		Run: run, Store: snapshot.NewStore(absDir(*dir)), Detector: det,
		AllowRedacted: *allow, AgentreelVersion: version, Out: f,
	})
	f.Close()
	if err != nil {
		os.Remove(tmp)
		var se *bundle.SecretsError
		if errors.As(err, &se) {
			fmt.Fprintln(os.Stderr, "agentreel: export blocked: secrets found. Nothing was written.")
			for _, r := range se.Redactions {
				fmt.Fprintf(os.Stderr, "  %s: %s\n", r.Where, strings.Join(r.Findings, "; "))
			}
			for _, w := range se.Withheld {
				fmt.Fprintf(os.Stderr, "  file %s: %s\n", strings.Join(w.Paths, ", "), strings.Join(w.Findings, "; "))
			}
			fmt.Fprintln(os.Stderr, "Re-run with -allow-redacted to export anyway: secrets in messages are replaced, files containing them are left out.")
			return exitExportBlocked
		}
		return fail("%v", err)
	}
	if err := os.Rename(tmp, *out); err != nil {
		os.Remove(tmp)
		return fail("%v", err)
	}

	st, _ := os.Stat(*out)
	fmt.Printf("exported run %s to %s (%s)\n", run.ID, *out, humanSize(st.Size()))
	fmt.Printf("  %d step(s), %d snapshot(s), %d file content(s), models: %s\n", m.Steps, m.Snapshots, m.Blobs, strings.Join(m.Models, ", "))
	if len(m.Redactions) > 0 || len(m.Withheld) > 0 {
		fmt.Printf("  secrets removed: %d place(s) redacted, %d file(s) left out (listed in the bundle's manifest)\n", len(m.Redactions), len(m.Withheld))
	}
	for _, n := range m.Notes {
		fmt.Printf("  note: %s\n", n)
	}
	fmt.Println("  note: recorded prompts and replies are included as they are, apart from detected secrets. Paths from your machine may appear in them. Review before sharing publicly.")
	fmt.Printf("replay it anywhere: agentreel fork %s -from N -workspace <empty dir>\n", *out)
	return 0
}

func cmdImport(args []string) int {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	ws := fs.String("workspace", "", "")
	pos, err := parseInterleaved(fs, args)
	if err != nil || len(pos) != 1 {
		return fail("usage: agentreel import FILE.agenttrace [-workspace DIR]")
	}
	workspace := *ws
	if workspace == "" {
		workspace, _ = os.Getwd()
	}
	f, err := os.Open(pos[0])
	if err != nil {
		return fail("%v", err)
	}
	defer f.Close()
	res, err := bundle.Import(f, *dir, bundle.ImportOptions{Workspace: absDir(workspace)})
	if errors.Is(err, bundle.ErrExists) {
		fmt.Printf("run %s is already imported\n", res.RunID)
		return 0
	}
	if err != nil {
		return fail("%s: %v", pos[0], err)
	}
	fmt.Printf("imported run %s: %d step(s). Try: agentreel steps %s\n", res.RunID, res.Manifest.Steps, res.RunID)
	return 0
}

func cmdInspect(args []string) int {
	if len(args) != 1 {
		return fail("usage: agentreel inspect FILE.agenttrace")
	}
	f, err := os.Open(args[0])
	if err != nil {
		return fail("%v", err)
	}
	defer f.Close()
	m, err := bundle.ReadManifest(f)
	if err != nil {
		return fail("%v", err)
	}
	fmt.Printf("%s: run %s\n", args[0], m.RunID)
	fmt.Printf("  created      %s by agentreel %s (format %d)\n", m.CreatedAt.Format("2006-01-02 15:04:05 UTC"), m.AgentreelVersion, m.FormatVersion)
	fmt.Printf("  command      %s\n", strings.Join(m.Command, " "))
	if m.ParentRun != "" {
		fmt.Printf("  fork of      %s at step %d\n", m.ParentRun, m.ForkStep)
	}
	fmt.Printf("  steps        %d   models: %s\n", m.Steps, strings.Join(m.Models, ", "))
	fmt.Printf("  tokens       %d in / %d out, ~%s\n", m.InputTokens, m.OutputTokens, usd(m.CostUSD))
	fmt.Printf("  contents     %d snapshot(s), %d file content(s)\n", m.Snapshots, m.Blobs)
	if len(m.Redactions)+len(m.Withheld) > 0 {
		fmt.Printf("  redacted     %d place(s); %d file(s) withheld\n", len(m.Redactions), len(m.Withheld))
		for _, w := range m.Withheld {
			fmt.Printf("               withheld: %s\n", strings.Join(w.Paths, ", "))
		}
	}
	for _, n := range m.Notes {
		fmt.Printf("  note         %s\n", n)
	}
	return 0
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}
