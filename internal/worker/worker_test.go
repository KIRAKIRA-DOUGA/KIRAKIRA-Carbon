// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/api"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/config"
	"github.com/KIRAKIRA-DOUGA/KIRAKIRA-Carbon/internal/media"
)

func TestStoppingReleasesJob(t *testing.T) {
	for name, status := range map[string]int{"released": http.StatusNoContent, "release failed": http.StatusServiceUnavailable} {
		t.Run(name, func(t *testing.T) {
			called := make(chan map[string]string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != api.Path+"/release" || r.Header.Get("Authorization") != "Bearer token" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var payload map[string]string
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("invalid request body: %v", err)
				}
				called <- payload
				w.WriteHeader(status)
			}))
			t.Cleanup(server.Close)
			stop := make(chan struct{})
			close(stop)
			worker := New(config.Settings{RosalesURL: server.URL, Token: "token", HTTPTimeout: time.Second}, stop)
			job := api.Job{JobID: "job", LeaseID: "lease", LeaseUntil: time.Now().Add(time.Minute).UnixMilli()}
			if err := worker.handle(job, time.Now(), ""); err != nil {
				t.Fatalf("stop returned %v", err)
			}
			select {
			case payload := <-called:
				if len(payload) != 2 || payload["jobId"] != job.JobID || payload["leaseId"] != job.LeaseID {
					t.Errorf("release payload = %v", payload)
				}
			default:
				t.Fatal("release endpoint was not called")
			}
		})
	}
}

func TestRunPollsEmptyQueueUntilStopped(t *testing.T) {
	claims := make(chan struct{}, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case claims <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	stop := make(chan struct{})
	worker := New(config.Settings{
		WorkDir: t.TempDir(), RosalesURL: server.URL, HTTPTimeout: time.Second,
		IdlePollInterval: 20 * time.Millisecond,
	}, stop)
	done := make(chan error, 1)
	go func() { done <- worker.Run() }()
	defer func() {
		if !stopped(stop) {
			close(stop)
			<-done
		}
	}()
	for range 2 {
		select {
		case <-claims:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not keep polling")
		}
	}
	close(stop)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stopping returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not exit on stop")
	}
}

func TestSkipStartupProbeWithEmptyQueue(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // A real FFmpeg probe would fail before claiming.
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	worker := New(config.Settings{
		WorkDir: t.TempDir(), RosalesURL: server.URL, HTTPTimeout: time.Second,
		Video: media.VideoEncoding{Encoder: media.EncoderNVENCAV1}, RequireNVENC: true, SkipStartupProbe: true,
	}, nil)
	if err := worker.Run(); err != nil {
		t.Fatalf("worker could not start with the probe disabled: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("got %d claims, want 1 with polling disabled", got)
	}
}
