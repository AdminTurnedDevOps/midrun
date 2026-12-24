// Command midrun saves an agent mid-run and compares prompts and models from
// that exact point.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AdminTurnedDevOps/midrun/internal/config"
	"github.com/AdminTurnedDevOps/midrun/internal/runner"
	"github.com/AdminTurnedDevOps/midrun/internal/score"
	"github.com/AdminTurnedDevOps/midrun/internal/substrate"
)

const usage = `Usage:
  midrun run -f config.yaml [flags]
  midrun validate -f config.yaml

Run "midrun run -h" for flags.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// Restore the default handling, so a second Ctrl-C skips cleanup.
	context.AfterFunc(ctx, stop)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "midrun:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return errors.New("no command given")
	}
	switch args[0] {
	case "run":
		return runCmd(ctx, args[1:], stdout, stderr)
	case "validate":
		fs := flags("validate", stderr)
		file := fs.String("f", "", "config file (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		cfg, err := load(*file)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "%s is valid: %d variants, %d trials each\n", *file, len(cfg.Variants), cfg.Trials)
		return err
	case "-h", "--help", "help":
		_, err := fmt.Fprint(stdout, usage)
		return err
	}
	_, _ = fmt.Fprint(stderr, usage)
	return fmt.Errorf("unknown command %q", args[0])
}

func flags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("midrun "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func load(file string) (*config.Config, error) {
	if file == "" {
		return nil, errors.New("-f is required")
	}
	return config.Load(file)
}

func runCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flags("run", stderr)
	var (
		file      = fs.String("f", "", "config file (required)")
		kubeCtx   = fs.String("context", "", "kubeconfig context (default: the current one)")
		bin       = fs.String("kubectl-ate", "kubectl-ate", "kubectl-ate binary")
		tokenFile = fs.String("token-file", "", "bearer token file for Substrate (default: kubectl-ate's shared identity)")
		evalsURL  = fs.String("agentevals-url", "http://localhost:8001", "agentevals REST API")
		evalsGRPC = fs.String("agentevals-grpc", "localhost:8002", "agentevals gRPC API")
		out       = fs.String("out", "out", "directory for traces and results")
		keep      = fs.Bool("keep", false, "keep the actors and the tag for debugging")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := load(*file)
	if err != nil {
		return err
	}
	if _, err := exec.LookPath(*bin); err != nil {
		return fmt.Errorf("finding kubectl-ate: %w", err)
	}
	conn, err := grpc.NewClient(*evalsGRPC, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("connecting to agentevals: %w", err)
	}
	defer func() { _ = conn.Close() }()
	scorer := score.New(*evalsURL, conn)
	if err := scorer.Check(ctx, cfg.Scoring.Metrics); err != nil {
		return err
	}

	r := runner.New(&substrate.Client{
		Bin: *bin, Context: *kubeCtx, TokenFile: *tokenFile,
		Atespace: cfg.Agent.Atespace, Template: cfg.Agent.Template,
	}, scorer, slog.New(slog.NewTextHandler(stderr, nil)), *out)
	r.Keep = *keep
	res, err := r.Run(ctx, cfg)
	if res != nil { // a cleanup error still comes with results
		if printErr := res.Print(stdout); printErr != nil {
			return errors.Join(err, printErr)
		}
		if err == nil && res.ValidTrials() == 0 {
			return errors.New("no valid trials, so there is nothing to compare")
		}
	}
	return err
}
