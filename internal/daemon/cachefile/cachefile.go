// Package cachefile implements the persistent cache files used by the
// official CloudSQLite daemon: blocksdb.bcv plus cachefile.bcv.
//
// Runtime LRU/MRU and client lease policy are layered above this package. The
// schema and block offsets intentionally follow the pinned official source.
package cachefile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/eslizn/cbs/internal/daemon/encrypt"
)

const (
	DatabaseName = "blocksdb.bcv"
	DataName     = "cachefile.bcv"
)

const schema = `
CREATE TABLE IF NOT EXISTS block(
    cachefilepos INTEGER PRIMARY KEY,
    blockid BLOB,
    container TEXT,
    db INTEGER,
    dbpos INTEGER,
    dbversion INTEGER,
    CHECK (blockid IS NOT NULL OR container IS NOT NULL)
);
CREATE TABLE IF NOT EXISTS container(
    name TEXT PRIMARY KEY,
    storage TEXT,
    user TEXT,
    container TEXT,
    manifest BLOB,
    etag
);
CREATE TABLE IF NOT EXISTS config(
    k TEXT PRIMARY KEY,
    v
);
CREATE TABLE IF NOT EXISTS pinned(
    container TEXT,
    database TEXT,
    PRIMARY KEY(container, database)
);`

type CacheFile struct {
	mu        sync.Mutex
	db        *sql.DB
	data      *os.File
	lock      *os.File
	blockSize int64
	key       []byte
	readOnly  bool
}

type BlockMeta struct {
	Position  int64
	BlockID   []byte
	Container *string
	Database  int64
	DBPos     int64
	DBVersion int64
}

type ContainerMeta struct {
	Name      string
	Storage   string
	User      string
	Container string
	Manifest  []byte
	ETag      string
	Secure    bool
}

// DBOpener opens the SQLite metadata database. It is injected so this daemon
// package does not import the CBS root driver and create a driver/cachefile
// import cycle when the client is integrated into driver.
type DBOpener func(context.Context, string) (*sql.DB, error)

func Open(ctx context.Context, dir string, blockSize int64, openDB DBOpener) (*CacheFile, error) {
	if blockSize <= 0 {
		return nil, errors.New("cachefile: block size must be positive")
	}
	if openDB == nil {
		return nil, errors.New("cachefile: DB opener is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := acquireDirectoryLock(dir, true)
	if err != nil {
		return nil, fmt.Errorf("cachefile: lock directory: %w", err)
	}
	db, err := openDB(ctx, filepath.Join(dir, DatabaseName))
	if err != nil {
		_ = releaseDirectoryLock(lock)
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		releaseDirectoryLock(lock)
		return nil, err
	}
	for _, statement := range []string{
		"CREATE TABLE IF NOT EXISTS block(cachefilepos INTEGER PRIMARY KEY, blockid BLOB, container TEXT, db INTEGER, dbpos INTEGER, dbversion INTEGER, CHECK (blockid IS NOT NULL OR container IS NOT NULL))",
		"CREATE TABLE IF NOT EXISTS container(name TEXT PRIMARY KEY, storage TEXT, user TEXT, container TEXT, manifest BLOB, etag)",
		"CREATE TABLE IF NOT EXISTS config(k TEXT PRIMARY KEY, v)",
		"CREATE TABLE IF NOT EXISTS pinned(container TEXT, database TEXT, PRIMARY KEY(container, database))",
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			releaseDirectoryLock(lock)
			return nil, fmt.Errorf("cachefile: initialize schema: %w", err)
		}
	}
	data, err := os.OpenFile(filepath.Join(dir, DataName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		db.Close()
		releaseDirectoryLock(lock)
		return nil, err
	}
	return &CacheFile{db: db, data: data, lock: lock, blockSize: blockSize}, nil
}

// OpenReadOnly opens the shared daemon cache without creating or mutating its
// blocksdb metadata. Client processes use this mode while the daemon owns
// cache slot allocation and metadata updates.
func OpenReadOnly(ctx context.Context, dir string, blockSize int64, openDB DBOpener) (*CacheFile, error) {
	if blockSize <= 0 {
		return nil, errors.New("cachefile: block size must be positive")
	}
	if openDB == nil {
		return nil, errors.New("cachefile: DB opener is required")
	}
	if _, err := os.Stat(dir); err != nil {
		return nil, err
	}
	db, err := openDB(ctx, filepath.Join(dir, DatabaseName)+"?mode=ro")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	data, err := os.Open(filepath.Join(dir, DataName))
	if err != nil {
		db.Close()
		return nil, err
	}
	return &CacheFile{db: db, data: data, blockSize: blockSize, readOnly: true}, nil
}

func (c *CacheFile) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var first error
	if c.data != nil {
		if err := c.data.Close(); err != nil {
			first = err
		}
		c.data = nil
	}
	if c.db != nil {
		if err := c.db.Close(); first == nil {
			first = err
		}
		c.db = nil
	}
	if c.lock != nil {
		if err := releaseDirectoryLock(c.lock); first == nil {
			first = err
		}
		c.lock = nil
	}
	return first
}

func (c *CacheFile) PutBlock(ctx context.Context, meta BlockMeta, data []byte) error {
	c.mu.Lock()
	key := append([]byte(nil), c.key...)
	c.mu.Unlock()
	return c.PutBlockWithKey(ctx, meta, data, key, true)
}

// PutBlockWithKey writes a block using an optional in-memory encryption key.
// Secure entries are intentionally not persisted in blocksdb.bcv because the
// key is process-local and must not survive daemon restart.
func (c *CacheFile) PutBlockWithKey(ctx context.Context, meta BlockMeta, data, key []byte, persist bool) error {
	if c.readOnly {
		return errors.New("cachefile: read-only")
	}
	if meta.Position < 0 || int64(len(data)) > c.blockSize {
		return errors.New("cachefile: invalid block position or size")
	}
	if len(meta.BlockID) == 0 && meta.Container == nil {
		return errors.New("cachefile: block identity is required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil || (persist && c.db == nil) {
		return errors.New("cachefile: closed")
	}
	buf := make([]byte, c.blockSize)
	copy(buf, data)
	if len(key) > 0 {
		if err := encrypt.Transform(key, meta.Position*c.blockSize, buf); err != nil {
			return err
		}
	}
	if _, err := c.data.WriteAt(buf, meta.Position*c.blockSize); err != nil {
		return err
	}
	if !persist {
		return nil
	}
	_, err := c.db.ExecContext(ctx, `INSERT INTO block(cachefilepos,blockid,container,db,dbpos,dbversion)
VALUES(?,?,?,?,?,?)
ON CONFLICT(cachefilepos) DO UPDATE SET blockid=excluded.blockid, container=excluded.container, db=excluded.db, dbpos=excluded.dbpos, dbversion=excluded.dbversion`,
		meta.Position, meta.BlockID, meta.Container, meta.Database, meta.DBPos, meta.DBVersion)
	return err
}

func (c *CacheFile) GetBlock(meta BlockMeta, dst []byte) error {
	c.mu.Lock()
	key := append([]byte(nil), c.key...)
	c.mu.Unlock()
	return c.GetBlockWithKey(meta, dst, key)
}

func (c *CacheFile) GetBlockWithKey(meta BlockMeta, dst, key []byte) error {
	if meta.Position < 0 || int64(len(dst)) < c.blockSize {
		return errors.New("cachefile: destination is smaller than block size")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		return errors.New("cachefile: closed")
	}
	_, err := io.ReadFull(io.NewSectionReader(c.data, meta.Position*c.blockSize, c.blockSize), dst[:c.blockSize])
	if err == nil && len(key) > 0 {
		err = encrypt.Transform(key, meta.Position*c.blockSize, dst[:c.blockSize])
	}
	return err
}

func (c *CacheFile) DeletePosition(ctx context.Context, position int64) error {
	if c.readOnly {
		return errors.New("cachefile: read-only")
	}
	if position < 0 {
		return errors.New("cachefile: negative position")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return errors.New("cachefile: closed")
	}
	_, err := c.db.ExecContext(ctx, "DELETE FROM block WHERE cachefilepos=?", position)
	return err
}

// SetKey installs an in-memory secure-cache key. The key is never written to
// blocksdb.bcv or cachefile.bcv; passing nil returns the cache to plaintext.
func (c *CacheFile) SetKey(key []byte) error {
	if len(key) != 0 && len(key) != encrypt.KeySize {
		return errors.New("cachefile: secure key must be 16 bytes")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.key = append(c.key[:0], key...)
	return nil
}

func (c *CacheFile) SetBlockSize(blockSize int64) {
	c.mu.Lock()
	c.blockSize = blockSize
	c.mu.Unlock()
}

func (c *CacheFile) ConfigInt(ctx context.Context, key string) (int64, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return 0, false, errors.New("cachefile: closed")
	}
	var raw string
	err := c.db.QueryRowContext(ctx, `SELECT v FROM config WHERE k=?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

func (c *CacheFile) SetConfigInt(ctx context.Context, key string, value int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.db.ExecContext(ctx, `INSERT INTO config(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, strconv.FormatInt(value, 10))
	return err
}

func (c *CacheFile) DB() *sql.DB { return c.db }

func (c *CacheFile) PutContainer(ctx context.Context, meta ContainerMeta) error {
	if c.readOnly {
		return errors.New("cachefile: read-only")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return errors.New("cachefile: closed")
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO container(name,storage,user,container,manifest,etag)
VALUES(?,?,?,?,?,?) ON CONFLICT(name) DO UPDATE SET storage=excluded.storage,user=excluded.user,container=excluded.container,manifest=excluded.manifest,etag=excluded.etag`,
		meta.Name, meta.Storage, meta.User, meta.Container, meta.Manifest, meta.ETag); err != nil {
		return err
	}
	cfgKey := "secure:" + meta.Name
	if meta.Secure {
		_, err := c.db.ExecContext(ctx, `INSERT INTO config(k,v) VALUES(?,'1') ON CONFLICT(k) DO UPDATE SET v='1'`, cfgKey)
		return err
	}
	_, err := c.db.ExecContext(ctx, `DELETE FROM config WHERE k=?`, cfgKey)
	return err
}

func (c *CacheFile) ListContainers(ctx context.Context) ([]ContainerMeta, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return nil, errors.New("cachefile: closed")
	}
	rows, err := c.db.QueryContext(ctx, `SELECT c.name,c.storage,c.user,c.container,c.manifest,c.etag,cfg.v
FROM container c LEFT JOIN config cfg ON cfg.k = 'secure:' || c.name ORDER BY c.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []ContainerMeta
	for rows.Next() {
		var m ContainerMeta
		var sec sql.NullString
		if err := rows.Scan(&m.Name, &m.Storage, &m.User, &m.Container, &m.Manifest, &m.ETag, &sec); err != nil {
			return nil, err
		}
		m.Manifest = append([]byte(nil), m.Manifest...)
		m.Secure = sec.Valid && sec.String == "1"
		result = append(result, m)
	}
	return result, rows.Err()
}

func (c *CacheFile) DeleteContainer(ctx context.Context, name string) error {
	if c.readOnly {
		return errors.New("cachefile: read-only")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return errors.New("cachefile: closed")
	}
	_, _ = c.db.ExecContext(ctx, "DELETE FROM config WHERE k=?", "secure:"+name)
	_, err := c.db.ExecContext(ctx, "DELETE FROM container WHERE name=?", name)
	return err
}

func (c *CacheFile) listBlocks(ctx context.Context) ([]BlockMeta, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT cachefilepos, blockid, container, db, dbpos, dbversion FROM block ORDER BY cachefilepos`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []BlockMeta
	for rows.Next() {
		var meta BlockMeta
		var blockID []byte
		var container sql.NullString
		if err := rows.Scan(&meta.Position, &blockID, &container, &meta.Database, &meta.DBPos, &meta.DBVersion); err != nil {
			return nil, err
		}
		meta.BlockID = append([]byte(nil), blockID...)
		if container.Valid {
			value := container.String
			meta.Container = &value
		}
		result = append(result, meta)
	}
	return result, rows.Err()
}
