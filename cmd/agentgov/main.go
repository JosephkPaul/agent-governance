// Command agentgov runs the agent governance platform.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/JosephkPaul/agent-governance/internal/config"
)

// version is set by the release build.
var version = "dev"

type command struct {
	name, summary string
	run           func(ctx context.Context, args []string) error
}

func commands() []command {
	return []command{
		{"serve", "run the platform", runServe},
		{"demo", "run the platform with invented agents, models, and traffic", runDemo},
		{"init", "write a commented configuration file", runInit},
		{"health", "ask the platform on this machine whether it is ready", runHealth},
		{"user", "add an account, or give it a new password", runUser},
		{"scan", "find agents in source code and report them to the platform", runScan},
		{"policy", "check a policy file, or put it into force", runPolicy},
		{"audit", "verify the audit log", runAudit},
		{"catalog", "build the embedded model catalogue from a models.dev file", runCatalog},
		{"version", "print the version", func(context.Context, []string) error {
			fmt.Println("agentgov", version)
			return nil
		}},
	}
}

func main() {
	args := os.Args[1:]
	clicked := len(args) == 0 && ownsWindow()
	if clicked {
		args = []string{"demo"}
		if _, err := os.Stat(configFile()); err == nil {
			args = []string{"serve"}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second signal ends the program at once
	err := run(ctx, args)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "agentgov:", err)
		if clicked { // the window would close before anybody has read this
			fmt.Fprint(os.Stderr, "\nPress Enter to close this window.")
			_, _ = fmt.Scanln()
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		for _, c := range commands() {
			if c.name == args[0] {
				return c.run(ctx, args[1:])
			}
		}
	}
	fmt.Fprintln(os.Stderr, "Usage: agentgov <command> [flags]\n\nCommands:")
	for _, c := range commands() {
		fmt.Fprintf(os.Stderr, "  %-10s %s\n", c.name, c.summary)
	}
	fmt.Fprintln(os.Stderr, "\nRun agentgov <command> -h for its flags.")
	if len(args) > 0 && args[0] != "help" && args[0] != "-h" && args[0] != "--help" {
		return fmt.Errorf("unknown command %q", args[0])
	}
	return nil
}

// parse reads the flags of a command. The usage line names its arguments, and
// exactly as many must be given.
func parse(fs *flag.FlagSet, args []string, usage string, count int) error {
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: agentgov %s\n\nFlags:\n", usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != count {
		fs.Usage()
		return errors.New("wrong number of arguments")
	}
	return nil
}

func configFile() string {
	return cmp.Or(os.Getenv("AGENTGOV_CONFIG"), "agentgov.yaml")
}

// configFlag adds the flag for the configuration file.
func configFlag(fs *flag.FlagSet) *string {
	return fs.String("config", configFile(), "configuration `file`; it may be missing")
}

// newLogger writes text to a terminal and JSON to everything else.
func newLogger(level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level)) // the configuration has been validated
	options := &slog.HandlerOptions{Level: l}
	if info, err := os.Stderr.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		return slog.New(slog.NewTextHandler(os.Stderr, options))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, options))
}

// load reads the configuration.
func load(file string) (config.Config, error) {
	cfg, err := config.Load(file)
	if err != nil {
		return cfg, fmt.Errorf("configuration: %w", err)
	}
	return cfg, nil
}

func runInit(_ context.Context, args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	if err := parse(fs, args, "init", 0); err != nil {
		return err
	}
	const name = "agentgov.yaml"
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, config.Example)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	fmt.Printf("Wrote %s. Start the platform with: agentgov serve\n", name)
	return nil
}
