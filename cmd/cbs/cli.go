package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"

	daemonapp "github.com/eslizn/cbs/internal/daemon"
	cli "github.com/urfave/cli/v3"
)

func newCommand() *cli.Command {
	return &cli.Command{
		Name:         "cbs",
		Usage:        "Cloud Backed SQLite command-line client",
		Description:  "Open a local database or CBS container and execute SQL interactively.\n\nUse the daemon subcommand to start the shared CloudSQLite block-cache daemon.",
		Suggest:      true,
		OnUsageError: quietUsageError,
		Writer:       os.Stdout,
		ErrWriter:    os.Stderr,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "source", Aliases: []string{"s"}, Value: ":memory:", Usage: "database path or DSN (default: :memory:)"},
		},
		Commands: []*cli.Command{
			{
				Name:         "daemon",
				Usage:        "start the CloudSQLite-compatible read-only block-cache daemon",
				Description:  "Serve block-cache protocol requests while SQL remains in client processes.\n\nThe daemon owns the shared cache directory. Use --cache-dir to override the default system temporary directory subdirectory cbs-daemon.",
				OnUsageError: quietUsageError,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "addr", Aliases: []string{"a"}, Value: "127.0.0.1", Usage: "IPv4 address to listen on"},
					&cli.IntFlag{Name: "port", Aliases: []string{"p"}, Value: 0, Usage: "TCP port; 0 selects the first available port in 22002-23001"},
					&cli.StringFlag{Name: "cachesize", Aliases: []string{"c"}, Value: "1G", Usage: "maximum shared cache size, for example 1G or 512M"},
					&cli.StringFlag{Name: "cache-dir", Aliases: []string{"d"}, Value: daemonapp.DefaultCacheDirectory(), Usage: "shared cache directory"},
					&cli.BoolFlag{Name: "readymessage", Aliases: []string{"r"}, Usage: "print ready after the daemon initializes"},
				},
				Action: runDaemonCommand,
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 0 {
				return fmt.Errorf("database path or DSN must be provided with --source/-s")
			}
			return runREPL(cmd.String("source"))
		},
	}
}

func quietUsageError(_ context.Context, _ *cli.Command, err error, _ bool) error {
	return err
}

func runDaemonCommand(_ context.Context, cmd *cli.Command) error {
	if cmd.NArg() != 0 {
		return fmt.Errorf("daemon cache directory must be provided with --cache-dir/-d")
	}
	args := []string{
		"-addr", cmd.String("addr"),
		"-port", strconv.Itoa(cmd.Int("port")),
		"-cachesize", cmd.String("cachesize"),
		"-cache-dir", cmd.String("cache-dir"),
	}
	if cmd.Bool("readymessage") {
		args = append(args, "-readymessage")
	}
	return daemonapp.Run(args, cmd.Root().Writer, cmd.Root().ErrWriter)
}

func runREPL(dsn string) error {
	// Add mode=rw by default when not specified.
	if strings.HasPrefix(dsn, "s3://") {
		if !strings.Contains(dsn, "mode=") {
			if strings.Contains(dsn, "?") {
				dsn += "&mode=rw"
			} else {
				dsn += "?mode=rw"
			}
		}
	} else if !strings.Contains(dsn, "mode=") {
		// Plain file path: encode characters that break DSN parsing and append
		// mode=rw as the only query parameter.
		dsn = encodePath(dsn) + "?mode=rw"
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	(&repl{db: db}).run()
	return nil
}
