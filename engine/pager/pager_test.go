package pager

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

// openTestDB opens a sqlite3-CLI golden file from format/testdata via the os
// VFS, decodes the header, and returns a read-only Pager.
func openTestDB(t *testing.T, name string) (Pager, *format.DBHeader, vfs.File) {
	t.Helper()
	v := osvfs.New("")
	path := filepath.Join("..", "format", "testdata", name)
	abs, err := filepath.Abs(path)
	require.NoError(t, err)
	f, err := v.Open(context.Background(), abs, vfs.OpenReadOnly)
	require.NoError(t, err)

	first := make([]byte, format.HeaderSize)
	_, err = f.ReadAt(context.Background(), first, 0)
	require.NoError(t, err)
	hdr, err := format.DecodeDBHeader(first)
	require.NoError(t, err)

	p, err := New(f, hdr)
	require.NoError(t, err)
	return p, hdr, f
}

func TestPager_BasicReadAt(t *testing.T) {
	p, hdr, _ := openTestDB(t, "single-int.db")
	defer p.Close(context.Background())

	require.Equal(t, int(hdr.PageSize), p.PageSize())
	require.Equal(t, int(hdr.PageSize)-int(hdr.ReservedPerPage), p.UsableSize())

	cnt, err := p.PageCount(context.Background())
	require.NoError(t, err)
	require.Equal(t, PageNo(2), cnt) // single-int.db is 8192 bytes / 4096 = 2 pages

	page1, err := p.ReadPage(context.Background(), 1)
	require.NoError(t, err)
	require.Len(t, page1, int(hdr.PageSize))
	// First 16 bytes must be the SQLite magic.
	require.Equal(t, []byte("SQLite format 3\x00"), page1[:16])
	version, err := p.DataVersion(context.Background())
	require.NoError(t, err)
	require.GreaterOrEqual(t, version, int64(0))
}

func TestPager_ReadEachGoldenSample(t *testing.T) {
	for _, name := range []string{"empty.db", "single-int.db", "multi-row.db", "page-512.db", "utf16le.db", "wal-mode.db"} {
		t.Run(name, func(t *testing.T) {
			p, _, _ := openTestDB(t, name)
			defer p.Close(context.Background())

			cnt, err := p.PageCount(context.Background())
			require.NoError(t, err)
			require.Greater(t, cnt, PageNo(0))

			page1, err := p.ReadPage(context.Background(), 1)
			require.NoError(t, err)
			require.Equal(t, p.PageSize(), len(page1))

			if cnt >= 2 {
				_, err := p.ReadPage(context.Background(), 2)
				require.NoError(t, err)
			}
		})
	}
}

func TestPager_DataVersionAfterCloseReturnsError(t *testing.T) {
	p, _, _ := openTestDB(t, "empty.db")
	require.NoError(t, p.Close(context.Background()))
	_, err := p.DataVersion(context.Background())
	require.Error(t, err)
}

func TestPager_DataVersionRejectsInvalidHeader(t *testing.T) {
	dir := t.TempDir()
	v := osvfs.New(dir)
	f, err := v.Open(context.Background(), filepath.Join(dir, "invalid.db"), vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	page := make([]byte, 4096)
	_, err = f.WriteAt(context.Background(), page, 0)
	require.NoError(t, err)
	p := &filePager{file: f, pageSize: 4096}
	_, err = p.DataVersion(context.Background())
	require.Error(t, err)
	require.NoError(t, f.Close())
}

func TestPager_InvalidPageNo(t *testing.T) {
	p, _, _ := openTestDB(t, "single-int.db")
	defer p.Close(context.Background())

	_, err := p.ReadPage(context.Background(), 0)
	require.ErrorIs(t, err, ErrInvalidPageNo)
	_, err = p.(BTreePageCacher).ReadBTreePage(context.Background(), 0)
	require.ErrorIs(t, err, ErrInvalidPageNo)
}

type shortReadFile struct {
	vfs.File
}

func (f shortReadFile) ReadAt(_ context.Context, p []byte, _ int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) / 2, nil
}

func TestPager_OutOfRange(t *testing.T) {
	p, hdr, _ := openTestDB(t, "single-int.db")
	defer p.Close(context.Background())

	_, err := p.ReadPage(context.Background(), 999)
	require.Error(t, err)
	_, err = p.(BTreePageCacher).ReadBTreePage(context.Background(), 999)
	require.Error(t, err)

	sp, err := New(shortReadFile{}, hdr)
	require.NoError(t, err)
	_, err = sp.ReadPage(context.Background(), 2)
	require.ErrorIs(t, err, ErrPageOutOfRange)
	_, err = sp.(BTreePageCacher).ReadBTreePage(context.Background(), 2)
	require.ErrorIs(t, err, ErrPageOutOfRange)
}

func TestPager_New_NilHeader(t *testing.T) {
	v := osvfs.New("")
	f, err := v.Open(context.Background(), "/dev/null", vfs.OpenReadOnly)
	require.NoError(t, err)
	defer f.Close()
	_, err = New(f, nil)
	require.Error(t, err)
}

func TestPager_New_BadPageSize(t *testing.T) {
	v := osvfs.New("")
	f, err := v.Open(context.Background(), "/dev/null", vfs.OpenReadOnly)
	require.NoError(t, err)
	defer f.Close()
	_, err = New(f, &format.DBHeader{PageSize: 100}) // < MinPageSize
	require.ErrorIs(t, err, format.ErrInvalidPageSize)
}
