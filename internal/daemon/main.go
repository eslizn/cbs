// Package daemon runs the CloudSQLite-compatible read-only block-cache
// daemon. SQL remains in client processes; this package serves block/cache
// protocol requests only.
package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/backend/azure"
	"github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/backend/gcs"
	"github.com/eslizn/cbs/cloud/backend/s3"
	"github.com/eslizn/cbs/internal/daemon/server"
	"github.com/eslizn/cbs/internal/daemon/service"
	"github.com/eslizn/cbs/internal/logging"
)

const defaultCacheDirectoryName = "cbs-daemon"

// DefaultCacheDirectory returns the shared cache directory used when the
// daemon is started without an explicit directory.
func DefaultCacheDirectory() string {
	return filepath.Join(os.TempDir(), defaultCacheDirectoryName)
}

// Run starts the daemon and blocks until its server exits.
func Run(args []string, stderr io.Writer) error {
	return RunContext(context.Background(), args, stderr)
}

// RunContext starts the daemon and blocks until ctx is canceled or the server exits.
func RunContext(ctx context.Context, args []string, stderr io.Writer) error {
	if stderr == nil {
		stderr = os.Stderr
	}
	flags := flag.NewFlagSet("daemon", flag.ContinueOnError)
	flags.SetOutput(stderr)
	addr := flags.String("addr", "127.0.0.1", "IPv4 address for the daemon")
	port := flags.Int("port", 0, "TCP port (default: first available port from 22002)")
	cacheSize := flags.String("cachesize", "1G", "maximum cache size (for example 1G or 512M)")
	cacheDir := flags.String("cache-dir", DefaultCacheDirectory(), "shared cache directory")
	blockSizeFlag := flags.String("block-size", "", "cache block size (for example 4M or 64K; empty auto-adopts from first attached container, default 4M)")
	fsRoot := flags.String("fs-root", "", "allowed root directory for storage=fs containers (empty disables storage=fs)")
	httpTimeout := flags.Int("httptimeout", 60, "HTTP request timeout in seconds")
	httpLogTimeout := flags.Int("httplogtimeout", 3600, "HTTP log entry retention timeout in seconds (0 disables expiration)")
	httpLogNEntry := flags.Int("httplognentry", 1000, "maximum HTTP log entries retained (0 disables HTTP logging)")
	logLevel := flags.String("log-level", "info", "log level: debug, info, warn, or error")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("usage: cbs daemon [options]")
	}
	if *httpTimeout < 0 || *httpLogTimeout < 0 || *httpLogNEntry < 0 {
		return fmt.Errorf("http timeout and log limits must not be negative")
	}
	logger, err := newDaemonLogger(stderr, *logLevel)
	if err != nil {
		return err
	}
	dir := *cacheDir
	size, err := parseSize(*cacheSize)
	if err != nil {
		return err
	}
	var blockSize int64
	if *blockSizeFlag != "" {
		blockSize, err = parseBlockSize(*blockSizeFlag)
		if err != nil {
			return err
		}
	}
	listener, actualAddr, err := listen(*addr, *port)
	if err != nil {
		return err
	}
	defer listener.Close()
	factory := newBackendFactoryWithTimeout(*fsRoot, time.Duration(*httpTimeout)*time.Second)
	openDB := func(ctx context.Context, path string) (*sql.DB, error) {
		dsn := path
		if !strings.Contains(dsn, "?") {
			dsn += "?mode=rwc"
		}
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		if err := db.PingContext(ctx); err != nil {
			db.Close()
			return nil, err
		}
		return db, nil
	}
	svcOpts := service.Options{
		HTTPLogTimeout:  time.Duration(*httpLogTimeout) * time.Second,
		HTTPLogMax:      *httpLogNEntry,
		HTTPLogDisabled: *httpLogNEntry == 0,
	}
	if *httpLogTimeout == 0 {
		svcOpts.HTTPLogTimeout = -1
	}
	svc, err := service.NewWithOptions(ctx, dir, blockSize, size, openDB, factory, svcOpts)
	if err != nil {
		return err
	}
	defer svc.Shutdown()
	portPath, err := writePortFile(dir, actualAddr)
	if err != nil {
		return err
	}
	defer os.Remove(portPath)
	logDaemonStarted(logger, actualAddr, dir)
	return (&server.Server{Listener: listener, Handler: svc}).Serve(ctx)
}

func writePortFile(dir, actualAddr string) (string, error) {
	portPath := filepath.Join(dir, "portnumber.bcv")
	tmpPath := portPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(actualAddr), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, portPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return portPath, nil
}

func newDaemonLogger(stderr io.Writer, value string) (*slog.Logger, error) {
	level, err := logging.ParseLevel(value)
	if err != nil {
		return nil, err
	}
	return logging.New(stderr, level, "daemon"), nil
}

func logDaemonStarted(logger *slog.Logger, addr, dir string) {
	logger.Info("daemon started", "addr", addr, "cache_dir", dir)
}

func listen(addr string, port int) (net.Listener, string, error) {
	if port < 0 || port > 65535 {
		return nil, "", fmt.Errorf("invalid port %d", port)
	}
	if port > 0 {
		address := net.JoinHostPort(addr, strconv.Itoa(port))
		listener, err := net.Listen("tcp4", address)
		return listener, address, err
	}
	for candidate := 22002; candidate < 23002; candidate++ {
		address := net.JoinHostPort(addr, strconv.Itoa(candidate))
		listener, err := net.Listen("tcp4", address)
		if err == nil {
			return listener, address, nil
		}
	}
	return nil, "", fmt.Errorf("failed to bind IPv4 port range 22002-23001")
}

func parseSize(value string) (int64, error) {
	if value == "" {
		return 0, fmt.Errorf("empty cache size")
	}
	unit := int64(1)
	s := value
	switch value[len(value)-1] {
	case 'k', 'K':
		unit = 1 << 10
		s = value[:len(value)-1]
	case 'm', 'M':
		unit = 1 << 20
		s = value[:len(value)-1]
	case 'g', 'G':
		unit = 1 << 30
		s = value[:len(value)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > (1<<63-1)/unit {
		return 0, fmt.Errorf("invalid cache size %q", value)
	}
	return n * unit, nil
}

func parseBlockSize(value string) (int64, error) {
	n, err := parseSize(value)
	if err != nil || n > math.MaxUint32 || n%512 != 0 {
		return 0, fmt.Errorf("invalid block size %q", value)
	}
	return n, nil
}

func newBackendFactory(fsRoot string) service.BackendFactory {
	return newBackendFactoryWithTimeout(fsRoot, 0)
}

func newBackendFactoryWithTimeout(fsRoot string, httpTimeout time.Duration) service.BackendFactory {
	return func(ctx context.Context, storage, account, containerName, auth string) (backend.Backend, error) {
		switch strings.ToLower(storage) {
		case "s3":
			var accountConfig struct {
				Region       string `json:"region"`
				Endpoint     string `json:"endpoint"`
				KeyPrefix    string `json:"key_prefix"`
				UsePathStyle bool   `json:"path_style"`
				AccessKeyID  string `json:"access_key_id"`
			}
			var authConfig struct {
				SecretKey    string `json:"secret_key"`
				SessionToken string `json:"session_token"`
			}
			if err := json.Unmarshal([]byte(account), &accountConfig); err != nil {
				return nil, fmt.Errorf("cloudsqlite daemon: invalid S3 account config: %w", err)
			}
			if err := json.Unmarshal([]byte(auth), &authConfig); err != nil {
				return nil, fmt.Errorf("cloudsqlite daemon: invalid S3 auth config: %w", err)
			}
			return s3.New(ctx, s3.Config{Region: accountConfig.Region, Bucket: containerName,
				Endpoint: accountConfig.Endpoint, KeyPrefix: accountConfig.KeyPrefix,
				UsePathStyle: accountConfig.UsePathStyle, AWSAccessKeyID: accountConfig.AccessKeyID,
				AWSSecretKey: authConfig.SecretKey, AWSSessionToken: authConfig.SessionToken,
				HTTPTimeout: httpTimeout})
		case "azure":
			return azure.New(azure.Config{AccountName: account, AccountKey: auth, Container: containerName})
		case "google":
			return gcs.New(gcs.Config{Bucket: containerName, AuthMethod: gcs.AccessTokenAuth{Token: auth}})
		case "fs":
			resolved, err := resolveFSContainer(fsRoot, containerName)
			if err != nil {
				return nil, err
			}
			return fs.New(resolved)
		default:
			return nil, fmt.Errorf("cloudsqlite daemon: unsupported storage module %q", storage)
		}
	}
}

// resolveFSContainer confines storage="fs" containers under fsRoot, preventing
// arbitrary filesystem access or symlink escapes outside the configured root.
func resolveFSContainer(fsRoot, containerName string) (string, error) {
	if strings.TrimSpace(fsRoot) == "" {
		return "", fmt.Errorf("cloudsqlite daemon: storage=fs is disabled (pass -fs-root to enable)")
	}
	if strings.TrimSpace(containerName) == "" {
		return "", fmt.Errorf("cloudsqlite daemon: empty fs container path")
	}
	realRoot, err := filepath.EvalSymlinks(fsRoot)
	if err != nil {
		return "", fmt.Errorf("cloudsqlite daemon: invalid fs-root %q: %w", fsRoot, err)
	}
	realRoot, _ = filepath.Abs(realRoot)
	candidate := containerName
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(realRoot, candidate)
	}
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("cloudsqlite daemon: invalid fs container %q: %w", containerName, err)
	}
	realTarget, _ = filepath.Abs(realTarget)
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("cloudsqlite daemon: fs container %q escapes fs-root", containerName)
	}
	return realTarget, nil
}
