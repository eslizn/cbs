package wal

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/eslizn/cbs/vfs"
)

// File is a WAL log on top of a vfs.File. Supports recovery + Read;
// write-side callers can call AppendFrame followed by Commit.
//
// The wal-index (pageNo -> latest frameIdx mapping) is kept in memory
// only. Cross-process readers are supported for read-only access;
// when a writer is active no other process should be reading.
type File struct {
	mu sync.Mutex

	file     vfs.File
	pageSize int

	header Header
	// mxFrame is the count of committed frames (0-based indexing:
	// last frame index = mxFrame-1). 0 means no commits yet.
	mxFrame uint32
	// committedSize is the database size in pages recorded by the last
	// commit marker (SQLite's wal-index nPage); 0 when no commit yet.
	committedSize   uint32
	pageMap         map[uint32]uint32
	pageMapShared   bool
	activeSnapshots int

	// cksum is the running checksum after folding the last committed
	// frame. The next AppendFrame chains from here.
	cksum Checksum

	// scannedFrames is the number of physically valid frames walked during
	// recovery and live refreshes (may exceed mxFrame when the tail holds
	// uncommitted frames). scanCksum is the checksum state after the last
	// scanned frame. Together they let Read re-discover frames appended by
	// other processes without rescanning from the start.
	scannedFrames uint32
	scanCksum     Checksum

	// uncommitted append-buffer: pending[i] is the i-th appended frame
	// since the last Commit; pendingChain[i] is the cksum state after
	// folding that frame into the chain.
	pendingFrames []pendingFrame
	pendingChain  []Checksum
	// headerBuf/frameBuf are reused scratch buffers for header and frame IO.
	headerBuf       []byte
	frameBuf        []byte
	scanBuf         []byte
	needsHeaderInit bool
	observer        Observer

	closed bool
}

// Event is a benchmark/diagnostic WAL timing sample. Observers are disabled
// by default and therefore add no clock or callback cost to normal queries.
type Event struct {
	Operation string
	Duration  time.Duration
	Bytes     int64
}

// Observer receives WAL timing samples. The callback must not re-enter File;
// it is invoked while the WAL mutex is held to keep the instrumentation path
// race-free and deterministic for benchmarks.
type Observer func(Event)

// StateStamp uniquely identifies a committed WAL state (frame count,
// checkpoint sequence, and header salts) for cache invalidation.
type StateStamp struct {
	MxFrame       uint32
	CheckpointSeq uint32
	Salt1         uint32
	Salt2         uint32
}

// Snapshot is an immutable view of the committed WAL index at the point it
// was created.  It avoids the live reader's refresh work (header read and
// frame scan) for every page in a statement.  Frame bytes remain owned by
// File and are copied before being returned, just like File.Read.
//
// A Snapshot is intended for a statement on the same connection.  The owner
// must not Reset or Close the File until the statement has finished.
type Snapshot struct {
	file          *File
	pageMap       map[uint32]uint32
	mxFrame       uint32
	committedSize uint32
	stamp         StateStamp
	released      bool
}

// Sentinel errors for runtime use of File.
var (
	ErrPageSizeMismatch = errors.New("wal: page size in header differs from caller")
	ErrFileClosed       = errors.New("wal: file closed")
	ErrNoCommit         = errors.New("wal: read uncommitted frames disallowed")
	ErrMissingCommit    = errors.New("wal: final frame has no commit marker")
)

// Open opens (or creates+initialises) a WAL file. pageSize must match the
// main database page size; callers obtain it from format.DBHeader.
//
// Recovery is performed inline:
//
//   - If the file is empty, a fresh header with random salt is written.
//   - Otherwise the header is decoded; if version / magic / cksum reject,
//     the file is treated as empty (caller should consider it corrupt and
//     overwrite via fresh init).
//   - Frames are walked in order; the last frame whose salt and cksum
//     validate AND whose CommitSize != 0 is the high-water mark mxFrame.
//     Any later frames are unreachable and will be overwritten on the next
//     AppendFrame.
func Open(ctx context.Context, file vfs.File, pageSize int) (*File, error) {
	if pageSize <= 0 {
		return nil, fmt.Errorf("wal: invalid pageSize %d", pageSize)
	}
	w := &File{
		file:     file,
		pageSize: pageSize,
		pageMap:  make(map[uint32]uint32),
	}
	if err := w.recover(ctx); err != nil {
		return nil, err
	}
	return w, nil
}

// PageSize returns the WAL's page size.
func (w *File) PageSize() int { return w.pageSize }

// SetObserver enables benchmark/diagnostic timing samples. Passing nil
// restores the default zero-overhead path.
func (w *File) SetObserver(observer Observer) {
	w.mu.Lock()
	w.observer = observer
	w.mu.Unlock()
}

func (w *File) emit(operation string, started time.Time, bytes int64) {
	if w.observer != nil {
		w.observer(Event{Operation: operation, Duration: time.Since(started), Bytes: bytes})
	}
}

func (w *File) headerScratch() []byte {
	if cap(w.headerBuf) < HeaderSize {
		w.headerBuf = make([]byte, HeaderSize)
	}
	return w.headerBuf[:HeaderSize]
}

func (w *File) frameScratch(size int) []byte {
	if cap(w.frameBuf) < size {
		w.frameBuf = make([]byte, size)
	}
	return w.frameBuf[:size]
}

// MxFrame returns the count of committed frames. 0 means no committed
// transaction yet (fresh log). Frame indices are 0-based; the last
// committed frame is at index MxFrame()-1.
func (w *File) MxFrame() uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.refreshLocked(context.Background())
	return w.mxFrame
}

// ActiveSnapshots returns the count of active read snapshots pinning the WAL.
func (w *File) ActiveSnapshots() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.activeSnapshots
}

// Header returns a copy of the current WAL header.
func (w *File) Header() Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.header
}

// recover reads the file from start to end, building pageMap up to the
// last commit frame.
func (w *File) recover(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	size, err := w.file.FileSize(ctx)
	if err != nil {
		return err
	}
	if size == 0 {
		return w.initFreshLocked(ctx)
	}
	if size < int64(HeaderSize) {
		return ErrShortBuffer
	}

	hdrBuf := w.headerScratch()
	if _, err := w.file.ReadAt(ctx, hdrBuf, 0); err != nil {
		return err
	}
	h, err := DecodeHeader(hdrBuf)
	if err != nil {
		// Corrupt header -> reinitialise as fresh.
		return w.initFreshLocked(ctx)
	}
	if uint32(w.pageSize) != h.PageSize {
		return ErrPageSizeMismatch
	}
	w.header = *h
	w.cksum = Checksum{S1: h.HeaderCksum1, S2: h.HeaderCksum2}
	w.pageMap = make(map[uint32]uint32)
	w.pageMapShared = false
	w.mxFrame = 0
	w.scannedFrames = 0
	w.scanCksum = w.cksum
	return w.scanFramesLocked(ctx, h)
}

// scanFramesLocked walks frames from the current scan position, validating
// salt and rolling checksum, and promotes committed frames into pageMap.
// Frames after the last commit boundary are ignored (a concurrent writer
// may still be appending them). Caller holds w.mu.
func (w *File) scanFramesLocked(ctx context.Context, h *Header) error {
	frameSize := int64(FrameSize(w.pageSize))
	size, err := w.file.FileSize(ctx)
	if err != nil {
		return err
	}
	maxFrames := uint32(0)
	if size >= int64(HeaderSize) {
		maxFrames = uint32((size - int64(HeaderSize)) / frameSize)
	}
	if w.scannedFrames >= maxFrames {
		return nil
	}
	order := byteOrderForMagic(h.Magic)
	const scanChunkFrames = 256
	remFrames := maxFrames - w.scannedFrames
	chunkFrames := remFrames
	if chunkFrames > scanChunkFrames {
		chunkFrames = scanChunkFrames
	}
	needCap := int(chunkFrames) * int(frameSize)
	if cap(w.scanBuf) < needCap {
		w.scanBuf = make([]byte, needCap)
	}
	pendingMap := make(map[uint32]uint32)
	c := w.scanCksum
	corrupt := false
	for i := w.scannedFrames; i < maxFrames && !corrupt; {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := maxFrames - i
		if batch > scanChunkFrames {
			batch = scanChunkFrames
		}
		chunkLen := int(batch) * int(frameSize)
		chunk := w.scanBuf[:chunkLen]
		off := FrameOffset(w.pageSize, i)
		n, rErr := w.file.ReadAt(ctx, chunk, off)
		if n < int(frameSize) {
			break
		}
		availFrames := uint32(n / int(frameSize))
		if availFrames > batch {
			availFrames = batch
		}
		for j := uint32(0); j < availFrames; j++ {
			frameIdx := i + j
			frameStart := int(j) * int(frameSize)
			frameBuf := chunk[frameStart : frameStart+int(frameSize)]
			fh, err := DecodeFrameHeader(frameBuf[:FrameHeaderSize])
			if err != nil {
				corrupt = true
				break
			}
			if fh.Salt1 != h.Salt1 || fh.Salt2 != h.Salt2 {
				corrupt = true
				break
			}
			// Continue cksum.
			probe := c
			probe.Update(frameBuf[:8], order)
			probe.Update(frameBuf[FrameHeaderSize:], order)
			if probe.S1 != fh.Cksum1 || probe.S2 != fh.Cksum2 {
				corrupt = true
				break
			}
			pendingMap[fh.PageNo] = frameIdx
			c = probe
			if fh.CommitSize != 0 {
				// Commit boundary: promote pendingMap into pageMap and advance the
				// incremental scan watermark only for committed frames.
				w.ensurePageMapWritableLocked()
				for k, v := range pendingMap {
					w.pageMap[k] = v
				}
				clear(pendingMap)
				w.mxFrame = frameIdx + 1
				w.committedSize = fh.CommitSize
				w.cksum = c
				w.scannedFrames = frameIdx + 1
				w.scanCksum = c
			}
		}
		i += availFrames
		if rErr != nil && availFrames < batch {
			break
		}
	}
	return nil
}

// ensurePageMapWritableLocked detaches the writer's index from active
// snapshots before a commit mutates it. Read-only statements therefore avoid
// copying the map on creation while retaining their captured view.
func (w *File) ensurePageMapWritableLocked() {
	if !w.pageMapShared {
		return
	}
	next := make(map[uint32]uint32, len(w.pageMap))
	for pageNo, frame := range w.pageMap {
		next[pageNo] = frame
	}
	w.pageMap = next
	w.pageMapShared = false
}

// fileReplacement is the optional interface osvfs.File implements for
// detecting that another process unlinked and recreated the file (a WAL
// checkpoint). Declared locally to keep vfs.File free of path concerns.
type fileReplacement interface {
	Replaced() bool
	Reopen() error
}

// refreshLocked re-discovers frames appended by other processes. A header
// salt change means the WAL was reset by a checkpoint elsewhere; rescan from
// the start in that case. Caller holds w.mu.
func (w *File) refreshLocked(ctx context.Context) error {
	var started time.Time
	if w.observer != nil {
		started = time.Now()
	}
	defer func() { w.emit("refresh", started, 0) }()
	// Another process may have unlinked the WAL during a checkpoint and a
	// new one created at the same path; our fd would keep reading the
	// deleted inode forever. Detect and re-open so reads follow the file.
	if replacer, ok := w.file.(fileReplacement); ok && replacer.Replaced() {
		if err := replacer.Reopen(); err != nil {
			return nil // keep the current view on reopen failure
		}
	}
	hdrBuf := w.headerScratch()
	if n, err := w.file.ReadAt(ctx, hdrBuf, 0); err != nil || n < HeaderSize {
		if size, serr := w.file.FileSize(ctx); serr == nil && size == 0 {
			seq := w.header.CheckpointSeq
			w.header = Header{CheckpointSeq: seq}
			w.needsHeaderInit = true
			w.pageMap = make(map[uint32]uint32)
			w.pageMapShared = false
			w.mxFrame = 0
			w.committedSize = 0
			w.scannedFrames = 0
			w.cksum = Checksum{}
			w.scanCksum = Checksum{}
		}
		return nil // header unreadable: keep current view
	}
	h, err := DecodeHeader(hdrBuf)
	if err != nil {
		return nil
	}
	w.needsHeaderInit = false
	if uint32(w.pageSize) != h.PageSize {
		return ErrPageSizeMismatch
	}
	if h.Salt1 != w.header.Salt1 || h.Salt2 != w.header.Salt2 {
		// Foreign reset (checkpoint elsewhere): full rescan.
		w.header = *h
		w.cksum = Checksum{S1: h.HeaderCksum1, S2: h.HeaderCksum2}
		w.pageMap = make(map[uint32]uint32)
		w.pageMapShared = false
		w.mxFrame = 0
		w.committedSize = 0
		w.scannedFrames = 0
		w.scanCksum = w.cksum
	}
	if len(w.pendingFrames) > 0 {
		return nil
	}
	return w.scanFramesLocked(ctx, h)
}

// initFreshLocked writes a brand-new WAL header (caller holds w.mu).
func (w *File) initFreshLocked(ctx context.Context) error {
	return w.initFreshWithSeqLocked(ctx, 0)
}

func (w *File) initFreshWithSeqLocked(ctx context.Context, checkpointSeq uint32) error {
	if err := w.file.Truncate(ctx, 0); err != nil {
		return err
	}
	var saltBytes [8]byte
	if _, err := rand.Read(saltBytes[:]); err != nil {
		return err
	}
	w.header = Header{
		Magic:         MagicLE,
		FormatVersion: FormatVersion,
		PageSize:      uint32(w.pageSize),
		CheckpointSeq: checkpointSeq,
		Salt1:         binary.BigEndian.Uint32(saltBytes[0:4]),
		Salt2:         binary.BigEndian.Uint32(saltBytes[4:8]),
	}
	hdrBuf := w.headerScratch()
	if err := w.header.Encode(hdrBuf); err != nil {
		return err
	}
	if _, err := w.file.WriteAt(ctx, hdrBuf, 0); err != nil {
		return err
	}
	if err := w.file.Sync(ctx, vfs.SyncNormal); err != nil {
		return err
	}
	w.needsHeaderInit = false
	w.cksum = Checksum{S1: w.header.HeaderCksum1, S2: w.header.HeaderCksum2}
	w.mxFrame = 0
	w.committedSize = 0
	w.scannedFrames = 0
	w.scanCksum = w.cksum
	w.pageMap = make(map[uint32]uint32)
	w.pageMapShared = false
	return nil
}

// AppendFrame writes one (pageNo, content) frame at the end of the log.
// commitSize == 0 marks a non-commit frame; non-zero finalises the
// transaction (caller must Sync afterwards via Commit).
//
// content must be exactly w.pageSize bytes.
//
// AppendFrame does NOT promote pageMap: only Commit does, so concurrent
// readers continue to see the previous snapshot until commit.
func (w *File) AppendFrame(ctx context.Context, pageNo uint32, content []byte, commitSize uint32) (uint32, error) {
	if len(content) != w.pageSize {
		return 0, fmt.Errorf("wal: page content must be %d bytes, got %d", w.pageSize, len(content))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var started time.Time
	if w.observer != nil {
		started = time.Now()
	}
	defer func() { w.emit("append", started, int64(FrameSize(w.pageSize))) }()
	if w.closed {
		return 0, ErrFileClosed
	}
	if len(w.pendingFrames) == 0 {
		if err := w.refreshLocked(ctx); err != nil {
			return 0, err
		}
		if w.needsHeaderInit || w.header.Magic == 0 {
			if err := w.initFreshWithSeqLocked(ctx, w.header.CheckpointSeq); err != nil {
				return 0, err
			}
		}
	}

	idx := w.uncommittedFrameCountLocked()
	off := FrameOffset(w.pageSize, idx)
	frameSize := FrameSize(w.pageSize)
	buf := w.frameScratch(frameSize)
	order := byteOrderForMagic(w.header.Magic)
	c := encodeFrame(buf, pageNo, commitSize, w.header.Salt1, w.header.Salt2, content, w.uncommittedCksumLocked(), order)
	if _, err := w.file.WriteAt(ctx, buf, off); err != nil {
		return 0, err
	}

	w.appendUncommittedLocked(pageNo, idx, commitSize, c)
	return idx, nil
}

// Frame is one (pageNo, content) pair passed to CommitFrames.
type Frame struct {
	PageNo  uint32
	Content []byte
}

// CommitFrames encodes all frames into a single contiguous buffer, writes
// them with one WriteAt, syncs the WAL once, and promotes them atomically.
func (w *File) CommitFrames(ctx context.Context, frames []Frame, commitSize uint32) (uint32, error) {
	return w.CommitFramesExpected(ctx, frames, commitSize, nil)
}

// CommitFramesExpected behaves like CommitFrames, additionally checking after
// refreshing the WAL that the committed StateStamp still matches expected when
// expected is non-nil (returning vfs.ErrBusySnapshot on concurrent commits).
func (w *File) CommitFramesExpected(ctx context.Context, frames []Frame, commitSize uint32, expected *StateStamp) (uint32, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, ErrFileClosed
	}
	if len(frames) == 0 {
		return w.mxFrame, nil
	}
	if commitSize == 0 {
		return 0, ErrMissingCommit
	}
	if len(w.pendingFrames) == 0 {
		if err := w.refreshLocked(ctx); err != nil {
			return 0, err
		}
	}
	if expected != nil && w.stateStampLocked() != *expected {
		return 0, vfs.ErrBusySnapshot
	}
	if w.needsHeaderInit || w.header.Magic == 0 {
		if err := w.initFreshWithSeqLocked(ctx, w.header.CheckpointSeq); err != nil {
			return 0, err
		}
	}
	frameSize := FrameSize(w.pageSize)
	baseIdx := w.uncommittedFrameCountLocked()
	off := FrameOffset(w.pageSize, baseIdx)
	buf := w.frameScratch(len(frames) * frameSize)
	order := byteOrderForMagic(w.header.Magic)
	c := w.uncommittedCksumLocked()
	for i, fr := range frames {
		if len(fr.Content) != w.pageSize {
			return 0, fmt.Errorf("wal: page content must be %d bytes, got %d", w.pageSize, len(fr.Content))
		}
		cs := uint32(0)
		if i == len(frames)-1 {
			cs = commitSize
		}
		c = encodeFrame(buf[i*frameSize:(i+1)*frameSize], fr.PageNo, cs, w.header.Salt1, w.header.Salt2, fr.Content, c, order)
	}
	if _, err := w.file.WriteAt(ctx, buf, off); err != nil {
		_ = w.file.Truncate(ctx, off)
		return 0, err
	}
	if err := w.file.Sync(ctx, vfs.SyncFull); err != nil {
		_ = w.file.Truncate(ctx, off)
		return 0, err
	}
	w.ensurePageMapWritableLocked()
	for _, pf := range w.pendingFrames {
		w.pageMap[pf.pageNo] = pf.idx
	}
	for i, fr := range frames {
		w.pageMap[fr.PageNo] = baseIdx + uint32(i)
	}
	w.mxFrame = baseIdx + uint32(len(frames))
	w.committedSize = commitSize
	w.cksum = c
	w.scannedFrames = w.mxFrame
	w.scanCksum = c
	w.pendingFrames = w.pendingFrames[:0]
	w.pendingChain = w.pendingChain[:0]
	return w.mxFrame, nil
}

// encodeFrame writes a 24-byte WAL frame header + page payload into dst and
// returns the updated chained checksum without heap allocations.
func encodeFrame(dst []byte, pageNo, commitSize, salt1, salt2 uint32, content []byte, c Checksum, order binary.ByteOrder) Checksum {
	binary.BigEndian.PutUint32(dst[0:4], pageNo)
	binary.BigEndian.PutUint32(dst[4:8], commitSize)
	binary.BigEndian.PutUint32(dst[8:12], salt1)
	binary.BigEndian.PutUint32(dst[12:16], salt2)
	c.Update(dst[0:8], order)
	copy(dst[FrameHeaderSize:], content)
	c.Update(dst[FrameHeaderSize:], order)
	binary.BigEndian.PutUint32(dst[16:20], c.S1)
	binary.BigEndian.PutUint32(dst[20:24], c.S2)
	return c
}

// uncommitted state (mu held) ---------------------------------------------

// We track frames written since the last Commit in tentative slices on
// the File so that Commit can atomically promote them.

type pendingFrame struct {
	idx        uint32
	pageNo     uint32
	commitSize uint32
}

// (We embed these as fields on File via separate methods rather than
// declaring a sub-struct, to keep the file shape flat.)

// extra fields appended via setters below for clarity.

func (w *File) uncommittedFrameCountLocked() uint32 {
	return w.mxFrame + uint32(len(w.pendingFrames))
}

func (w *File) uncommittedCksumLocked() Checksum {
	if len(w.pendingFrames) == 0 {
		return w.cksum
	}
	return w.pendingChain[len(w.pendingChain)-1]
}

func (w *File) appendUncommittedLocked(pageNo, idx, commitSize uint32, c Checksum) {
	w.pendingFrames = append(w.pendingFrames, pendingFrame{idx: idx, pageNo: pageNo, commitSize: commitSize})
	w.pendingChain = append(w.pendingChain, c)
}

// Commit promotes pending frames into the wal-index and Syncs the underlying
// file. The last appended frame's CommitSize must already be non-zero
// (callers should pass commitSize > 0 on the final AppendFrame).
//
// Returns the new mxFrame.
func (w *File) Commit(ctx context.Context) (uint32, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var started time.Time
	if w.observer != nil {
		started = time.Now()
	}
	defer func() { w.emit("commit", started, 0) }()
	if w.closed {
		return 0, ErrFileClosed
	}
	if len(w.pendingFrames) == 0 {
		return w.mxFrame, nil
	}
	if w.pendingFrames[len(w.pendingFrames)-1].commitSize == 0 {
		return 0, ErrMissingCommit
	}
	if err := w.file.Sync(ctx, vfs.SyncFull); err != nil {
		return 0, err
	}
	// Promote.
	w.ensurePageMapWritableLocked()
	last := w.pendingFrames[len(w.pendingFrames)-1]
	for _, pf := range w.pendingFrames {
		w.pageMap[pf.pageNo] = pf.idx
	}
	w.mxFrame = last.idx + 1
	if last.commitSize != 0 {
		w.committedSize = last.commitSize
	}
	w.cksum = w.pendingChain[len(w.pendingChain)-1]
	w.scannedFrames = w.mxFrame
	w.scanCksum = w.cksum
	w.pendingFrames = w.pendingFrames[:0]
	w.pendingChain = w.pendingChain[:0]
	return w.mxFrame, nil
}

// Rollback discards any uncommitted appended frames and truncates the WAL back
// to the last committed frame so rolled-back frames cannot resurrect on scan.
func (w *File) Rollback() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pendingFrames) > 0 && !w.closed {
		_ = w.file.Truncate(context.Background(), FrameOffset(w.pageSize, w.mxFrame))
	}
	w.pendingFrames = w.pendingFrames[:0]
	w.pendingChain = w.pendingChain[:0]
}

// MaxPageNo returns the largest pageNo seen in any committed frame, or 0
// if the wal-index is empty. Used by pager.PageCount to extend the
// "logical db page count" beyond the main file's size when commits have
// not yet been checkpointed back to the file.

// CommittedSize returns the database size in pages recorded by the most
// recent commit marker, or 0 when nothing has committed. After an
// auto-vacuum truncation this is smaller than MaxPageNo.
func (w *File) CommittedSize() uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.committedSize
}
func (w *File) MaxPageNo() uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	max := uint32(0)
	for k := range w.pageMap {
		if k > max {
			max = k
		}
	}
	return max
}

func (w *File) readVerifiedFrameLocked(ctx context.Context, idx, pageNo, salt1, salt2 uint32) ([]byte, error) {
	raw := make([]byte, FrameSize(w.pageSize))
	if _, err := w.file.ReadAt(ctx, raw, FrameOffset(w.pageSize, idx)); err != nil {
		return nil, err
	}
	fh, _ := DecodeFrameHeader(raw[:FrameHeaderSize])
	if fh.Salt1 != salt1 || fh.Salt2 != salt2 || fh.PageNo != pageNo {
		return nil, ErrSaltMismatch
	}
	return raw[FrameHeaderSize:], nil
}

// Read returns the page bytes for pageNo from the WAL if a committed frame
// exists, plus a flag indicating presence. ok==false means the caller
// should fall back to the main db file.
func (w *File) Read(ctx context.Context, pageNo uint32) ([]byte, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.refreshLocked(ctx); err != nil {
		return nil, false, err
	}
	idx, ok := w.pageMap[pageNo]
	if !ok {
		return nil, false, nil
	}
	buf, err := w.readVerifiedFrameLocked(ctx, idx, pageNo, w.header.Salt1, w.header.Salt2)
	if err != nil {
		return nil, false, err
	}
	return buf, true, nil
}

func (w *File) stateStampLocked() StateStamp {
	return StateStamp{
		MxFrame:       w.mxFrame,
		CheckpointSeq: w.header.CheckpointSeq,
		Salt1:         w.header.Salt1,
		Salt2:         w.header.Salt2,
	}
}

// StateStamp refreshes from disk and returns the current committed WAL stamp.
func (w *File) StateStamp(ctx context.Context) (StateStamp, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.refreshLocked(ctx); err != nil {
		return StateStamp{}, err
	}
	return w.stateStampLocked(), nil
}

// CurrentStamp returns the in-memory committed WAL stamp without disk refresh.
func (w *File) CurrentStamp() StateStamp {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stateStampLocked()
}

// Snapshot captures the latest committed WAL mapping.  Unlike Read, reads
// through the returned snapshot never refresh the WAL, so a multi-page query
// pays discovery cost once rather than once per page.
func (w *File) Snapshot(ctx context.Context) (*Snapshot, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var started time.Time
	if w.observer != nil {
		started = time.Now()
	}
	defer func() { w.emit("snapshot", started, 0) }()
	if w.closed {
		return nil, ErrFileClosed
	}
	if err := w.refreshLocked(ctx); err != nil {
		return nil, err
	}
	w.activeSnapshots++
	w.pageMapShared = true
	return &Snapshot{
		file:          w,
		pageMap:       w.pageMap,
		mxFrame:       w.mxFrame,
		committedSize: w.committedSize,
		stamp:         w.stateStampLocked(),
	}, nil
}

// StateStamp returns the WAL state stamp captured when this snapshot was created.
func (s *Snapshot) StateStamp() StateStamp { return s.stamp }

// Close releases the statement reference held by this snapshot. It is
// idempotent so pager/Rows cleanup can safely call it more than once.
func (s *Snapshot) Close() error {
	if s == nil {
		return nil
	}
	w := s.file
	w.mu.Lock()
	defer w.mu.Unlock()
	if !s.released {
		s.released = true
		if w.activeSnapshots > 0 {
			w.activeSnapshots--
		}
		if w.activeSnapshots == 0 {
			w.pageMapShared = false
		}
	}
	return nil
}

// Read returns the page bytes from the captured WAL view.  ok == false means
// this snapshot has no committed frame for pageNo and callers should use the
// main database file.
func (s *Snapshot) Read(ctx context.Context, pageNo uint32) ([]byte, bool, error) {
	w := s.file
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, false, ErrFileClosed
	}
	idx, ok := s.pageMap[pageNo]
	if !ok {
		return nil, false, nil
	}
	buf, err := w.readVerifiedFrameLocked(ctx, idx, pageNo, s.stamp.Salt1, s.stamp.Salt2)
	if err != nil {
		return nil, false, err
	}
	return buf, true, nil
}

// MxFrame returns the committed frame count captured by Snapshot.
func (s *Snapshot) MxFrame() uint32 { return s.mxFrame }

// CommittedSize returns the database page count captured by Snapshot.
func (s *Snapshot) CommittedSize() uint32 { return s.committedSize }

// MaxPageNo returns the highest page number with a frame in Snapshot.
func (s *Snapshot) MaxPageNo() uint32 {
	max := uint32(0)
	for pageNo := range s.pageMap {
		if pageNo > max {
			max = pageNo
		}
	}
	return max
}

// CommittedPages returns the list of (pageNo, latest-frameIdx) entries
// currently visible in the WAL's wal-index. The returned slice is a
// snapshot; mutating it does not affect WAL state. Used by the cbs
// upload path to drain committed frames into the main file.
func (w *File) CommittedPages() []uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]uint32, 0, len(w.pageMap))
	for k := range w.pageMap {
		out = append(out, k)
	}
	return out
}

// Close releases the WAL. Pending frames are discarded.
func (w *File) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	w.pendingFrames = nil
	w.pendingChain = nil
	return nil
}

// Reset truncates the WAL file and re-initialises the header with a fresh
// salt. After Reset the WAL behaves like a freshly Open'd one: mxFrame is 0
// and pageMap is empty. Used by writers that have just persisted the
// committed frames to the main db file (the cbs upload path) so that
// subsequent reads bypass WAL entirely and go straight to the main file.
func (w *File) Reset(ctx context.Context) error {
	return w.ResetWithTruncate(ctx, false)
}

// ResetWithTruncate resets the WAL after all committed frames have been
// checkpointed and synced to the main database file. When truncateToZero is
// true, the WAL file is truncated to 0 bytes and header creation is deferred
// until the next write frame (matching SQLite TRUNCATE checkpoint mode).
func (w *File) ResetWithTruncate(ctx context.Context, truncateToZero bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ErrFileClosed
	}
	nextSeq := w.header.CheckpointSeq + 1
	w.pendingFrames = w.pendingFrames[:0]
	w.pendingChain = w.pendingChain[:0]
	w.pageMap = make(map[uint32]uint32)
	w.pageMapShared = false
	w.mxFrame = 0
	w.committedSize = 0
	w.scannedFrames = 0
	w.cksum = Checksum{}
	w.scanCksum = Checksum{}
	if truncateToZero {
		if err := w.file.Truncate(ctx, 0); err != nil {
			return err
		}
		if err := w.file.Sync(ctx, vfs.SyncFull); err != nil {
			return err
		}
		w.header = Header{CheckpointSeq: nextSeq}
		w.needsHeaderInit = true
		return nil
	}
	return w.initFreshWithSeqLocked(ctx, nextSeq)
}
