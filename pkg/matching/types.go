package matching

import (
	"math"
	"sync"
)

// ═══════════════════════════════════════════════════════════
// 定点数：为什么不用 float64？
// ═══════════════════════════════════════════════════════════
//
// 1. 精度：float64 无法精确表示 0.1、0.3 等十进制小数。
//    0.1 + 0.2 = 0.30000000000000004，撮合中会导致匹配判定出错。
//    定点数用 int64 存储 ×1e8 后的值，所有运算是精确的整数运算。
//
// 2. 性能：int64 加减 = 1 CPU 指令。float64 加减 = 3-5 条指令。
//    撮合引擎每秒百万笔订单时，这个差距会被放大到 30%+ 的吞吐差距。
//
// 3. 排序：int64 可以直接用 < > 比较，无 NaN、+0/-0 等边界问题。
//    B-Tree 内部的比较函数直接 return a < b 即可。
//
// 量程分析（int64 max = 9.22e18）：
//   Price × 1e8 → 最大 ≈ 920 亿
//   Qty   × 1e8 → 最大 ≈ 920 亿
//   实际场景：BTC 最高也就六位数价格，完全在安全范围内。

const (
	PriceScale = 1_0000_0000 // 价格精度：8 位小数（类似 1 BTC = 100,000,000 satoshi）
	QtyScale   = 1_0000_0000 // 数量精度：8 位小数
)

// Price 定点价格。内部值 = 实际价格 × 1e8。
// 例：100.50 USDT → Price(10_050_000_000)
type Price int64

// Qty 定点数量。内部值 = 实际数量 × 1e8。
// 例：0.5 BTC → Qty(50_000_000)
type Qty int64

// ToPrice float64 → 定点价格。用 math.Round 而非截断，避免 100.0 → 99,999,999。
func ToPrice(f float64) Price {
	return Price(math.Round(f * PriceScale))
}

// ToQty float64 → 定点数量。
func ToQty(f float64) Qty {
	return Qty(math.Round(f * QtyScale))
}

// Float64 还原为 float64。仅供展示（日志、行情推送），不做计算。
func (p Price) Float64() float64 { return float64(p) / PriceScale }
func (q Qty) Float64() float64   { return float64(q) / QtyScale }

// ═══════════════════════════════════════════════════════════
// sync.Pool：消灭热路径 GC
// ═══════════════════════════════════════════════════════════
//
// 撮合引擎每秒创建销毁数十万个 Order / Trade 临时对象。
// GC 在分配压力大时会触发 STW（Stop The World），造成毫秒级暂停。
// 交易所不允许这种暂停 —— 一笔订单在暂停期间可能错过价格。
//
// sync.Pool 的机制：
//   1. 每个 P（逻辑 CPU）持有本地缓存列表。
//   2. Get：先从本地取 → 再从其他 P 偷 → 最后 New。
//   3. Put：放回本地（如果本地满了就丢给 GC）。
//   4. 每两次 GC 之间会清空 Pool（防止内存泄漏）。
//
// 适用条件（满足才有效）：
//   - 对象创建频繁（✓ 每笔订单都新建）
//   - 对象生命周期短（✓ 市价单几微秒就成交并释放）
//   - 对象大小适中（✓ Order ≈ 100 bytes，不大）

var orderPool = sync.Pool{New: func() any { return &Order{} }}
var tradePool = sync.Pool{New: func() any { return &Trade{} }}

func AcquireOrder() *Order { return orderPool.Get().(*Order) }
func AcquireTrade() *Trade { return tradePool.Get().(*Trade) }

// ReleaseOrder 归还前必须清零。sync.Pool 拿出来的对象可能残留上次的字段值。
func ReleaseOrder(o *Order) { *o = Order{}; orderPool.Put(o) }
func ReleaseTrade(t *Trade) { *t = Trade{}; tradePool.Put(t) }
