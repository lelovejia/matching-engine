package matching

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ═══════════════════════════════════════════════════════════
// WAL（Write-Ahead Log）— 先写盘，再撮合
// ═══════════════════════════════════════════════════════════
//
// 设计要点：
//   1. 二进制紧凑编码：每条订单 48 字节（vs JSON ~200 字节）
//   2. 批量刷盘：缓冲区积攒到 64KB 或 100 条或 10ms 才 fsync
//   3. 分段轮转：每个 .log 文件 64MB 封存，防止单文件无限增长
//   4. CRC32 校验：每条记录校验和，crash 时识别半条写入
//   5. 恢复时丢弃首条 crc 不匹配的及之后所有数据
//      （crash-safe：fsync 是原子的，要么全写要么全没写）

// ─── 格式定义 ───

// 每帧结构（二进制 LittleEndian）：
//   [0:4]   crc32   (校验和，覆盖 [6:48])
//   [4:6]   length  (固定 42，字段冗余，便于人类阅读)
//   [6:7]   type    (1=PlaceOrder)
//   [7:15]  pair    (8 字节字符串，右补 0)
//   [15:23] orderID (int64)
//   [23:31] userID  (int64)
//   [31:32] flags   (bit[0:3]=side, bit[4:7]=orderType)
//   [32:40] price   (int64，定点价)
//   [40:48] qty     (int64，定点量)

const (
	walFrameSize     = 48
	walTypePlaceOrder = 1
	walMaxBufSize    = 64 * 1024      // 64KB 触发刷盘
	walMaxBatch      = 100            // 100 条触发刷盘
	walMaxInterval   = 10 * time.Millisecond // 最迟 10ms 刷一次
	walMaxFileSize   = 64 * 1024 * 1024 // 64MB 轮转
)

// WALEntry 内存中的 WAL 记录
type WALEntry struct {
	Type      uint8
	Pair      string
	OrderID   int64
	UserID    int64
	Side      Side
	OrderType OrderType
	Price     Price
	Qty       Qty
}

// encode 将 WALEntry 编码为 48 字节帧
func (e *WALEntry) encode() []byte {
	buf := make([]byte, walFrameSize)

	// offset 6: type
	buf[6] = e.Type

	// offset 7-15: pair (fixed 8 bytes, right-padded with zeros)
	copy(buf[7:15], []byte(e.Pair))

	binary.LittleEndian.PutUint64(buf[15:23], uint64(e.OrderID))
	binary.LittleEndian.PutUint64(buf[23:31], uint64(e.UserID))
	buf[31] = byte(e.Side)<<4 | byte(e.OrderType)
	binary.LittleEndian.PutUint64(buf[32:40], uint64(e.Price))
	binary.LittleEndian.PutUint64(buf[40:48], uint64(e.Qty))

	// payload length (offset 4-6)
	binary.LittleEndian.PutUint16(buf[4:6], 42)

	// CRC32 of payload (offset 6-48)
	cs := crc32.ChecksumIEEE(buf[6:48])
	binary.LittleEndian.PutUint32(buf[0:4], cs)

	return buf
}

// decodeFrame 解码 48 字节帧
func decodeFrame(frame []byte) (WALEntry, error) {
	if len(frame) < walFrameSize {
		return WALEntry{}, fmt.Errorf("frame too short: %d bytes", len(frame))
	}

	// CRC32 校验
	expected := binary.LittleEndian.Uint32(frame[0:4])
	actual := crc32.ChecksumIEEE(frame[6:48])
	if expected != actual {
		return WALEntry{}, fmt.Errorf("CRC32 mismatch: expected %08x, got %08x", expected, actual)
	}

	e := WALEntry{
		Type:  frame[6],
		Pair:  string(trimRight(frame[7:15], 0)),
		OrderID: int64(binary.LittleEndian.Uint64(frame[15:23])),
		UserID:  int64(binary.LittleEndian.Uint64(frame[23:31])),
		Side:    Side(frame[31] >> 4),
		OrderType: OrderType(frame[31] & 0x0F),
		Price:   Price(binary.LittleEndian.Uint64(frame[32:40])),
		Qty:     Qty(binary.LittleEndian.Uint64(frame[40:48])),
	}

	return e, nil
}

func trimRight(b []byte, v byte) []byte {
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] != v {
			return b[:i+1]
		}
	}
	return nil
}

// ═══════════════════════════════════════════════════════════
// WALWriter — 高性能批量写入
// ═══════════════════════════════════════════════════════════

type WALWriter struct {
	dir      string
	file     *os.File
	seq      uint32 // 当前轮转序号
	buf      []byte
	count    int
	mu       sync.Mutex
	lastSync time.Time
	offset   int64 // 当前文件中的写入偏移（用于快照标记位置）
}

// NewWALWriter 打开 WAL，自动恢复最后一个未满文件继续写
func NewWALWriter(dir string) (*WALWriter, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}

	w := &WALWriter{dir: dir}

	// 找当前最大序号的文件
	files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	seqs := make([]int, 0, len(files))
	for _, f := range files {
		var s int
		fmt.Sscanf(filepath.Base(f), "%d.log", &s)
		seqs = append(seqs, s)
	}
	sort.Ints(seqs)

	if len(seqs) > 0 {
		w.seq = uint32(seqs[len(seqs)-1])
	} else {
		w.seq = 0
	}

	if err := w.openCurrent(); err != nil {
		return nil, err
	}

	return w, nil
}

func (w *WALWriter) openCurrent() error {
	path := filepath.Join(w.dir, fmt.Sprintf("%06d.log", w.seq))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}

	// 获取当前文件大小（续写偏移）
	info, _ := f.Stat()
	w.offset = info.Size()

	w.file = f
	return nil
}

// Append 追加一条 WAL 记录。调用方负责保证线程安全。
func (w *WALWriter) Append(entry WALEntry) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	frame := entry.encode()
	w.buf = append(w.buf, frame...)
	w.count++

	// 三个触发条件满足任一就刷盘
	if len(w.buf) >= walMaxBufSize || w.count >= walMaxBatch || time.Since(w.lastSync) > walMaxInterval {
		return w.flushLocked()
	}

	// 检查是否需要轮转
	if w.offset+int64(len(w.buf)) >= walMaxFileSize {
		return w.rotateLocked()
	}

	return nil
}

func (w *WALWriter) flushLocked() error {
	if len(w.buf) == 0 {
		return nil
	}

	n, err := w.file.Write(w.buf)
	if err != nil {
		return fmt.Errorf("WAL write error: %w", err)
	}

	if err := w.file.Sync(); err != nil {
		return fmt.Errorf("WAL fsync error: %w", err)
	}

	w.offset += int64(n)
	w.buf = w.buf[:0]
	w.count = 0
	w.lastSync = time.Now()
	return nil
}

// Flush 强制刷盘（外部调用：优雅关闭前）
func (w *WALWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushLocked()
}

func (w *WALWriter) rotateLocked() error {
	if err := w.flushLocked(); err != nil {
		return err
	}

	w.file.Close()

	w.seq++
	return w.openCurrent()
}

// Close 刷盘并关闭文件
func (w *WALWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.flushLocked(); err != nil {
		return err
	}
	return w.file.Close()
}

// CurrentSeq 返回当前写入的文件序号和偏移（供快照标记位置）
func (w *WALWriter) CurrentPosition() (seq uint32, offset int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq, w.offset + int64(len(w.buf))
}

// ═══════════════════════════════════════════════════════════
// WALReader — 顺序读取 + CRC32 校验恢复
// ═══════════════════════════════════════════════════════════

type WALReader struct {
	file *os.File
	seq  uint32
}

// openWALReader 打开指定序号的 WAL 文件
func openWALReader(dir string, seq uint32) (*WALReader, error) {
	path := filepath.Join(dir, fmt.Sprintf("%06d.log", seq))
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &WALReader{file: f, seq: seq}, nil
}

// seekTo 跳到指定偏移（快照恢复后从断点继续）
func (r *WALReader) seekTo(offset int64) error {
	_, err := r.file.Seek(offset, io.SeekStart)
	return err
}

// ReadAll 读取文件中所有有效帧，遇 crc 不匹配则停止
func (r *WALReader) ReadAll() ([]WALEntry, error) {
	var entries []WALEntry
	buf := make([]byte, 8192)
	var leftover []byte

	for {
		n, err := r.file.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			return entries, fmt.Errorf("WAL read error: %w", err)
		}

		data := append(leftover, buf[:n]...)
		leftover = nil

		// 按帧边界解析（每帧 48 字节）
		for len(data) >= walFrameSize {
			entry, err := decodeFrame(data[:walFrameSize])
			if err != nil {
				// CRC 校验失败 → crash 时写了半条，丢弃后续所有
				return entries, nil
			}
			entries = append(entries, entry)
			data = data[walFrameSize:]
		}

		leftover = data
	}

	return entries, nil
}

// Close 关闭文件
func (r *WALReader) Close() error {
	return r.file.Close()
}

// ═══════════════════════════════════════════════════════════
// WAL 文件扫描 + 恢复入口
// ═══════════════════════════════════════════════════════════

// ListWALFiles 列出 WAL 目录下所有 .log 文件（按序号排序）
func ListWALFiles(dir string) ([]uint32, error) {
	pattern := filepath.Join(dir, "*.log")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}

	seqs := make([]uint32, 0, len(matches))
	for _, m := range matches {
		var s uint32
		fmt.Sscanf(filepath.Base(m), "%d.log", &s)
		seqs = append(seqs, s)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	return seqs, nil
}

// RecoverFromWAL 从 WAL 目录恢复整个引擎的全部交易对
func RecoverFromWAL(walDir string) ([]WALEntry, error) {
	seqs, err := ListWALFiles(walDir)
	if err != nil {
		return nil, err
	}

	var all []WALEntry
	for _, seq := range seqs {
		reader, err := openWALReader(walDir, seq)
		if err != nil {
			return nil, fmt.Errorf("open WAL %06d.log: %w", seq, err)
		}

		entries, err := reader.ReadAll()
		reader.Close()
		if err != nil {
			return nil, err
		}
		all = append(all, entries...)
	}

	return all, nil
}
