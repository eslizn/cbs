// Package protocol defines the lossless JSON-lines protocol shared by CBS and
// the official SQLite reference subprocesses.
package protocol

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eslizn/cbs/errs"
)

type Value struct {
	Type     string `json:"type"`
	Name     string `json:"name,omitempty"`
	Integer  string `json:"integer,omitempty"`
	RealBits string `json:"real_bits,omitempty"`
	BytesHex string `json:"bytes_hex,omitempty"`
}

func Null() Value           { return Value{Type: "null"} }
func Integer(v int64) Value { return Value{Type: "integer", Integer: strconv.FormatInt(v, 10)} }
func Real(v float64) Value {
	return Value{Type: "real", RealBits: fmt.Sprintf("%016x", math.Float64bits(v))}
}
func Text(v string) Value              { return Value{Type: "text", BytesHex: hex.EncodeToString([]byte(v))} }
func Blob(v []byte) Value              { return Value{Type: "blob", BytesHex: hex.EncodeToString(v)} }
func Named(name string, v Value) Value { v.Name = name; return v }

func (v Value) Int64() (int64, error) {
	if v.Type != "integer" {
		return 0, fmt.Errorf("protocol: value type %q is not integer", v.Type)
	}
	return strconv.ParseInt(v.Integer, 10, 64)
}

func (v Value) Float64() (float64, error) {
	if v.Type != "real" {
		return 0, fmt.Errorf("protocol: value type %q is not real", v.Type)
	}
	bits, err := strconv.ParseUint(v.RealBits, 16, 64)
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(bits), nil
}

func (v Value) Bytes() ([]byte, error) {
	if v.Type != "text" && v.Type != "blob" {
		return nil, fmt.Errorf("protocol: value type %q has no bytes", v.Type)
	}
	return hex.DecodeString(v.BytesHex)
}

type Request struct {
	ID     int64   `json:"id"`
	Op     string  `json:"op"`
	Path   string  `json:"path,omitempty"`
	Mode   string  `json:"mode,omitempty"`
	SQL    string  `json:"sql,omitempty"`
	Args   []Value `json:"args,omitempty"`
	Handle int     `json:"handle,omitempty"`
}

type Column struct {
	Name     string  `json:"name"`
	DeclType *string `json:"decl_type"`
	Database *string `json:"database"`
	Table    *string `json:"table"`
	Origin   *string `json:"origin"`
}

type Response struct {
	ID                 int64     `json:"id"`
	OK                 bool      `json:"ok"`
	Code               int       `json:"code,omitempty"`
	ExtendedCode       int       `json:"extended_code,omitempty"`
	Message            string    `json:"message,omitempty"`
	Retryable          bool      `json:"retryable,omitempty"`
	TransactionEffect  string    `json:"transaction_effect,omitempty"`
	Handle             int       `json:"handle,omitempty"`
	Columns            []Column  `json:"columns"`
	Rows               [][]Value `json:"rows"`
	Changes            int64     `json:"changes,omitempty"`
	TotalChanges       int64     `json:"total_changes,omitempty"`
	LastInsertRowID    string    `json:"last_insert_rowid,omitempty"`
	Autocommit         bool      `json:"autocommit"`
	LogFrames          int       `json:"log_frames,omitempty"`
	CheckpointedFrames int       `json:"checkpointed_frames,omitempty"`
}

type RemoteError struct {
	Code         int
	ExtendedCode int
	Message      string
	Retryable    bool
	TxEffect     string
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("conformance subprocess error %d/%d: %s", e.Code, e.ExtendedCode, e.Message)
}

// Unwrap exposes remote result codes through the same errors.Is/As API as
// in-process CBS errors.
func (e *RemoteError) Unwrap() error {
	return errs.New(errs.Code(e.ExtendedCode), e.Message)
}

type Client struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	scanner *bufio.Scanner
	nextID  int64
	closed  bool
}

var commandContext = exec.CommandContext
var retryTextFileBusyFunc = retryTextFileBusy

func Start(ctx context.Context, executable string, args ...string) (*Client, error) {
	for attempt := 0; ; attempt++ {
		cmd := commandContext(ctx, executable, args...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			stdin.Close()
			return nil, err
		}
		var stderr bytesBuffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err == nil {
			scanner := bufio.NewScanner(stdout)
			scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
			return &Client{cmd: cmd, stdin: stdin, scanner: scanner, nextID: 1}, nil
		} else {
			stdin.Close()
			stdout.Close()
			retry, retryErr := retryTextFileBusyFunc(ctx, attempt, err)
			if retryErr != nil {
				return nil, retryErr
			}
			if !retry {
				return nil, err
			}
		}
	}
}

func retryTextFileBusy(ctx context.Context, attempt int, err error) (bool, error) {
	if !isTextFileBusy(err) || attempt == 2 {
		return false, nil
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(25 * time.Millisecond):
		return true, nil
	}
}

func isTextFileBusy(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "text file busy")
}

// bytesBuffer is a concurrency-safe-enough stderr collector: os/exec writes it
// from one goroutine and it is read only after protocol failure or process exit.
type bytesBuffer struct{ data []byte }

func (b *bytesBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	return len(p), nil
}

func (c *Client) Call(ctx context.Context, request Request) (Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return Response{}, errors.New("protocol: client is closed")
	}
	select {
	case <-ctx.Done():
		return Response{}, ctx.Err()
	default:
	}
	if request.ID == 0 {
		request.ID = c.nextID
		c.nextID++
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return Response{}, err
	}
	payload = append(payload, '\n')
	if _, err := c.stdin.Write(payload); err != nil {
		return Response{}, fmt.Errorf("protocol: write request: %w", err)
	}
	if !c.scanner.Scan() {
		if err := c.scanner.Err(); err != nil {
			return Response{}, fmt.Errorf("protocol: read response: %w", err)
		}
		return Response{}, errors.New("protocol: reference runner closed stdout")
	}
	var response Response
	if err := json.Unmarshal(c.scanner.Bytes(), &response); err != nil {
		return Response{}, fmt.Errorf("protocol: decode response: %w: %q", err, c.scanner.Bytes())
	}
	if response.ID != request.ID {
		return Response{}, fmt.Errorf("protocol: response ID %d does not match request %d", response.ID, request.ID)
	}
	if !response.OK {
		return response, &RemoteError{
			Code: response.Code, ExtendedCode: response.ExtendedCode,
			Message: response.Message, Retryable: response.Retryable,
			TxEffect: response.TransactionEffect,
		}
	}
	return response, nil
}

func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	payload, _ := json.Marshal(Request{ID: c.nextID, Op: "shutdown"})
	payload = append(payload, '\n')
	_, _ = c.stdin.Write(payload)
	_ = c.stdin.Close()
	c.mu.Unlock()
	return c.cmd.Wait()
}
