// Command fakellm serves the scripted fake LLM API for demos and manual testing.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Gnanesh-2007/agentreel/internal/fakellm"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9911", "listen address")
	replies := flag.String("replies", "Plan: read the file.|Edit the file now.|All done, tests pass.", "reply texts separated by |")
	delay := flag.Duration("delay", 40*time.Millisecond, "pause between SSE events")
	scenario := flag.String("scenario", "", "JSON file scripting whole conversations per model name (OpenAI endpoint)")
	flag.Parse()

	s := &fakellm.Server{Replies: strings.Split(*replies, "|"), ChunkDelay: *delay}
	if *scenario != "" {
		sc, err := fakellm.LoadScenario(*scenario)
		if err != nil {
			log.Fatal(err)
		}
		s.Scenario = sc
	}
	fmt.Printf("fakellm listening on http://%s (OpenAI: /v1/chat/completions, Anthropic: /v1/messages)\n", *addr)
	log.Fatal(http.ListenAndServe(*addr, s.Handler()))
}
