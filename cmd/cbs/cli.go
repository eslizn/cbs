package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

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
			&cli.StringFlag{Name: "log-level", Value: "info", Usage: "log level: debug, info, warn, or error"},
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
					&cli.StringFlag{Name: "block-size", Aliases: []string{"b"}, Value: "", Usage: "cache block size, for example 4M or 64K (empty auto-adopts from first container, default 4M)"},
					&cli.StringFlag{Name: "fs-root", Value: "", Usage: "allowed root directory for storage=fs containers (empty disables storage=fs)"},
					&cli.IntFlag{Name: "httptimeout", Value: 60, Usage: "HTTP request timeout in seconds"},
					&cli.IntFlag{Name: "httplogtimeout", Value: 3600, Usage: "HTTP log retention timeout in seconds (0 disables expiration)"},
					&cli.IntFlag{Name: "httplognentry", Value: 1000, Usage: "maximum HTTP log entries retained (0 disables HTTP logging)"},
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

func runDaemonCommand(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() != 0 {
		return fmt.Errorf("daemon cache directory must be provided with --cache-dir/-d")
	}
	port := cmd.Int("port")
	if port < 0 || port > 65535 {
		return fmt.Errorf("invalid port %d: must be between 0 and 65535", port)
	}
	args := []string{
		"-addr", cmd.String("addr"),
		"-port", strconv.Itoa(port),
		"-cachesize", cmd.String("cachesize"),
		"-cache-dir", cmd.String("cache-dir"),
		"-httptimeout", strconv.Itoa(cmd.Int("httptimeout")),
		"-httplogtimeout", strconv.Itoa(cmd.Int("httplogtimeout")),
		"-httplognentry", strconv.Itoa(cmd.Int("httplognentry")),
		"-log-level", cmd.String("log-level"),
	}
	if bs := cmd.String("block-size"); bs != "" {
		args = append(args, "-block-size", bs)
	}
	if fsRoot := cmd.String("fs-root"); fsRoot != "" {
		args = append(args, "-fs-root", fsRoot)
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return daemonapp.RunContext(sigCtx, args, cmd.Root().ErrWriter)
}

func normalizeREPLDSN(dsn string) string {
	// URI schemes (s3://, tcb://, gcs://, azure://, file:...) and local paths
	// that already carry query parameters must not be re-percent-encoded.
	if strings.Contains(dsn, "://") || strings.HasPrefix(dsn, "file:") || strings.Contains(dsn, "?") {
		if !hasQueryParam(dsn, "mode") && !hasQueryParam(dsn, "daemon") {
			if strings.Contains(dsn, "?") {
				return dsn + "&mode=rwc"
			}
			return dsn + "?mode=rwc"
		}
		return dsn
	}
	return encodePath(dsn) + "?mode=rwc"
}

func hasQueryParam(dsn, key string) bool {
	qIdx := strings.IndexByte(dsn, '?')
	if qIdx < 0 {
		return false
	}
	for _, part := range strings.Split(dsn[qIdx+1:], "&") {
		if eq := strings.IndexByte(part, '='); eq >= 0 && part[:eq] == key {
			return true
		}
	}
	return false
}

func runREPL(dsn string) error {
	dsn = normalizeREPLDSN(dsn)

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	// Pin the REPL to a single connection so transactions, TEMP tables,
	// ATTACHed databases, and PRAGMA settings persist across statements.
	db.SetMaxOpenConns(1)
	defer db.Close()
	(&repl{db: db}).run()
	return nil
}
