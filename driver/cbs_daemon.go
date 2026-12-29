package driver

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/exec"
	daemonclient "github.com/eslizn/cbs/internal/daemon/client"
	clientvfs "github.com/eslizn/cbs/internal/daemon/clientvfs"
	"github.com/eslizn/cbs/internal/daemon/protocol"
	"github.com/eslizn/cbs/vfs"
	cbsvfs "github.com/eslizn/cbs/vfs/cbs"
)

type daemonS3Account struct {
	Region       string `json:"region"`
	Endpoint     string `json:"endpoint,omitempty"`
	KeyPrefix    string `json:"key_prefix,omitempty"`
	UsePathStyle bool   `json:"path_style,omitempty"`
	AccessKeyID  string `json:"access_key_id,omitempty"`
}

type daemonS3Auth struct {
	SecretKey    string `json:"secret_key,omitempty"`
	SessionToken string `json:"session_token,omitempty"`
	CustomAuth   string `json:"custom_auth,omitempty"`
}

func defaultDaemonAlias(storage, account, container string) string {
	sum := sha256.Sum256([]byte(storage + "\x00" + account + "\x00" + container))
	return "cbs-" + hex.EncodeToString(sum[:8])
}

func daemonS3Attach(dsn *DSN) (string, string, error) {
	account, err := json.Marshal(daemonS3Account{
		Region: dsn.Region, Endpoint: dsn.Endpoint, KeyPrefix: dsn.KeyPrefix,
		UsePathStyle: dsn.UsePathStyle, AccessKeyID: dsn.AWSAccessKeyID,
	})
	if err != nil {
		return "", "", err
	}
	auth, err := json.Marshal(daemonS3Auth{
		SecretKey: dsn.AWSSecretKey, SessionToken: dsn.AWSSessionToken,
		CustomAuth: dsn.DaemonAuth,
	})
	if err != nil {
		return "", "", err
	}
	return string(account), string(auth), nil
}

// openCBSViaDaemon opens a read-only CBS database through the official
// block-cache daemon. SQL and the pager stay in this process; the daemon only
// supplies cache slots and block bytes.
func openCBSViaDaemon(ctx context.Context, dsn *DSN, storage, account, container, auth string) (*Conn, error) {
	if dsn.DaemonDir == "" || dsn.Mode != "ro" {
		return nil, fmt.Errorf("%w: daemon connections require mode=ro and daemon=<directory>", ErrInvalidDSN)
	}
	if dsn.DB == "" {
		return nil, fmt.Errorf("%w: daemon connection requires db=<dbname>", ErrInvalidDSN)
	}
	c, err := daemonclient.DialDirectory(ctx, dsn.DaemonDir)
	if err != nil {
		return nil, fmt.Errorf("cbs daemon: connect: %w", err)
	}
	fail := func(err error) (*Conn, error) {
		_ = c.Close()
		return nil, err
	}
	alias := dsn.DaemonAlias
	if alias == "" {
		alias = defaultDaemonAlias(storage, account, container)
	}
	flags := protocol.AttachIfNot
	if dsn.DaemonSecure {
		flags |= protocol.AttachSecure
	}
	if err := c.Attach(ctx, protocol.AttachBody{
		Storage: storage, Account: account, Container: container,
		Alias: alias, Auth: auth, Flags: flags,
	}); err != nil {
		return fail(fmt.Errorf("cbs daemon: attach: %w", err))
	}
	hello, err := c.Hello(ctx, alias, dsn.DB, false)
	if err != nil {
		return fail(fmt.Errorf("cbs daemon: hello: %w", err))
	}
	if hello.BlockSize == 0 {
		return fail(errors.New("cbs daemon: HELLO_REPLY has zero block size"))
	}
	blocks, err := daemonBlockIDs(ctx, c, alias, dsn.DB)
	if err != nil {
		return fail(err)
	}
	if len(blocks) == 0 {
		return fail(fmt.Errorf("cbs daemon: database %q has no blocks", dsn.DB))
	}
	if hello.DBID == 0 || hello.DBID > uint64(^uint32(0)) {
		return fail(fmt.Errorf("cbs daemon: invalid database id %d", hello.DBID))
	}

	provider, err := clientvfs.Open(dsn.DaemonDir, c, blocks, int64(hello.BlockSize), auth)
	if err != nil {
		return fail(err)
	}
	if hello.Encrypted != 0 {
		pass, passErr := c.Pass(ctx, auth)
		if passErr != nil {
			_ = provider.Close(context.Background())
			return nil, fmt.Errorf("cbs daemon: secure PASS: %w", passErr)
		}
		if err := provider.SetKey(pass.Key[:]); err != nil {
			_ = provider.Close(context.Background())
			return nil, err
		}
	}

	man := &manifest.Manifest{
		Version:   manifest.Version,
		BlockSize: hello.BlockSize,
		NameBytes: uint32(len(blocks[0])),
		MaxDbID:   uint32(hello.DBID),
		DBs: []manifest.DB{{
			DbID: uint32(hello.DBID), Version: 1, Name: dsn.DB,
			BlocksOrig: blocks,
		}},
	}
	snap := &cbsvfs.Snapshot{Manifest: man, DB: &man.DBs[0], Cache: cache.Provider(provider)}
	file, err := cbsvfs.OpenReadOnly(snap)
	if err != nil {
		_ = provider.Close(context.Background())
		return nil, err
	}
	hdr, err := lockAndReadDaemonHeader(ctx, file)
	if err != nil {
		_ = file.Close()
		_ = provider.Close(context.Background())
		return nil, err
	}
	pgr, err := pager.New(file, hdr)
	if err != nil {
		_ = file.Close()
		_ = provider.Close(context.Background())
		return nil, fmt.Errorf("cbs daemon: open pager: %w", err)
	}
	conn := &Conn{hdr: hdr, pager: pgr, runtime: execRuntime(), management: &daemonManagementSource{client: c, container: alias, database: dsn.DB}, cbs: &cbsState{
		provider: provider, cbsFile: file, dbName: dsn.DB,
		backend: nil,
	}}
	conn.closer = func() {
		_ = pgr.Close(context.Background())
		_ = file.Close()
		_ = provider.Close(context.Background())
	}
	cat, err := loadCatalog(ctx, conn.pager, hdr, conn.vtabShadowStore())
	_ = file.Unlock(context.Background(), vfs.NoLock)
	if err != nil {
		conn.closer()
		return nil, err
	}
	conn.catalog = cat
	installManagementTables(conn.catalog, conn.management)
	return conn, nil
}

func lockAndReadDaemonHeader(ctx context.Context, file *cbsvfs.File) (*format.DBHeader, error) {
	if err := file.Lock(ctx, vfs.SharedLock); err != nil {
		return nil, err
	}
	first := make([]byte, 100)
	if n, readErr := file.ReadAt(ctx, first, 0); readErr != nil || n < len(first) {
		if readErr != nil {
			return nil, fmt.Errorf("cbs daemon: read database header: %w", readErr)
		}
		return nil, errors.New("cbs daemon: database header is truncated")
	}
	return decodeDaemonHeader(first)
}

// execRuntime is kept as a tiny seam so daemon opening cannot accidentally
// inherit a writer runtime or local-file state.
func execRuntime() *exec.Runtime { return exec.NewRuntime() }

func decodeDaemonHeader(data []byte) (*format.DBHeader, error) {
	hdr, err := format.DecodeDBHeader(data)
	if err != nil {
		return nil, fmt.Errorf("cbs daemon: invalid database header: %w", err)
	}
	return hdr, nil
}

func daemonBlockIDs(ctx context.Context, c *daemonclient.Client, alias, database string) ([]manifest.BlockID, error) {
	reply, err := c.VTab(ctx, "bcv_block", alias, database, ^uint32(0), 2)
	if err != nil {
		return nil, fmt.Errorf("cbs daemon: bcv_block: %w", err)
	}
	r := daemonVtabReader{data: reply.Data}
	var blocks []manifest.BlockID
	for !r.done() {
		container, err := r.string()
		if err != nil {
			return nil, fmt.Errorf("cbs daemon: decode bcv_block container: %w", err)
		}
		db, err := r.string()
		if err != nil {
			return nil, fmt.Errorf("cbs daemon: decode bcv_block database: %w", err)
		}
		blockNo, err := r.u32()
		if err != nil {
			return nil, err
		}
		id, err := r.blob()
		if err != nil {
			return nil, err
		}
		if _, err := r.u32(); err != nil { // dirty
			return nil, err
		}
		if _, err := r.u32(); err != nil { // cache
			return nil, err
		}
		if container != alias || db != database {
			continue
		}
		if uint64(blockNo) >= uint64(len(blocks)) {
			for uint64(len(blocks)) < uint64(blockNo) {
				blocks = append(blocks, nil)
			}
			blocks = append(blocks, manifest.BlockID(id))
		} else {
			blocks[blockNo] = manifest.BlockID(id)
		}
	}
	for i, id := range blocks {
		if len(id) < manifest.MinNameBytes || len(id) > manifest.MaxNameBytes {
			return nil, fmt.Errorf("cbs daemon: bcv_block row %d has invalid block id length %d", i, len(id))
		}
	}
	return blocks, nil
}

type daemonVtabReader struct {
	data []byte
	off  int
}

func (r *daemonVtabReader) done() bool { return r.off == len(r.data) }

func (r *daemonVtabReader) take(n int) ([]byte, error) {
	if n < 0 || n > len(r.data)-r.off {
		return nil, errors.New("cbs daemon: truncated VTAB payload")
	}
	v := r.data[r.off : r.off+n]
	r.off += n
	return v, nil
}

func (r *daemonVtabReader) u32() (uint32, error) {
	b, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

func (r *daemonVtabReader) u64() (uint64, error) {
	b, err := r.take(8)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b), nil
}

func (r *daemonVtabReader) string() (string, error) {
	b, err := r.blob()
	if err != nil {
		return "", err
	}
	if len(b) == 0 {
		return "", nil
	}
	if b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return string(b), nil
}

func (r *daemonVtabReader) blob() ([]byte, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	return r.take(int(n))
}

var _ cache.Provider = (*clientvfs.Provider)(nil)
