package protocol_test

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

func TestReferenceProtocolTypedRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	runner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, runner); err != nil {
		t.Fatal(err)
	}
	client, err := protocol.Start(ctx, runner)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			t.Errorf("close reference runner: %v", err)
		}
	}()

	database := filepath.Join(t.TempDir(), "reference.db")
	call := func(request protocol.Request) protocol.Response {
		t.Helper()
		response, err := client.Call(ctx, request)
		if err != nil {
			t.Fatalf("%s: %v", request.Op, err)
		}
		return response
	}
	call(protocol.Request{Op: "open", Path: database, Mode: "rwc"})
	call(protocol.Request{Op: "exec", SQL: "PRAGMA journal_mode=WAL"})
	call(protocol.Request{Op: "exec", SQL: "CREATE TABLE t(i INTEGER, r REAL, s TEXT, b BLOB, n)"})
	prepared := call(protocol.Request{Op: "prepare", SQL: "INSERT INTO t VALUES(?1,?2,?3,?4,?5)"})
	if prepared.Handle == 0 {
		t.Fatal("prepare returned a zero handle")
	}
	call(protocol.Request{
		Op:     "step",
		Handle: prepared.Handle,
		Args: []protocol.Value{
			protocol.Integer(math.MinInt64),
			protocol.Real(math.Inf(1)),
			protocol.Text(string([]byte{'a', 0, '\n', '\''})),
			protocol.Blob([]byte{0, 1, 0xfe, 0xff}),
			protocol.Null(),
		},
	})
	call(protocol.Request{Op: "reset", Handle: prepared.Handle})
	call(protocol.Request{Op: "finalize", Handle: prepared.Handle})

	response := call(protocol.Request{Op: "query", SQL: "SELECT i,r,s,b,n FROM t"})
	if len(response.Columns) != 5 || len(response.Rows) != 1 || len(response.Rows[0]) != 5 {
		t.Fatalf("unexpected result shape: columns=%d rows=%d", len(response.Columns), len(response.Rows))
	}
	integer, err := response.Rows[0][0].Int64()
	if err != nil || integer != math.MinInt64 {
		t.Fatalf("integer round trip: value=%d err=%v", integer, err)
	}
	real, err := response.Rows[0][1].Float64()
	if err != nil || !math.IsInf(real, 1) {
		t.Fatalf("real round trip: value=%v err=%v", real, err)
	}
	text, err := response.Rows[0][2].Bytes()
	if err != nil || string(text) != string([]byte{'a', 0, '\n', '\''}) {
		t.Fatalf("text round trip: value=%x err=%v", text, err)
	}
	blob, err := response.Rows[0][3].Bytes()
	if err != nil || string(blob) != string([]byte{0, 1, 0xfe, 0xff}) {
		t.Fatalf("blob round trip: value=%x err=%v", blob, err)
	}
	if response.Rows[0][4].Type != "null" {
		t.Fatalf("NULL round trip type = %q", response.Rows[0][4].Type)
	}

	call(protocol.Request{Op: "checkpoint", Mode: "truncate"})
	call(protocol.Request{Op: "reopen"})
	response = call(protocol.Request{Op: "query", SQL: "SELECT count(*) FROM t"})
	count, err := response.Rows[0][0].Int64()
	if err != nil || count != 1 {
		t.Fatalf("reopen count: value=%d err=%v", count, err)
	}

	_, err = client.Call(ctx, protocol.Request{Op: "query", SQL: "SELECT FROM"})
	var remote *protocol.RemoteError
	if !errors.As(err, &remote) || remote.Code == 0 || remote.ExtendedCode == 0 {
		t.Fatalf("invalid SQL error = %#v", err)
	}
}
