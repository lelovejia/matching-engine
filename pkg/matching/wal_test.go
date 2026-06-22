package matching

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWALEncodeDecode(t *testing.T) {
	entry := WALEntry{
		Type:      walTypePlaceOrder,
		Pair:      "BTC-USDT",
		OrderID:   42,
		UserID:    7,
		Side:      Buy,
		OrderType: Limit,
		Price:     ToPrice(100.50),
		Qty:       ToQty(0.3),
	}

	frame := entry.encode()
	if len(frame) != walFrameSize {
		t.Fatalf("frame size: expected %d, got %d", walFrameSize, len(frame))
	}

	decoded, err := decodeFrame(frame)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	if decoded.Pair != "BTC-USDT" {
		t.Errorf("pair: got %q", decoded.Pair)
	}
	if decoded.UserID != 7 {
		t.Errorf("userID: got %d", decoded.UserID)
	}
	if decoded.Side != Buy {
		t.Errorf("side: got %v", decoded.Side)
	}
	if decoded.OrderType != Limit {
		t.Errorf("orderType: got %v", decoded.OrderType)
	}
	if decoded.Price != ToPrice(100.50) {
		t.Errorf("price: got %d", decoded.Price)
	}
	if decoded.Qty != ToQty(0.3) {
		t.Errorf("qty: got %d", decoded.Qty)
	}
}

func TestWALCorruptedFrame(t *testing.T) {
	entry := WALEntry{
		Type:  walTypePlaceOrder,
		Pair:  "ETH-USDT",
		Price: ToPrice(100),
		Qty:   ToQty(1),
	}
	frame := entry.encode()

	// 破坏最后一个字节（模拟半条写入）
	frame[47] ^= 0xFF

	_, err := decodeFrame(frame)
	if err == nil {
		t.Fatal("expected CRC error, got nil")
	}
}

func TestWALWriteAndRead(t *testing.T) {
	dir := t.TempDir()

	// 写入
	writer, err := NewWALWriter(dir)
	if err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 10; i++ {
		entry := WALEntry{
			Type:      walTypePlaceOrder,
			Pair:      "BTC-USDT",
			OrderID:   int64(i),
			UserID:    100,
			Side:      Buy,
			OrderType: Limit,
			Price:     ToPrice(float64(i) * 10),
			Qty:       ToQty(0.1),
		}
		if err := writer.Append(entry); err != nil {
			t.Fatal(err)
		}
	}

	writer.Flush()
	writer.Close()

	// 读取
	seqs, err := ListWALFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 1 {
		t.Fatalf("expected 1 WAL file, got %d", len(seqs))
	}

	reader, err := openWALReader(dir, seqs[0])
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	entries, err := reader.ReadAll()
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 10 {
		t.Fatalf("expected 10 entries, got %d", len(entries))
	}

	for i, e := range entries {
		if e.OrderID != int64(i+1) {
			t.Errorf("entry %d: expected orderID=%d, got %d", i, i+1, e.OrderID)
		}
		if e.Price != ToPrice(float64(i+1)*10) {
			t.Errorf("entry %d: price mismatch", i)
		}
	}
}

func TestWALRecoverEngine(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "wal")

	// 创建引擎并下单
	eng, err := NewEngineWithWAL(walDir)
	if err != nil {
		t.Fatal(err)
	}
	eng.AddPair("BTC-USDT")

	// 先挂卖单
	eng.PlaceOrder("BTC-USDT", 1, Sell, Limit, ToPrice(100), ToQty(0.5))
	eng.PlaceOrder("BTC-USDT", 2, Sell, Limit, ToPrice(101), ToQty(1.0))

	// 下一笔买单产生撮合
	trades, _ := eng.PlaceOrder("BTC-USDT", 10, Buy, Limit, ToPrice(100), ToQty(0.3))
	if len(trades) != 1 {
		t.Fatalf("expected 1 trade, got %d", len(trades))
	}

	// 记下当前订单簿状态
	oldBids := eng.books["BTC-USDT"].book.SortedBids()
	oldAsks := eng.books["BTC-USDT"].book.SortedAsks()

	eng.Stop()

	// 从 WAL 恢复
	recovered, err := RecoverEngine(walDir)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Stop()

	newBids := recovered.books["BTC-USDT"].book.SortedBids()
	newAsks := recovered.books["BTC-USDT"].book.SortedAsks()

	// 档位数应当相同
	if len(newBids) != len(oldBids) || len(newAsks) != len(oldAsks) {
		t.Errorf("level count mismatch: bids=%d/%d asks=%d/%d",
			len(newBids), len(oldBids), len(newAsks), len(oldAsks))
	}

	// 最优价应一致
	if recovered.books["BTC-USDT"].book.BestAsk() != 100.50 ||
		recovered.books["BTC-USDT"].book.BestBid() != 0 {
		// 卖单 0.5 被吃了 0.3，剩余 0.2 @ 100
		bestAsk := newAsks[0].Price.Float64()
		if bestAsk != 100.0 {
			t.Errorf("best ask: expected 100.0, got %.2f", bestAsk)
		}
	}
}

func TestWALNoDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nonexistent", "wal")

	eng, err := NewEngineWithWAL(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Stop()

	// 目录应该被自动创建
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		t.Error("WAL dir was not created")
	}
}
