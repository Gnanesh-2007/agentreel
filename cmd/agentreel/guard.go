package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Gnanesh-2007/agentreel/internal/firewall"
	"github.com/Gnanesh-2007/agentreel/internal/pricing"
)

// Exit codes beyond the agent's own: 3 = fork stopped, 4 = spend cap.
const exitSpendCap = 4

type guardFlags struct {
	maxCost     *float64
	prices      *string
	secrets     *string
	secretsFile *string
}

func addGuardFlags(fs *flag.FlagSet) *guardFlags {
	return &guardFlags{
		maxCost:     fs.Float64("max-cost", 0, ""),
		prices:      fs.String("prices", "", ""),
		secrets:     fs.String("secrets", "block", ""),
		secretsFile: fs.String("secrets-file", "", ""),
	}
}

// apply configures the spend cap and the secret firewall on spec for a command running in workspace.
func (g *guardFlags) apply(spec *runSpec, workspace string) error {
	if *g.maxCost < 0 {
		return fmt.Errorf("-max-cost must not be negative")
	}
	spec.maxCost = *g.maxCost
	if *g.prices != "" {
		t, err := pricing.Load(*g.prices)
		if err != nil {
			return err
		}
		spec.prices = t
	}
	if spec.maxCost > 0 {
		src := "built-in approximate prices; check them or pass -prices"
		if *g.prices != "" {
			src = "prices from " + *g.prices
		}
		fmt.Fprintf(os.Stderr, "agentreel: spend cap $%s (%s)\n", strconv.FormatFloat(spec.maxCost, 'f', -1, 64), src)
	}

	mode := *g.secrets
	if mode != "block" && mode != "warn" && mode != "off" {
		return fmt.Errorf("-secrets must be block, warn or off")
	}
	if mode == "off" {
		return nil
	}
	d := firewall.New()
	files, n := d.AddEnvDir(workspace)
	for _, f := range strings.Split(*g.secretsFile, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		k, err := d.AddEnvFile(f)
		if err != nil {
			return fmt.Errorf("-secrets-file: %w", err)
		}
		files, n = append(files, f), n+k
	}
	spec.guard, spec.guardMode = d, mode
	where := "no .env files found"
	if len(files) > 0 {
		where = fmt.Sprintf("%d secret(s) from %s", n, strings.Join(files, ", "))
	}
	fmt.Fprintf(os.Stderr, "agentreel: firewall %s: %s, plus known key formats (AWS, GitHub, OpenAI, Anthropic, Stripe, ...)\n", mode, where)
	return nil
}

// reportGuard prints what the guardrails did and returns the exit code to use, or 0 to keep the agent's.
func reportGuard(res *runResult) int {
	if n := res.px.Blocked(); n > 0 {
		fmt.Fprintf(os.Stderr, "agentreel: firewall blocked %d request(s); details: agentreel steps %s\n", n, res.run.ID)
	}
	if res.tripped != "" {
		fmt.Fprintf(os.Stderr, "agentreel: STOPPED: %s\n", res.tripped)
		return exitSpendCap
	}
	return 0
}
