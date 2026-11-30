package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/Gnanesh-2007/agentreel/internal/provider"
	"github.com/Gnanesh-2007/agentreel/internal/runstore"
	"github.com/Gnanesh-2007/agentreel/internal/snapshot"
)

// replyOf returns the assistant text of one recorded exchange.
func replyOf(run *runstore.Run, e runstore.Event) string {
	ex, err := run.LoadExchange(e.Cassette)
	if err != nil {
		return ""
	}
	var body []byte
	if ex.Response.Streamed {
		for _, c := range ex.Response.Chunks {
			body = append(body, c.Data...)
		}
	} else if len(ex.Response.Body) > 0 {
		body = ex.Response.Body
	} else {
		body = ex.Response.BodyRaw
	}
	return provider.ReplyText(body, ex.Response.Streamed)
}

func clipText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	if s == "" {
		return "-"
	}
	return s
}

type timeline struct {
	run    *runstore.Run
	meta   runstore.Meta
	byStep map[int]runstore.Event
	snaps  map[int][2]string
	max    int
	in     int
	out    int
}

func loadTimeline(dir, id string) (*timeline, error) {
	cwd, _ := os.Getwd()
	id, err := resolveRunArg(dir, id, cwd)
	if err != nil {
		return nil, err
	}
	run, err := runstore.Open(dir, id)
	if err != nil {
		return nil, err
	}
	events, err := run.Events()
	if err != nil {
		return nil, err
	}
	t := &timeline{run: run, byStep: map[int]runstore.Event{}}
	t.meta, _ = run.ReadMeta()
	bySeq := stepSnapshots(events, t.meta)
	t.snaps = map[int][2]string{}
	for _, e := range events {
		t.in += e.InputTokens
		t.out += e.OutputTokens
		if e.Lane != 0 {
			continue
		}
		t.byStep[e.Step] = e
		t.snaps[e.Step] = bySeq[e.Seq]
		t.max = max(t.max, e.Step)
	}
	return t, nil
}

func (t *timeline) files(store *snapshot.Store, step int) string {
	s := t.snaps[step]
	if s[0] == "" || s[1] == "" {
		return "-"
	}
	a, errA := store.GetManifest(s[0])
	b, errB := store.GetManifest(s[1])
	if errA != nil || errB != nil {
		return "-"
	}
	return fmt.Sprint(len(snapshot.Compare(a, b)))
}

func cmdCompare(args []string) int {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	dir := fs.String("dir", ".agentreel", "")
	stat := fs.Bool("stat", false, "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 2 {
		return fail("usage: agentreel compare <run-a> <run-b> [-stat]")
	}
	a, err := loadTimeline(*dir, pos[0])
	if err != nil {
		return fail("%v", err)
	}
	b, err := loadTimeline(*dir, pos[1])
	if err != nil {
		return fail("%v", err)
	}
	store := snapshot.NewStore(absDir(*dir))

	fmt.Printf("A  %s\n", a.run.ID)
	if b.meta.ParentRun == a.run.ID {
		fmt.Printf("B  %s   (fork of A, live from step %d)\n\n", b.run.ID, b.meta.ForkStep)
	} else {
		fmt.Printf("B  %s\n\n", b.run.ID)
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "STEP\tA REPLY\tB REPLY\tA FILES\tB FILES\tB ORIGIN\t")
	for step := 1; step <= max(a.max, b.max); step++ {
		ra, rb := "-", "-"
		origin := "-"
		if e, ok := a.byStep[step]; ok {
			ra = clipText(replyOf(a.run, e), 34)
		}
		if e, ok := b.byStep[step]; ok {
			rb = clipText(replyOf(b.run, e), 34)
			if e.Origin != "" {
				origin = e.Origin
			}
			if e.Override != "" {
				origin += " (" + e.Override + ")"
			}
		}
		marker := " "
		if ra != rb {
			marker = "*"
		}
		fmt.Fprintf(tw, "%s%d\t%s\t%s\t%s\t%s\t%s\t\n", marker, step, ra, rb, a.files(store, step), b.files(store, step), origin)
	}
	_ = tw.Flush()
	fmt.Printf("\n* = the two timelines differ at this step\n")

	var freeIn, freeOut int
	for _, e := range b.byStep {
		if e.Origin == "replayed" {
			freeIn += e.InputTokens
			freeOut += e.OutputTokens
		}
	}
	fmt.Printf("tokens  A: %d in / %d out   B: %d in / %d out (of which replayed free: %d in / %d out)\n",
		a.in, a.out, b.in, b.out, freeIn, freeOut)
	var costA, costB float64
	for _, e := range a.byStep {
		costA += e.CostUSD
	}
	for _, e := range b.byStep {
		costB += e.CostUSD
	}
	fmt.Printf("cost    A: ~%s   B: ~%s (only the live steps are paid for; replayed ones cost $0)\n", usd(costA), usd(costB))

	if a.meta.FinalSnapshot == "" || b.meta.FinalSnapshot == "" {
		return 0
	}
	ma, errA := store.GetManifest(a.meta.FinalSnapshot)
	mb, errB := store.GetManifest(b.meta.FinalSnapshot)
	if errA != nil || errB != nil {
		return 0
	}
	changes := snapshot.Compare(ma, mb)
	if len(changes) == 0 {
		fmt.Println("\nfinal workspaces: identical")
		return 0
	}
	fmt.Printf("\nfinal workspaces differ in %d file(s) (A -> B):\n", len(changes))
	letters := map[snapshot.ChangeKind]string{snapshot.Added: "A", snapshot.Modified: "M", snapshot.Deleted: "D"}
	for _, c := range changes {
		fmt.Printf("  %s  %s\n", letters[c.Kind], c.Path)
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
