// Package reference builds and verifies the official SQLite reference runner
// used by compatibility tests. The runner is a standalone C subprocess; CBS
// production packages remain pure Go and do not use cgo.
package reference

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	Version       = "3.53.4"
	VersionNumber = 3053004
	SourceID      = "2026-07-24 19:02:57 bf7c7f30031888f4e796e429ab3978879485813aaca6f641c7b33e4e09459bcc"
	ArchiveURL    = "https://www.sqlite.org/2026/sqlite-amalgamation-3530400.zip"
	ArchiveSHA3   = "628a44cfe82c66aed1ccbbe85a562d2e33ebe64b3288981ed76285612227934e16"
)

// The reference runner is compiled once per unique source/option/compiler
// combination and cached on disk. Conformance tests build the runner into
// per-test temporary directories, and recompiling the ~250k-line SQLite
// amalgamation on every test is prohibitively slow (minutes per build on
// Windows). Build copies the cached binary instead.
var (
	cacheMu     sync.Mutex
	cacheBinKey string
	cacheBin    string
)

var CompileOptions = []string{
	"SQLITE_DQS=0",
	"SQLITE_ENABLE_COLUMN_METADATA",
	"SQLITE_ENABLE_FTS3",
	"SQLITE_ENABLE_FTS4",
	"SQLITE_ENABLE_FTS5",
	"SQLITE_ENABLE_MATH_FUNCTIONS",
	"SQLITE_ENABLE_RTREE",
	"SQLITE_ENABLE_UPDATE_DELETE_LIMIT",
	"SQLITE_OMIT_LOAD_EXTENSION",
	"SQLITE_THREADSAFE=1",
}

type Probe struct {
	Version       string   `json:"version"`
	VersionNumber int      `json:"version_number"`
	SourceID      string   `json:"source_id"`
	Compile       []string `json:"compile_options"`
}

func repoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("reference: cannot locate package source")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..")), nil
}

// Build compiles the standalone reference runner to output. A C compiler is a
// conformance-test prerequisite, not a CBS production dependency.
func Build(ctx context.Context, output string) error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	sqliteDir := filepath.Join(root, "third_party", "sqlite", Version)
	runner := filepath.Join(root, "internal", "conformance", "reference", "testdata", "runner.c")
	sources := []string{runner, filepath.Join(sqliteDir, "sqlite3.c"), filepath.Join(sqliteDir, "sqlite3.h")}
	key, err := buildKey(sources)
	if err != nil {
		return err
	}

	cacheMu.Lock()
	defer cacheMu.Unlock()
	if key != cacheBinKey || cacheBin == "" {
		bin, err := compileRunner(ctx, sqliteDir, runner, key)
		if err != nil {
			return err
		}
		cacheBinKey, cacheBin = key, bin
	}
	// gcc emits output.exe for an extension-less -o target on Windows, and
	// protocol.Start relies on CreateProcess appending .exe; replicate that.
	if runtime.GOOS == "windows" {
		output += ".exe"
	}
	return copyFile(cacheBin, output)
}

// BuildCloudSQLiteDaemon compiles the pinned official CloudSQLite daemon.
// The binary is a conformance oracle only; it is never linked into CBS
// production packages. Its socket protocol and cache behavior are the
// reference for the Go daemon implementation.
func BuildCloudSQLiteDaemon(ctx context.Context, output string) error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	cloudDir := filepath.Join(root, "third_party", "cloudsqlite", "2026-07-14", "src")
	sqliteDir := filepath.Join(root, "third_party", "sqlite", Version)
	sourceNames := []string{
		"bcvencrypt.c", "bcvlog.c", "bcvmodule.c", "bcvutil.c",
		"blockcachevfs.c", "blockcachevfsd.c", "simplexml.c",
		"bcvencrypt.h", "bcv_int.h", "bcvmodule.h", "bcvutil.h",
		"blockcachevfs.h", "simplexml.h",
	}
	sources := make([]string, 0, len(sourceNames)+2)
	for _, name := range sourceNames {
		sources = append(sources, filepath.Join(cloudDir, name))
	}
	sources = append(sources, filepath.Join(sqliteDir, "sqlite3.c"), filepath.Join(sqliteDir, "sqlite3.h"))
	key, err := buildKey(sources, strings.Join(daemonLinkFlags(), " "))
	if err != nil {
		return err
	}

	cacheMu.Lock()
	defer cacheMu.Unlock()
	cacheKey := "cloudsqlite-daemon-" + key
	if key != cacheBinKey || cacheBin == "" {
		bin, err := compileCloudSQLiteDaemon(ctx, cloudDir, sqliteDir, sources, cacheKey)
		if err != nil {
			return err
		}
		cacheBinKey, cacheBin = key, bin
	}
	if runtime.GOOS == "windows" {
		output += ".exe"
	}
	return copyFile(cacheBin, output)
}

// BuildCloudSQLiteDaemonFixture builds the official daemon with a test-only
// cloud module that serves objects through HTTP. It is used exclusively for
// black-box protocol/cache conformance; BuildCloudSQLiteDaemon remains an
// unmodified official-source build.
func BuildCloudSQLiteDaemonFixture(ctx context.Context, output, module string) error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	cloudDir := filepath.Join(root, "third_party", "cloudsqlite", "2026-07-14", "src")
	sqliteDir := filepath.Join(root, "third_party", "sqlite", Version)
	sourceNames := []string{
		"bcvencrypt.c", "bcvlog.c", "bcvmodule.c", "bcvutil.c",
		"blockcachevfs.c", "blockcachevfsd.c", "simplexml.c",
		"bcvencrypt.h", "bcv_int.h", "bcvmodule.h", "bcvutil.h",
		"blockcachevfs.h", "simplexml.h",
	}
	sources := make([]string, 0, len(sourceNames)+3)
	for _, name := range sourceNames {
		sources = append(sources, filepath.Join(cloudDir, name))
	}
	moduleHeader := strings.TrimSuffix(module, filepath.Ext(module)) + ".h"
	sources = append(sources, module, moduleHeader, filepath.Join(sqliteDir, "sqlite3.c"), filepath.Join(sqliteDir, "sqlite3.h"))
	key, err := buildKey(sources, strings.Join(daemonLinkFlags(), " "))
	if err != nil {
		return err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	cacheKey := "cloudsqlite-daemon-fixture-" + key
	bin, err := compileCloudSQLiteDaemonWithDefines(ctx, cloudDir, sqliteDir, sources, cacheKey, []string{"SQLITE_BCV_CUSTOM_INIT=cloudsqliteTestInit", "include:" + moduleHeader})
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		output += ".exe"
	}
	return copyFile(bin, output)
}

func compileCloudSQLiteDaemon(ctx context.Context, cloudDir, sqliteDir string, sources []string, key string) (string, error) {
	return compileCloudSQLiteDaemonWithDefines(ctx, cloudDir, sqliteDir, sources, key, nil)
}

func compileCloudSQLiteDaemonWithDefines(ctx context.Context, cloudDir, sqliteDir string, sources []string, key string, defines []string) (string, error) {
	dir := filepath.Join(os.TempDir(), "cbs-reference-cache", key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "blockcachevfsd")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	}
	tmp, err := uniqueCompilerOutput(dir, "cloudsqlite-daemon-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	args := []string{"-O2", "-std=c99", "-I", cloudDir, "-I", sqliteDir}
	for _, define := range defines {
		if strings.HasPrefix(define, "include:") {
			args = append(args, "-include", strings.TrimPrefix(define, "include:"))
		} else {
			args = append(args, "-D"+define)
		}
	}
	for _, source := range sources {
		if strings.HasSuffix(source, ".c") {
			args = append(args, source)
		}
	}
	args = append(args, "-o", tmp)
	args = append(args, daemonLinkFlags()...)

	cmd := exec.CommandContext(ctx, ccName(), args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("reference: compile CloudSQLite daemon: %w\n%s", err, out)
	}
	if err := installCompilerOutput(tmp, bin); err != nil {
		return "", err
	}
	return bin, nil
}

func pkgConfigFlags(packageName, flag string) []string {
	cmd := exec.Command("pkg-config", flag, packageName)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

// daemonLinkFlags returns the platform link libraries shared by the daemon
// compilers. The flags are part of the cache key so changing them rebuilds
// cached daemon binaries instead of silently reusing an old artifact.
func daemonLinkFlags() []string {
	if runtime.GOOS == "windows" {
		// The CloudSQLite sources include curl and OpenSSL headers on Windows
		// too. Keep the platform socket/crypto libraries and explicitly link
		// the MinGW development libraries so a GCC installation can build the
		// pinned daemon (the runtime paths are supplied by the environment).
		return []string{"-lcurl", "-lssl", "-lcrypto", "-lws2_32", "-lcrypt32"}
	}
	flags := pkgConfigFlags("openssl", "--cflags")
	flags = append(flags, "-lcurl", "-lssl", "-lcrypto", "-lm", "-lpthread", "-ldl")
	return append(flags, pkgConfigFlags("openssl", "--libs")...)
}

// buildKey hashes the compiler identity, the exact sources and any extra
// compiler inputs, so the cache invalidates on any source or option change.
func buildKey(sources []string, extra ...string) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "cc=%s\n", ccName())
	for _, option := range CompileOptions {
		fmt.Fprintf(h, "opt=%s\n", option)
	}
	for _, input := range extra {
		fmt.Fprintf(h, "extra=%s\n", input)
	}
	for _, source := range sources {
		data, err := os.ReadFile(source)
		if err != nil {
			return "", fmt.Errorf("reference: required source %s: %w", source, err)
		}
		fmt.Fprintf(h, "file=%s size=%d\n", filepath.Base(source), len(data))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ccName returns the compiler binary Build will invoke.
func ccName() string {
	if cc := os.Getenv("CC"); cc != "" {
		return cc
	}
	return "cc"
}

// compileRunner compiles once into a content-addressed cache directory and
// returns the cached binary path. Concurrent processes may race on the same
// key; each compiles to its own .tmp file and rename wins atomically.
func compileRunner(ctx context.Context, sqliteDir, runner, key string) (string, error) {
	dir := filepath.Join(os.TempDir(), "cbs-reference-cache", key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "runner")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	}
	tmp, err := uniqueCompilerOutput(dir, "runner-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	args := []string{"-O2", "-std=c99", "-I", sqliteDir}
	for _, option := range CompileOptions {
		args = append(args, "-D"+option)
	}
	args = append(args, runner, filepath.Join(sqliteDir, "sqlite3.c"), "-o", tmp)
	if runtime.GOOS != "windows" {
		args = append(args, "-lm", "-lpthread")
	}
	cmd := exec.CommandContext(ctx, ccName(), args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("reference: compile runner: %w\n%s", err, out)
	}
	if err := installCompilerOutput(tmp, bin); err != nil {
		return "", err
	}
	return bin, nil
}

func uniqueCompilerOutput(dir, prefix string) (string, error) {
	f, err := os.CreateTemp(dir, prefix+"*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if err := os.Remove(name); err != nil {
		return "", err
	}
	return name, nil
}

func installCompilerOutput(tmp, bin string) error {
	// MinGW may append .exe when the temporary output path has no extension.
	// Normalize that compiler-specific result before the atomic install.
	if _, err := os.Stat(tmp); os.IsNotExist(err) {
		if _, exeErr := os.Stat(tmp + ".exe"); exeErr == nil {
			tmp += ".exe"
		}
	}
	if err := os.Rename(tmp, bin); err == nil {
		return nil
	} else if _, statErr := os.Stat(bin); statErr == nil {
		// Another process won the content-addressed race. Its binary is the
		// same source-keyed artifact; our private temp file can be discarded.
		return nil
	} else {
		return err
	}
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".cbs-reference-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	return nil
}

// RunProbe executes the runner with --probe and decodes its JSON report.
// On Windows a freshly launched subprocess occasionally exits with empty
// output (startup race); retry once before giving up so the suite stays
// deterministic.
func RunProbe(ctx context.Context, runner string) (Probe, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if !sleepCtx(ctx, 200*time.Millisecond) {
				return Probe{}, ctx.Err()
			}
		}
		probe, err := runProbeOnce(ctx, runner)
		if err == nil {
			return probe, nil
		}
		if ctx.Err() != nil {
			return Probe{}, ctx.Err()
		}
		lastErr = err
		if !strings.Contains(err.Error(), "decode probe") {
			// A non-empty decode failure is a real error, not a startup
			// race; do not retry.
			return Probe{}, err
		}
	}
	return Probe{}, lastErr
}

func runProbeOnce(ctx context.Context, runner string) (Probe, error) {
	cmd := exec.CommandContext(ctx, runner, "--probe")
	out, err := cmd.Output()
	if err != nil {
		return Probe{}, fmt.Errorf("reference: probe: %w", err)
	}
	var probe Probe
	if err := json.Unmarshal(out, &probe); err != nil {
		return Probe{}, fmt.Errorf("reference: decode probe: %w: %q", err, out)
	}
	return probe, nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func VerifyProbe(probe Probe) error {
	if probe.Version != Version || probe.VersionNumber != VersionNumber || probe.SourceID != SourceID {
		return fmt.Errorf("reference: wrong SQLite build: got version=%s number=%d source=%q", probe.Version, probe.VersionNumber, probe.SourceID)
	}
	got := make(map[string]bool, len(probe.Compile))
	for _, option := range probe.Compile {
		got[option] = true
	}
	for _, option := range CompileOptions {
		name := strings.TrimPrefix(option, "SQLITE_")
		if strings.Contains(name, "=") {
			parts := strings.SplitN(name, "=", 2)
			if got[parts[0]+"="+parts[1]] || got[parts[0]] {
				continue
			}
		} else if got[name] {
			continue
		}
		return fmt.Errorf("reference: compile option %s missing from probe", option)
	}
	return nil
}
