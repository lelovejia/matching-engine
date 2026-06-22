package matching

import (
	"fmt"
	"sync/atomic"
	"time"
)

// ═══════════════════════════════════════════════════════════
// 枚举类型
// ═══════════════════════════════════════════════════════════

type Side uint8

const (
	Buy  Side = 0
	Sell Side = 1
)

func (s Side) String() string {
	if s == Buy {
		return "BUY"
	}
	return "SELL"
}

type OrderType uint8

const (
	Limit  OrderType = 0 // 限价单：指定价格，吃不完挂单
	Market OrderType = 1 // 市价单：立即全部成交，吃不完就部分成交
)

func (ot OrderType) String() string {
	if ot == Limit {
		return "LIMIT"
	}
	return "MARKET"
}

type OrderStatus uint8

const (
	Open    OrderStatus = 0 // 挂单中，尚未成交
	Partial OrderStatus = 1 // 部分成交，剩余挂在簿上
	Filled  OrderStatus = 2 // 已全部成交
)

// ═══════════════════════════════════════════════════════════
// Order — 订单（定点数 + sync.Pool 管理）
// ═══════════════════════════════════════════════════════════
//
// 生命周期：
//   限价单：AcquireOrder → 撮合 → 未完全成交 → 挂入 B-Tree 档位 → 后续被吃 → 不归还（由 GC 回收）
//   市价单：AcquireOrder → 撮合 → 完全成交 → ReleaseOrder → 回池
//
// 定价规则：
//   Maker 是挂单方（原来就在簿上的），Taker 是吃单方（新来的）。
//   成交量 = min(taker.剩余, maker.剩余)
//   成交价 = maker.Price（Taker 不指定价格，按 Maker 最优价成交）
//   例：买单 100（Taker），簿上卖单 99（Maker，最低价）→ 成交价 99。

type Order struct {
	ID        int64     // 全局唯一递增 ID（原子计数器）
	UserID    int64     // 下单用户
	Pair      string    // 交易对，如 "BTC-USDT"
	Side      Side      // Buy / Sell
	Type      OrderType // Limit / Market
	Price     Price     // 限价单价格；市价单为 0
	Quantity  Qty       // 原始下单数量
	FilledQty Qty       // 已成交累计数量
	Status    OrderStatus
	CreatedAt time.Time
}

func (o *Order) Remaining() Qty { return o.Quantity - o.FilledQty }
func (o *Order) IsFilled() bool { return o.FilledQty >= o.Quantity }

func (o *Order) String() string {
	return fmt.Sprintf("#%d %s %s %s %.4f@%.2f filled=%.4f",
		o.ID, o.Pair, o.Side, o.Type,
		o.Quantity.Float64(), o.Price.Float64(), o.FilledQty.Float64())
}

// ═══════════════════════════════════════════════════════════
// Trade — 成交记录（sync.Pool 管理）
// ═══════════════════════════════════════════════════════════
//
// 每笔撮合产生一个 Trade。注意：一个 Taker 可能吃多个 Maker，
// 会产生多笔 Trade（每笔对应一个被吃的 Maker 订单）。

type Trade struct {
	ID        int64
	Pair      string
	TakerID   int64 // 吃单方订单 ID
	MakerID   int64 // 挂单方订单 ID（成交价来自它的 Price）
	Price     Price // 成交价 = maker.Price
	Quantity  Qty   // 本次成交量
	Side      Side  // Taker 的方向（Buy / Sell）
	CreatedAt time.Time
}

func (t Trade) String() string {
	return fmt.Sprintf("Trade#%d %s taker=#%d maker=#%d %s %.4f@%.2f",
		t.ID, t.Pair, t.TakerID, t.MakerID, t.Side,
		t.Quantity.Float64(), t.Price.Float64())
}

// ═══════════════════════════════════════════════════════════
// 全局原子计数器
// ═══════════════════════════════════════════════════════════
//
// 用 atomic.Int64 而非 sync.Mutex，因为 ID 生成是纯自增操作，
// 无竞争区间的场景下 CAS 更轻量（~5ns vs mutex ~25ns）。
// 即使未来拆成多个 shard 并行匹配，各 shard 共享同一个原子计数器也是安全的。

var orderIDCounter atomic.Int64

func nextOrderID() int64 {
	return orderIDCounter.Add(1)
}

// 辅助函数
func minQty(a, b Qty) Qty {
	if a < b {
		return a
	}
	return b
}
