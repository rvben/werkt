package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/rvben/werkt/internal/config"
	"github.com/rvben/werkt/internal/database"
	"github.com/rvben/werkt/internal/provenance"
	"github.com/rvben/werkt/internal/runner"
)

func replayRun(arguments []string) error {
	flags := flag.NewFlagSet("runs replay", flag.ContinueOnError)
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: werkt runs replay RUN_ID")
	}
	configuration := config.Load()
	if configuration.Executor != "husker" {
		return errors.New("run replay requires WERKT_EXECUTOR=husker")
	}
	attestor, err := provenance.NewAttestor(configuration.SecretKey)
	if err != nil {
		return fmt.Errorf("configure artifact provenance: %w", err)
	}
	executor, err := newHuskerRunner(configuration, nil)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := database.Open(ctx, configuration.DatabaseURL, configuration.DataDir)
	if err != nil {
		return err
	}
	defer store.Close()

	run, err := store.LoadReplayRun(ctx, flags.Arg(0))
	if err != nil {
		return err
	}
	original := run.Run
	run.ID = "replay_" + rand.Text()
	run.Attempt = 1
	result, executionErr := runner.NewVerifyingExecutor(executor, attestor).Execute(ctx, run)
	executionError := ""
	if executionErr != nil {
		executionError = database.StorableText(executionErr.Error())
	}
	result.Logs = database.StorableText(result.Logs)
	matched := executionErr != nil && ctx.Err() == nil && original.Error == executionError &&
		runner.NormalizeRunLogPaths(original.Logs, original.ID, original.Attempt) ==
			runner.NormalizeRunLogPaths(result.Logs, run.ID, run.Attempt)
	if err := printJSON(struct {
		RunID         string `json:"runId"`
		RevisionID    string `json:"revisionId"`
		Attempt       int    `json:"attempt"`
		OriginalError string `json:"originalError"`
		ReplayError   string `json:"replayError"`
		Matched       bool   `json:"matched"`
		Logs          string `json:"logs"`
	}{
		RunID: original.ID, RevisionID: original.RevisionID, Attempt: original.Attempt,
		OriginalError: original.Error, ReplayError: executionError, Matched: matched, Logs: result.Logs,
	}); err != nil {
		return err
	}
	if !matched {
		return errors.Join(errors.New("replay did not reproduce the original failure"), executionErr)
	}
	return nil
}
