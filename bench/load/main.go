package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	if err := command(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var status exitStatus
		if errors.As(err, &status) {
			os.Exit(status.code)
		}
		os.Exit(1)
	}
}

func command(args []string) error {
	if len(args) > 0 && (args[0] == "run" || args[0] == "paired" || args[0] == "smoke" || args[0] == "foreign-impact" || args[0] == "worktree-startup" || args[0] == "startup-admission" || args[0] == "agent-loop" || args[0] == "batch-admission") {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		if args[0] == "batch-admission" {
			return batchAdmissionCommand(ctx, args[1:])
		}
		if args[0] == "agent-loop" {
			return agentLoopCommand(ctx, args[1:])
		}
		if args[0] == "worktree-startup" {
			return worktreeStartupCommand(ctx, args[1:])
		}
		if args[0] == "startup-admission" {
			return startupAdmissionCommand(ctx, args[1:])
		}
		if args[0] == "foreign-impact" {
			return foreignImpactCommand(ctx, args[1:])
		}
		if args[0] == "paired" {
			return pairedCommand(ctx, args[1:])
		}
		if args[0] == "smoke" {
			return smokeCommand(ctx, args[1:])
		}
		return runCommand(ctx, args[1:])
	}
	if (len(args) == 1 && args[0] == "schema") || (len(args) == 2 && args[0] == "schema" && args[1] == "paired") {
		schema := reportSchema()
		if len(args) == 2 {
			schema = pairedSchema()
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(schema)
	}
	if len(args) > 0 && args[0] == "consumer-census" {
		return consumerCensusCommand(args[1:], os.Stdout)
	}
	if len(args) == 3 && args[0] == "delta" {
		before, err := readReport(args[1])
		if err != nil {
			return err
		}
		after, err := readReport(args[2])
		if err != nil {
			return err
		}
		return printDelta(os.Stdout, before, after)
	}
	return fmt.Errorf("usage: load run [options] | agent-loop [options] | batch-admission [options] | worktree-startup [options] | delta <before.json> <after.json> | consumer-census [--out census.json] <report.json> (received %d arguments)", len(args))
}
