package main

import (
	"fmt"
	"os"
	"time"

	matching "matching-engine/pkg/matching"
)

// ═══════════════════════════════════════════════════════════
// 撮合引擎 Demo（带 WAL 持久化 + 恢复演示）
// ═══════════════════════════════════════════════════════════

func main() {
	walDir := "/tmp/matching-engine-demo/wal"
	snapDir := "/tmp/matching-engine-demo/snap"
	os.RemoveAll("/tmp/matching-engine-demo")

	// ──── 第一轮：创建引擎、下单、模拟 crash ────
	fmt.Println("════════════ 第一轮：下单 + 关闭 ════════════")
	fmt.Println()

	eng, err := matching.NewEngineWithWAL(walDir)
	if err != nil {
		panic(err)
	}
	eng.AddPair("BTC-USDT")

	// 启动定时快照（每 3 秒）
	eng.StartAutoSnapshot(snapDir, 3*time.Second)

	// 下单
	eng.PlaceOrder("BTC-USDT", 1, matching.Sell, matching.Limit,
		matching.ToPrice(100), matching.ToQty(0.5))
	fmt.Println("  用户#1 限价卖 0.5 BTC @ 100 USDT")

	eng.PlaceOrder("BTC-USDT", 2, matching.Sell, matching.Limit,
		matching.ToPrice(101), matching.ToQty(1.0))
	fmt.Println("  用户#2 限价卖 1.0 BTC @ 101 USDT")

	eng.PlaceOrder("BTC-USDT", 3, matching.Sell, matching.Limit,
		matching.ToPrice(99), matching.ToQty(0.3))
	fmt.Println("  用户#3 限价卖 0.3 BTC @ 99 USDT")

	// 买单（产生成交）
	trades, _ := eng.PlaceOrder("BTC-USDT", 10, matching.Buy, matching.Limit,
		matching.ToPrice(100), matching.ToQty(1.0))
	fmt.Printf("  用户#10 限价买 1.0 @ 100 → %d 笔成交\n", len(trades))

	eng.PrintBook("BTC-USDT")

	fmt.Println()
	// 模拟 crash 前强制刷盘（真实 crash 时 OS 会刷 page cache，这里显式处理）
	// 不调 Stop() 而是手动 FlushWAL，模拟"数据已落盘但进程没优雅退出"
	fmt.Println("  强制刷盘 WAL（模拟 OS 在 crash 时 flush page cache）")
	eng.FlushWAL() // 确保数据落盘
	fmt.Println("  模拟 crash: goroutine 仍在运行，但进程退出")
	fmt.Println()

	// 不调 Stop()，模拟进程崩溃
	// eng.Stop()  // ← 注释掉，模拟 crash

	// ──── 第二轮：从 WAL 恢复 ────
	fmt.Println("════════════ 第二轮：从 WAL 恢复 ════════════")
	fmt.Println()

	recovered, err := matching.RecoverEngine(walDir)
	if err != nil {
		panic(err)
	}
	defer recovered.Stop()

	fmt.Println("  恢复后的订单簿：")
	recovered.PrintBook("BTC-USDT")

	fmt.Println()
	fmt.Println("═ 验证：恢复后继续下单 ──────")
	trades2, _ := recovered.PlaceOrder("BTC-USDT", 20, matching.Buy, matching.Market,
		0, matching.ToQty(1.0))
	fmt.Printf("  用户#20 市价买 1.0 BTC → %d 笔成交:\n", len(trades2))
	for _, t := range trades2 {
		fmt.Printf("    %s\n", t)
	}
	recovered.PrintBook("BTC-USDT")
}
