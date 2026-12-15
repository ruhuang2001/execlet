package main

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ruhuang2001/execlet/internal/daemon"
	"github.com/ruhuang2001/execlet/internal/dockerapi"
	"github.com/ruhuang2001/execlet/internal/dockerbackend"
	sdk "github.com/ruhuang2001/execlet/sandbox-go"
	"go.uber.org/goleak"
)

type evidence struct {
	Passed     bool     `json:"passed"`
	Error      string   `json:"error,omitempty"`
	Checks     []string `json:"checks"`
	Owner      string   `json:"owner,omitempty"`
	Containers []string `json:"remaining_owned_containers"`
}

func main() {
	output := flag.String("out", "acceptance.json", "evidence JSON path")
	socket := flag.String("docker", "unix:///var/run/docker.sock", "local Docker socket")
	image := flag.String("image", "python:3.12-alpine", "local image")
	control := flag.Bool("self-check", false, "verify detection with a blocked goroutine")
	flag.Parse()
	result := evidence{Containers: []string{}}
	var err error
	if *control {
		err = detectBlocked()
		result.Checks = []string{"blocked goroutine detected and released"}
	} else {
		err = run(*socket, *image, &result)
	}
	if leaks := goleak.Find(); leaks != nil {
		err = errors.Join(err, leaks)
	}
	result.Passed = err == nil
	if err != nil {
		result.Error = err.Error()
	}
	data, writeErr := json.Marshal(result)
	if writeErr == nil {
		writeErr = os.MkdirAll(filepath.Dir(*output), 0o700)
	}
	if writeErr == nil {
		writeErr = os.WriteFile(*output, append(data, '\n'), 0o600)
	}
	if err := errors.Join(err, writeErr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(*output)
}

func detectBlocked() error {
	release, done := make(chan struct{}), make(chan struct{})
	go func() {
		<-release
		close(done)
	}()
	err := goleak.Find()
	close(release)
	<-done
	if err == nil || !strings.Contains(err.Error(), "detectBlocked") {
		return fmt.Errorf("expected a blocked control goroutine, got %v", err)
	}
	return nil
}

func run(socket, image string, result *evidence) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	path := strings.TrimPrefix(socket, "unix://")
	if !filepath.IsAbs(path) {
		return errors.New("a local Docker Unix socket is required")
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", path)
	}}
	defer transport.CloseIdleConnections()
	api := dockerapi.New("http://docker", &http.Client{Transport: transport})
	if err := api.Negotiate(ctx); err != nil {
		return err
	}
	owner := "execlet-leak-" + rand.Text()
	result.Owner = owner
	dir, err := os.MkdirTemp("", "execlet-leak-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		backend := dockerbackend.New(api)
		ids, listErr := backend.Owned(cleanup, owner)
		if len(ids) != 0 {
			_, removeErr := backend.RemoveOwned(cleanup, daemon.OwnerLabelKey, owner)
			err = errors.Join(err, fmt.Errorf("%d containers needed fallback cleanup", len(ids)), removeErr)
		}
		left, checkErr := backend.Owned(cleanup, owner)
		result.Containers = append(result.Containers, left...)
		err = errors.Join(err, listErr, checkErr)
	}()

	var sandboxID, executionID string
	for phase := range 2 {
		err = serve(ctx, api, dir, owner, func(client *sdk.Client) error {
			if phase == 1 {
				replayed, err := client.ObserveExecution(ctx, sandboxID, executionID)
				if err != nil {
					return err
				}
				if replayed.Stdout != "started\n" || replayed.TerminationReason == nil || *replayed.TerminationReason != sdk.ReasonCanceled {
					return fmt.Errorf("recovered an unexpected outcome: %+v", replayed)
				}
				result.Checks = append(result.Checks, "recovered SSE replay without restarting the command")
				_, err = client.DestroySandbox(ctx, sandboxID)
				return err
			}
			sb, err := client.CreateSandbox(ctx, sdk.CreateSandboxRequest{
				Image: &image, Network: new(sdk.NetworkNone), TimeoutSeconds: new(0),
			})
			if err != nil {
				return err
			}
			sandboxID = sb.ID
			ex, err := client.StartExecution(ctx, sb.ID, sdk.ExecuteRequest{
				Command: []string{"sh", "-c", "echo started; exec sleep 60"},
			})
			if err != nil {
				return err
			}
			executionID = ex.ID
			detached := errors.New("detach")
			_, err = client.ObserveExecutionFrom(ctx, sb.ID, ex.ID, 0, func(event sdk.Event) error {
				if event.Type == sdk.EventStdout {
					return detached
				}
				return nil
			})
			if !errors.Is(err, detached) {
				return fmt.Errorf("expected callback disconnect, got %v", err)
			}
			if _, err := client.CancelExecution(ctx, sb.ID, ex.ID); err != nil {
				return err
			}
			completed, err := client.ObserveExecution(ctx, sb.ID, ex.ID)
			if err != nil {
				return fmt.Errorf("observe cancellation before teardown: %w", err)
			}
			if completed.State != "completed" || completed.TerminationReason == nil || *completed.TerminationReason != sdk.ReasonCanceled {
				return fmt.Errorf("expected cancellation before teardown, got %+v", completed)
			}
			result.Checks = append(result.Checks, "HTTP SSE disconnect", "remote cancellation")
			return nil
		})
		if err != nil {
			return err
		}
	}
	result.Checks = append(result.Checks, "joined both reapers and closed HTTP transports", "goleak scan")
	return nil
}

func serve(ctx context.Context, api *dockerapi.Client, dir, owner string, exercise func(*sdk.Client) error) (err error) {
	backend := dockerbackend.New(api)
	if err := backend.SetGuestAgent("auto", true); err != nil {
		return err
	}
	journal, err := daemon.OpenJournal(dir, owner)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, journal.Close()) }()
	store := daemon.New(backend, daemon.WithOwnerLabel(owner), daemon.WithCleanupInterval(50*time.Millisecond))
	if err := store.Recover(ctx, journal, backend); err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		store.Run(runCtx)
	}()
	server := httptest.NewServer(daemon.NewHandler(store, "goleak").WithShutdown(runCtx.Done()))
	defer func() {
		cancel()
		server.Close()
		server.Client().CloseIdleConnections()
		select {
		case <-stopped:
			store.DrainPersistent(ctx)
		case <-time.After(10 * time.Second):
			err = errors.Join(err, errors.New("reaper did not exit"))
		}
	}()
	client, err := sdk.NewClient(sdk.Config{Domain: server.URL, HTTPClient: server.Client(), MaxRetries: -1})
	if err != nil {
		return err
	}
	return exercise(client)
}
