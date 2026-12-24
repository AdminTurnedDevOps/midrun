// Command midrun saves an agent mid-run and compares prompts and models from
// that exact point.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AdminTurnedDevOps/midrun/internal/config"
	"github.com/AdminTurnedDevOps/midrun/internal/runner"
	"github.com/AdminTurnedDevOps/midrun/internal/score"
	"github.com/AdminTurnedDevOps/midrun/internal/substrate"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// Restore the default handling, so a second Ctrl-C skips cleanup.
	context.AfterFunc(ctx, stop)
	err := newRootCmd().ExecuteContext(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "midrun:", err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "midrun",
		Short:         "Save an agent mid-run and compare prompts and models from that exact point",
		SilenceErrors: true, // main prints them
		SilenceUsage:  true, // a failed run is not a usage mistake
	}
	root.AddCommand(newRunCmd(), newValidateCmd())
	return root
}

func addFileFlag(cmd *cobra.Command, file *string) {
	cmd.Flags().StringVarP(file, "file", "f", "", "config file (required)")
	if err := cmd.MarkFlagRequired("file"); err != nil {
		panic(err) // only if the flag above is missing
	}
}

func newValidateCmd() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "validate -f config.yaml",
		Short: "Check a config file without touching the cluster",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(file)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s is valid: %d variants, %d trials each\n", file, len(cfg.Variants), cfg.Trials)
			return err
		},
	}
	addFileFlag(cmd, &file)
	return cmd
}

type runOptions struct {
	file      string
	kubeCtx   string
	bin       string
	tokenFile string
	evalsURL  string
	evalsGRPC string
	out       string
	keep      bool
}

func newRunCmd() *cobra.Command {
	var o runOptions
	cmd := &cobra.Command{
		Use:   "run -f config.yaml",
		Short: "Make the save point, run every variant from it and compare the scores",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return o.run(cmd) },
	}
	addFileFlag(cmd, &o.file)
	f := cmd.Flags()
	f.StringVar(&o.kubeCtx, "context", "", "kubeconfig context (default: the current one)")
	f.StringVar(&o.bin, "kubectl-ate", "kubectl-ate", "kubectl-ate binary")
	f.StringVar(&o.tokenFile, "token-file", "", "bearer token file for Substrate (default: kubectl-ate's shared identity)")
	f.StringVar(&o.evalsURL, "agentevals-url", "http://localhost:8001", "agentevals REST API")
	f.StringVar(&o.evalsGRPC, "agentevals-grpc", "localhost:8002", "agentevals gRPC API")
	f.StringVar(&o.out, "out", "out", "directory for traces and results")
	f.BoolVar(&o.keep, "keep", false, "keep the actors and the tag for debugging")
	return cmd
}

func (o *runOptions) run(cmd *cobra.Command) error {
	ctx := cmd.Context()
	cfg, err := config.Load(o.file)
	if err != nil {
		return err
	}
	if _, err := exec.LookPath(o.bin); err != nil {
		return fmt.Errorf("finding kubectl-ate: %w", err)
	}
	conn, err := grpc.NewClient(o.evalsGRPC, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("connecting to agentevals: %w", err)
	}
	defer func() { _ = conn.Close() }()
	scorer := score.New(o.evalsURL, conn)
	if err := scorer.Check(ctx, cfg.Scoring.Metrics); err != nil {
		return err
	}

	log := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
	r := runner.New(&substrate.Client{
		Bin: o.bin, Context: o.kubeCtx, TokenFile: o.tokenFile,
		Atespace: cfg.Agent.Atespace, Template: cfg.Agent.Template,
		Warn: func(msg string) { log.Warn(msg) },
	}, scorer, log, o.out)
	r.Keep = o.keep
	res, err := r.Run(ctx, cfg)
	if res != nil { // a cleanup error still comes with results
		if printErr := res.Print(cmd.OutOrStdout()); printErr != nil {
			return errors.Join(err, printErr)
		}
		if err == nil && res.ValidTrials() == 0 {
			return errors.New("no valid trials, so there is nothing to compare")
		}
	}
	return err
}
