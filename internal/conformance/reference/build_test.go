package reference

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/client"
	"github.com/eslizn/cbs/internal/daemon/encrypt"
	"github.com/eslizn/cbs/internal/daemon/protocol"
)

func TestPinnedReference(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	runner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := Build(ctx, runner); err != nil {
		t.Fatal(err)
	}
	probe, err := RunProbe(ctx, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyProbe(probe); err != nil {
		t.Fatal(err)
	}
}

func TestPinnedCloudSQLiteDaemonBuild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	output := filepath.Join(t.TempDir(), "blockcachevfsd")
	if err := BuildCloudSQLiteDaemon(ctx, output); err != nil {
		t.Fatal(err)
	}
}

func TestPinnedCloudSQLiteDaemonFixtureBuild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	output := filepath.Join(t.TempDir(), "blockcachevfsd-fixture")
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(root, "internal", "conformance", "reference", "testdata", "cloudsqlite_fixture_module.c")
	if err := BuildCloudSQLiteDaemonFixture(ctx, output, module); err != nil {
		t.Fatal(err)
	}
}

// TestPinnedCloudSQLiteDaemonWireInterop starts the actual pinned C daemon and
// sends a real framed request through the Go client. The request deliberately
// names no attached container: the useful assertion here is that the official
// process parses the Go framing and returns its typed HELLO_REPLY error rather
// than closing the connection or mis-decoding the body.
func TestPinnedCloudSQLiteDaemonWireInterop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if filepath.Separator == '\\' {
		t.Skip("official daemon wire smoke is currently only enabled on POSIX")
	}
	bin := filepath.Join(t.TempDir(), "blockcachevfsd")
	if err := BuildCloudSQLiteDaemon(ctx, bin); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cmd := exec.CommandContext(ctx, bin, "daemon", "-autoexit", "-readymessage", "-port", referenceDaemonPort(t), dir)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	processDone := make(chan error, 1)
	go func() { processDone <- cmd.Wait() }()
	portFile := filepath.Join(dir, "portnumber.bcv")
	deadline := time.NewTimer(10 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
selectLoop:
	for {
		select {
		case <-deadline.C:
			_ = cmd.Process.Kill()
			<-processDone
			t.Fatal("official daemon did not create portnumber.bcv")
		case <-processDone:
			t.Fatal("official daemon exited before creating portnumber.bcv")
		case <-ticker.C:
			data, readErr := os.ReadFile(portFile)
			if readErr == nil && len(data) > 0 {
				break selectLoop
			}
		}
	}
	deadline.Stop()
	ticker.Stop()
	cc, err := client.DialDirectory(ctx, dir)
	if err != nil {
		_ = cmd.Process.Kill()
		<-processDone
		t.Fatal(err)
	}
	helloCtx, helloCancel := context.WithTimeout(ctx, 5*time.Second)
	defer helloCancel()
	response, err := cc.Exchange(helloCtx, protocol.Message{
		Type: protocol.Hello,
		Body: protocol.HelloBody{Container: "missing", Database: "missing"},
	}, protocol.HelloReply)
	if err != nil {
		t.Fatal(err)
	}
	body, ok := response.Body.(protocol.HelloReplyBody)
	if !ok || body.ErrCode == 0 {
		t.Fatalf("HELLO response = %#v, want typed error reply", response)
	}
	attachReply, attachErr := cc.Exchange(helloCtx, protocol.Message{
		Type: protocol.Attach,
		Body: protocol.AttachBody{Storage: "unsupported-reference-storage", Container: "missing", Alias: "c"},
	}, protocol.Reply)
	if attachErr == nil {
		t.Fatal("ATTACH unexpectedly succeeded for unsupported storage")
	}
	if attachBody, ok := attachReply.Body.(protocol.ReplyBody); !ok || attachBody.ErrCode == 0 {
		t.Fatalf("ATTACH response = %#v, want typed error reply", attachReply)
	}
	// VTAB is exercised against an attached HTTP fixture in
	// TestPinnedCloudSQLiteDaemonFixtureRead. The error-only wire smoke keeps
	// the official daemon in the same no-container state as HELLO/ATTACH.
	if closeErr := cc.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	// The daemon exits on its own once the last client disconnects
	// (-autoexit). On Windows killing an already-exited process reports
	// ERROR_ACCESS_DENIED instead of os.ErrProcessDone, so treat both as
	// "already finished".
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.Errno(5)) {
		t.Fatal(err)
	}
	<-processDone
}

// TestPinnedCloudSQLiteDaemonFixtureRead exercises the official daemon's real
// ATTACH/HELLO/PASS/READ/END path against an HTTP-backed test module. The Go
// client then decrypts the official cachefile slot with PASS_REPLY's key.
func TestPinnedCloudSQLiteDaemonFixtureRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(root, "internal", "conformance", "reference", "testdata", "cloudsqlite_fixture_module.c")
	bin := filepath.Join(t.TempDir(), "blockcachevfsd-fixture")
	if err := BuildCloudSQLiteDaemonFixture(ctx, bin, module); err != nil {
		t.Fatal(err)
	}
	const blockSize = 4096
	markers := []string{
		"official secure fixture block zero",
		"official secure fixture block one",
		"official secure fixture block two",
		"official secure fixture block three",
	}
	blocks := make([][]byte, len(markers))
	ids := make([]manifest.BlockID, len(markers))
	objects := make(map[string][]byte, len(markers)+1)
	for i, marker := range markers {
		blocks[i] = make([]byte, blockSize)
		copy(blocks[i], marker)
		ids[i] = manifest.BlockID(strings.Repeat(string(rune('a'+i)), 16))
		objects[ids[i].Filename()] = blocks[i]
	}
	man, err := (&manifest.Manifest{Version: manifest.Version, BlockSize: blockSize, NameBytes: 16, MaxDbID: 1, DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "fixture.db", BlocksOrig: ids}}}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		data, ok := objects[name]
		if name == manifest.ManifestFile {
			data, ok = man, true
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", "fixture-etag")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}))
	defer httpServer.Close()

	dir := t.TempDir()
	// Two cache slots for four blocks force deterministic eviction while a
	// second slot remains pinned by an active READ lease.
	cmd := exec.CommandContext(ctx, bin, "daemon", "-autoexit", "-cachesize", strconv.Itoa(2*blockSize), "-port", referenceDaemonPort(t), dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.NewTimer(10 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	portPath := filepath.Join(dir, "portnumber.bcv")
selectLoop:
	for {
		select {
		case <-deadline.C:
			_ = cmd.Process.Kill()
			<-done
			t.Fatal("fixture daemon did not become ready")
		case <-done:
			t.Fatal("fixture daemon exited before becoming ready")
		case <-ticker.C:
			if data, readErr := os.ReadFile(portPath); readErr == nil && len(data) > 0 {
				break selectLoop
			}
		}
	}
	deadline.Stop()
	ticker.Stop()
	cc, err := client.DialDirectory(ctx, dir)
	if err != nil {
		_ = cmd.Process.Kill()
		<-done
		t.Fatal(err)
	}
	if err := cc.Attach(ctx, protocol.AttachBody{Storage: "fixture", Account: httpServer.URL, Container: "c", Alias: "c", Flags: protocol.AttachSecure}); err != nil {
		t.Fatal(err)
	}
	hello, err := cc.Hello(ctx, "c", "fixture.db", true)
	if err != nil || hello.BlockSize != blockSize || hello.Encrypted == 0 {
		t.Fatalf("HELLO = %#v, %v", hello, err)
	}
	pass, err := cc.Pass(ctx, "fixture-auth")
	if err != nil {
		t.Fatal(err)
	}
	vtab, err := cc.VTab(ctx, "bcv_block", "c", "fixture.db", ^uint32(0), 2)
	if err != nil || len(vtab.Data) == 0 {
		t.Fatalf("VTAB bcv_block = %#v, %v", vtab, err)
	}
	prefetchClient, err := client.DialDirectory(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := prefetchClient.Attach(ctx, protocol.AttachBody{Storage: "fixture", Account: httpServer.URL, Container: "c", Alias: "c", Flags: protocol.AttachIfNot | protocol.AttachSecure}); err != nil {
		t.Fatal(err)
	}
	if _, err := prefetchClient.Hello(ctx, "c", "fixture.db", true); err != nil {
		t.Fatal(err)
	}
	if _, err := prefetchClient.Pass(ctx, "fixture-auth"); err != nil {
		t.Fatal(err)
	}
	if prefetch, err := prefetchClient.Prefetch(ctx, "fixture-auth", 1, 1000); err != nil || (prefetch.ErrCode != 0 && prefetch.ErrCode != protocol.SQLiteDone) {
		t.Fatalf("PREFETCH = %#v, %v", prefetch, err)
	}
	if err := prefetchClient.Close(); err != nil {
		t.Fatal(err)
	}
	read, err := cc.Read(ctx, 0, nil, "fixture-auth")
	if err != nil || len(read.Blocks) != len(blocks) || read.Blocks[0] == 0 {
		t.Fatalf("READ = %#v, %v", read, err)
	}
	if read, err = cc.Read(ctx, 0, []uint32{0}, "fixture-auth"); err != nil || len(read.Blocks) != len(blocks) || read.Blocks[0] == 0 {
		t.Fatalf("READ with MRU = %#v, %v", read, err)
	}
	firstSlot := read.Blocks[0]
	// READ_REPLY reports the slot of every resident block whose LRU tick is
	// inside the daemon's min-tick window (not just the requested block) and
	// takes a lease on each reported block. Leases are released when the
	// owning connection starts its next READ or sends END, so a lease from
	// one connection keeps every reported block resident across another
	// connection's READ/END cycle. Keep block 1 leased from a second
	// connection while the primary connection releases block 0 and reads 2.
	pinnedClient, err := client.DialDirectory(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := pinnedClient.Attach(ctx, protocol.AttachBody{Storage: "fixture", Account: httpServer.URL, Container: "c", Alias: "c", Flags: protocol.AttachIfNot | protocol.AttachSecure}); err != nil {
		t.Fatal(err)
	}
	if _, err := pinnedClient.Hello(ctx, "c", "fixture.db", true); err != nil {
		t.Fatal(err)
	}
	if _, err := pinnedClient.Pass(ctx, "fixture-auth"); err != nil {
		t.Fatal(err)
	}
	pinnedRead, err := pinnedClient.Read(ctx, 1, nil, "fixture-auth")
	if err != nil || len(pinnedRead.Blocks) <= 1 || pinnedRead.Blocks[1] == 0 || pinnedRead.Blocks[1] == firstSlot {
		t.Fatalf("READ second pinned block = %#v, %v", pinnedRead, err)
	}
	secondSlot := pinnedRead.Blocks[1]
	if err := cc.End(ctx, []uint32{0}); err != nil {
		t.Fatal(err)
	}
	read, err = cc.Read(ctx, 2, nil, "fixture-auth")
	// With two cache slots and four blocks the second READ of block 2 cannot
	// evict the still-leased block 0, so it allocates a fresh cache slot after
	// evicting the unreferenced prefetched block 3. The reply references
	// block 0 and block 2 only: block 1 is resident (still leased) but sits
	// outside the min-tick window and reports slot 0.
	if err != nil || read.Blocks[0] != firstSlot || read.Blocks[1] != 0 || read.Blocks[2] == 0 || read.Blocks[2] == firstSlot || read.Blocks[2] == secondSlot {
		t.Fatalf("READ deterministic eviction = %#v, %v", read, err)
	}
	// END's MRU array may only name blocks this connection still leases
	// (block 0 and block 2 from the reply above); the daemon asserts on
	// out-of-lease indices.
	if err := cc.End(ctx, []uint32{0, 2}); err != nil {
		t.Fatal(err)
	}
	if err := pinnedClient.End(ctx, []uint32{1}); err != nil {
		t.Fatal(err)
	}
	if err := pinnedClient.Close(); err != nil {
		t.Fatal(err)
	}
	read, err = cc.Read(ctx, 3, []uint32{2}, "fixture-auth")
	if err != nil || read.Blocks[3] == 0 {
		t.Fatalf("READ fourth block with MRU = %#v, %v", read, err)
	}
	finalSlot := read.Blocks[3]
	if err := cc.End(ctx, []uint32{3}); err != nil {
		t.Fatal(err)
	}
	if err := cc.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "cachefile.bcv"))
	if err != nil {
		t.Fatal(err)
	}
	start := int(finalSlot-1) * blockSize
	if start < 0 || len(raw) < start+blockSize {
		t.Fatalf("cachefile length = %d", len(raw))
	}
	if err := encrypt.Transform(pass.Key[:], int64(start), raw[start:start+blockSize]); err != nil {
		t.Fatal(err)
	}
	if string(raw[start:start+len(markers[3])]) != markers[3] {
		t.Fatal("official secure cache slot did not decrypt to the fixture block")
	}
	// The daemon exits on its own once the last client disconnects
	// (-autoexit). On Windows killing an already-exited process reports
	// ERROR_ACCESS_DENIED instead of os.ErrProcessDone, so treat both as
	// "already finished".
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.Errno(5)) {
		t.Fatal(err)
	}
	<-done
}

func referenceDaemonPort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}
