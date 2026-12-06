// Command mock-job-api serves an in-memory Rosales Job API for local
// development and manual integration testing.
//
// Usage:
//
//	go run ./cmd/mock-job-api [-port 8081] [-token TOKEN] [-lease-seconds 30] \
//	    [-fail-results-before-commit N] [-fail-results-after-commit N] jobs.json
//
// jobs.json is a JSON array of job fixtures. Flags may also follow the
// positional argument.
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/testsupport"
)

func main() {
	flags := flag.NewFlagSet("mock-job-api", flag.ExitOnError)
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(), "In-memory Rosales Job API for local development and acceptance tests.\n\n"+
			"usage: mock-job-api [flags] jobs.json\n\n")
		flags.PrintDefaults()
	}
	port := flags.Int("port", 8081, "TCP port on 127.0.0.1")
	token := flags.String("token", "carbon-local-test-token", "worker bearer token")
	leaseSeconds := flags.Float64("lease-seconds", 30, "lease duration in seconds")
	failBefore := flags.Int("fail-results-before-commit", 0, "fail this many results with 503 before committing")
	failAfter := flags.Int("fail-results-after-commit", 0, "lose this many result responses after committing")

	// Allow flags both before and after the positional jobs file.
	var positional []string
	args := os.Args[1:]
	for {
		_ = flags.Parse(args)
		if flags.NArg() == 0 {
			break
		}
		positional = append(positional, flags.Arg(0))
		args = flags.Args()[1:]
	}
	if len(positional) != 1 {
		flags.Usage()
		os.Exit(2)
	}
	if *leaseSeconds <= 0 {
		log.Fatal("lease duration must be positive")
	}

	data, err := os.ReadFile(positional[0])
	if err != nil {
		log.Fatal(err)
	}
	decoded, err := testsupport.DecodeJSON(data)
	if err != nil {
		log.Fatalf("%s: %v", positional[0], err)
	}
	list, ok := decoded.([]any)
	if !ok {
		log.Fatalf("%s: expected a JSON array of job fixtures", positional[0])
	}
	jobs := make([]map[string]any, 0, len(list))
	for _, item := range list {
		job, ok := item.(map[string]any)
		if !ok {
			log.Fatal("invalid or duplicate job fixture")
		}
		jobs = append(jobs, job)
	}
	queue, err := testsupport.NewJobQueue(jobs, *token, testsupport.QueueOptions{
		LeaseSeconds:            *leaseSeconds,
		FailResultsBeforeCommit: *failBefore,
		FailResultsAfterCommit:  *failAfter,
	})
	if err != nil {
		log.Fatal(err)
	}

	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Mock Job API http://%s%s\n", listener.Addr(), testsupport.Route)
	log.Fatal(http.Serve(listener, queue.Handler()))
}
