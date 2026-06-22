package matching

import (
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ═══════════════════════════════════════════════════════════
// Snapshot — 订单簿全量快照
// ═══════════════════════════════════════════════════════════
//
// 为什么需要 snapshot？
//   纯 WAL 恢复 = 重放全部历史订单，100 万条 → 10 秒+
//   snapshot + 增量 WAL = 加载快照 + 重放最后 10 秒的 WAL → 1ms
//
// 格式：
//   用 encoding/gob（Go 内置序列化，不依赖 protoc）。
//   对 B-Tree 做一次遍历转成 slice，然后 gob.Encode。

// SnapLevel 快照中的一个价格档位（等价于 PriceLevel 但可序列化）
type SnapLevel struct {
	Price  Price
	Orders []SnapOrder
}

// SnapOrder 快照中的订单（精简版，只保留撮合所需字段）
type SnapOrder struct {
	ID        int64
	UserID    int64
	Price     Price
	Quantity  Qty
	FilledQty Qty
	Side      Side
}

// PairSnapshot 单个交易对的快照
type PairSnapshot struct {
	Pair string
	Bids []SnapLevel
	Asks []SnapLevel
}

// SnapshotHeader 快照元信息
type SnapshotHeader struct {
	WALSeq   uint32 // 该快照对应到哪个 WAL 文件
	WALOff   int64  // 对应到 WAL 文件内哪个字节偏移
	Time     int64  // UNIX 纳秒时间戳
}

// ═══════════════════════════════════════════════════════════
// 序列化 / 反序列化
// ═══════════════════════════════════════════════════════════

func makeSnapLevels(levels []*PriceLevel) []SnapLevel {
	out := make([]SnapLevel, len(levels))
	for i, pl := range levels {
		orders := make([]SnapOrder, 0, pl.Orders.Len())
		for e := pl.Orders.Front(); e != nil; e = e.Next() {
			o := e.Value.(*Order)
			orders = append(orders, SnapOrder{
				ID:        o.ID,
				UserID:    o.UserID,
				Price:     o.Price,
				Quantity:  o.Quantity,
				FilledQty: o.FilledQty,
				Side:      o.Side,
			})
		}
		out[i] = SnapLevel{Price: pl.Price, Orders: orders}
	}
	return out
}

// SnapshotPair 导出单个交易对的快照
func (e *Engine) SnapshotPair(pair string) (*PairSnapshot, error) {
	e.mu.RLock()
	actor, exists := e.books[pair]
	e.mu.RUnlock()

	if !exists {
		return nil, ErrPairNotFound
	}

	return &PairSnapshot{
		Pair: pair,
		Bids: makeSnapLevels(actor.book.SortedBids()),
		Asks: makeSnapLevels(actor.book.SortedAsks()),
	}, nil
}

// SaveSnapshot 将快照写入磁盘
// 约定：最后完成的快照放在 latest.snap，旧的轮转保留
func SaveSnapshot(dir string, header SnapshotHeader, snaps ...PairSnapshot) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	tmpPath := filepath.Join(dir, "latest.snap.tmp")
	finalPath := filepath.Join(dir, "latest.snap")

	f, err := os.Create(tmpPath)
	if err != nil {
		return err
	}

	enc := gob.NewEncoder(f)
	data := struct {
		Header   SnapshotHeader
		Snapshots []PairSnapshot
	}{header, snaps}

	if err := enc.Encode(data); err != nil {
		f.Close()
		return fmt.Errorf("snapshot encode: %w", err)
	}

	f.Sync()
	f.Close()

	// 原子替换（Linux/macOS 上 rename 是原子的）
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("snapshot rename: %w", err)
	}

	return nil
}

// LoadSnapshot 加载最新快照
func LoadSnapshot(dir string) (SnapshotHeader, []PairSnapshot, error) {
	path := filepath.Join(dir, "latest.snap")

	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return SnapshotHeader{}, nil, nil
		}
		return SnapshotHeader{}, nil, err
	}
	defer f.Close()

	dec := gob.NewDecoder(f)
	var data struct {
		Header   SnapshotHeader
		Snapshots []PairSnapshot
	}

	if err := dec.Decode(&data); err != nil {
		return SnapshotHeader{}, nil, fmt.Errorf("snapshot decode: %w", err)
	}

	return data.Header, data.Snapshots, nil
}

// ═══════════════════════════════════════════════════════════
// 定时快照协程
// ═══════════════════════════════════════════════════════════

// StartSnapshotter 启动定时快照协程（每 N 秒 dump 一次）
func (e *Engine) StartSnapshotter(snapDir string, interval time.Duration, wal *WALWriter) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for range ticker.C {
			e.mu.RLock()
			pairs := make([]string, 0, len(e.books))
			for pair := range e.books {
				pairs = append(pairs, pair)
			}
			e.mu.RUnlock()

			if len(pairs) == 0 {
				continue
			}

			var snaps []PairSnapshot
			for _, pair := range pairs {
				snap, err := e.SnapshotPair(pair)
				if err != nil {
					continue
				}
				snaps = append(snaps, *snap)
			}

			seq, off := wal.CurrentPosition()
			header := SnapshotHeader{
				WALSeq: seq,
				WALOff: off,
				Time:   time.Now().UnixNano(),
			}

			if err := SaveSnapshot(snapDir, header, snaps...); err != nil {
				// 生产环境：告警。Demo：忽略
				continue
			}
		}
	}()
}
