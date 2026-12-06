// SPDX-License-Identifier: AGPL-3.0-only

// Command carbon is the on-demand KIRAKIRA video transcoding worker.
package main

import (
	"errors"
	"os"
	"os/signal"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/api"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/config"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/media"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/worker"
)

// ExitEncoderUnavailable is returned when the required hardware encoder is missing or broken.
const ExitEncoderUnavailable = 3

// ExitSlowNode is returned after the node downloaded a source too slowly and asked to be replaced.
const ExitSlowNode = 4

func main() {
	os.Exit(run())
}

func run() (code int) {
	stop := make(chan struct{})
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, shutdownSignals...)
	go func() {
		<-signals
		close(stop)
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			worker.Log("worker", "failed", nil, nil, worker.Field{Key: "code", Value: "panic"})
			code = 1
		}
	}()

	settings, err := config.FromEnv()
	if err == nil {
		err = worker.New(settings, stop).Run()
	}
	if err != nil {
		var configErr *config.Error
		var apiErr *api.Error
		failure := "error"
		switch {
		case errors.As(err, &configErr):
			failure = configErr.Name
		case errors.As(err, &apiErr):
			failure = apiErr.Code
		default:
			failure = worker.ErrorCode(err)
		}
		worker.Log("worker", "failed", nil, nil, worker.Field{Key: "code", Value: failure})
		if errors.As(err, new(*media.EncoderUnavailable)) {
			// A distinct exit code lets the scheduler treat this as a bad node instead of a bad job.
			return ExitEncoderUnavailable
		}
		if errors.As(err, new(worker.SlowNode)) {
			return ExitSlowNode
		}
		return 1
	}
	return 0
}
