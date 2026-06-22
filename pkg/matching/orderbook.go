package matching

import (
	"container/list"
	"time"

	"github.com/google/btree"
)

// ═══════════════════════════════════════════════════════════
// PriceLevel — B-Tree 节点 = 一个价格档位
// ═══════════════════════════════════════════════════════════
//
// 两级结构：
//   B-Tree（价格索引）       链表（同价单 FIFO 队列）
//   ┌──────┐               ┌──────┐   ┌──────┐   ┌──────┐
//   │ 101  │ ──────→       │ #101 │→  │ #103 │→  │ #107 │
//   ├──────┤               └──────┘   └──────┘   └──────┘
//   │ 100  │ ──────→       ┌──────┐   ┌──────┐
//   ├──────┤               │ #100 │→  │ #105 │
//   │  99  │               └──────┘   └──────┘
//   └──────┘
//
// 为什么要两级？
//   99% 的新单都落在已有价格上（只需 O(1) 追加链表尾部）。
//   只有新价格档位才需要 O(log n) 插入 B-Tree。
//   链表保证同价 FIFO —— 先挂的单排在前面，撮合时先吃到。
//
// B-Tree degree=2：
//   每个节点存 2-4 个子节点。交易所单交易对的价格档位极少超过 1000 个，
//   所以树深度最大 4-5 层（4^5 = 1024），查询代价极小。

type PriceLevel struct {
	Price  Price      // 档位价格
	Orders *list.List // 该价格下的所有订单，list element = *Order
}

// B-Tree 排序函数
func priceLevelLess(a, b *PriceLevel) bool    { return a.Price < b.Price }
func priceLevelGreater(a, b *PriceLevel) bool { return a.Price > b.Price }

// ═══════════════════════════════════════════════════════════
// OrderBook — 单交易对订单簿
// ═══════════════════════════════════════════════════════════
//
// 并发安全：OrderBook 自身不加锁。由 Engine 中该交易对的专属 goroutine
// 通过 channel 串行化所有操作。这样避免了整个热路径上的锁开销。
//
// Bids 降序（高价 → 低价）：best bid = tree.Min（B-Tree 视角的最小值）
// Asks 升序（低价 → 高价）：best ask = tree.Min

type OrderBook struct {
	Pair string
	Bids *btree.BTreeG[*PriceLevel] // priceLevelGreater：101 → 100 → 99
	Asks *btree.BTreeG[*PriceLevel] // priceLevelLess：99 → 100 → 101
}

func NewOrderBook(pair string) *OrderBook {
	return &OrderBook{
		Pair: pair,
		Bids: btree.NewG(2, priceLevelGreater),
		Asks: btree.NewG(2, priceLevelLess),
	}
}

// ═══════════════════════════════════════════════════════════
// PlaceOrder — 外部下单入口
// ═══════════════════════════════════════════════════════════
//
// 返回 []Trade：每次调用的成交列表。
// 不传指针（[]*Trade）：Trade 从 Pool 取出后做值拷贝进 slice，
// 用完即刻 ReleaseTrade 归还。这样 Engine 存的是值拷贝，无需管理生命周期。

func (ob *OrderBook) PlaceOrder(userID int64, side Side, orderType OrderType, price Price, qty Qty) ([]Trade, error) {
	if qty <= 0 {
		return nil, ErrInvalidQuantity
	}
	if orderType == Limit && price <= 0 {
		return nil, ErrInvalidPrice
	}

	// 从 Pool 获取 Order，后续根据是否成交决定归还还是挂簿
	order := AcquireOrder()
	order.ID = nextOrderID()
	order.UserID = userID
	order.Pair = ob.Pair
	order.Side = side
	order.Type = orderType
	order.Price = price
	order.Quantity = qty
	order.CreatedAt = time.Now()

	switch side {
	case Buy:
		return ob.matchBuy(order), nil
	case Sell:
		return ob.matchSell(order), nil
	}
	return nil, nil
}

// ═══════════════════════════════════════════════════════════
// matchBuy — 买单撮合
// ═══════════════════════════════════════════════════════════
//
// 算法：
//   1. 从最低价 Ask 开始遍历（B-Tree Ascend）
//   2. 限价单：买价 < 卖价 → 停止（后面的更贵，不会匹配）
//      市价单：无视价格，一直匹配直到买完或卖盘清空
//   3. 每笔成交按 Maker 的报价（保障挂单方利益）
//   4. 订单完全成交 → 从链表删除
//   5. 整个价位的链表清空 → 从 B-Tree 删除该价位
//   6. 限价单未完全成交 → 剩余量挂入 Bids 簿
//      市价单未完全成交 → 丢弃（市价单不挂簿）

func (ob *OrderBook) matchBuy(order *Order) []Trade {
	trades := make([]Trade, 0)
	var emptyLevels []*PriceLevel // 本轮撮合后变空的价位，待删除

	// B-Tree Ascend：按 Asks 的升序遍历（99 → 100 → 101...）
	ob.Asks.Ascend(func(pl *PriceLevel) bool {

		// 提前退出条件：taker 已完全成交
		if order.Remaining() <= 0 {
			return false
		}

		// 限价单价格不匹配：买价 < 当前卖价，后续卖价只会更高
		// 例：买 100，当前 Ask 101 → 吃不到，且后面的 Ask 都 ≥ 101
		if order.Type == Limit && order.Price < pl.Price {
			return false
		}

		// 逐个吃掉该价位链表中的 Maker 订单（FIFO 顺序）
		for pl.Orders.Len() > 0 && order.Remaining() > 0 {
			front := pl.Orders.Front()
			maker := front.Value.(*Order)

			// 本次成交量 = min(Taker 剩余, Maker 剩余)
			matchQty := minQty(order.Remaining(), maker.Remaining())

			// 从 Pool 获取 Trade，值拷贝进 slice 后立即归还
			t := AcquireTrade()
			t.ID = int64(len(trades) + 1)
			t.Pair = ob.Pair
			t.TakerID = order.ID
			t.MakerID = maker.ID
			t.Price = maker.Price // 成交价 = Maker 报价
			t.Quantity = matchQty
			t.Side = Buy
			t.CreatedAt = time.Now()
			trades = append(trades, *t) // 值拷贝
			ReleaseTrade(t)             // Trade 已入 slice，归还 Pool

			order.FilledQty += matchQty
			maker.FilledQty += matchQty

			// Maker 完全成交 → 从链表移除
			if maker.IsFilled() {
				pl.Orders.Remove(front)
			}
			// 注意：Maker 部分成交时，留在链表头部，FilledQty 已更新
			// 下次其他人来吃这个价位时，会取到同一个 Maker 的剩余量
		}

		// 该价位所有 Maker 都被吃完了 → 标记删除
		if pl.Orders.Len() == 0 {
			emptyLevels = append(emptyLevels, pl)
		}

		return true // 继续下一个价位
	})

	// 清理空价位（不能在 Ascend 回调中 Delete，会导致迭代器失效）
	for _, pl := range emptyLevels {
		ob.Asks.Delete(pl)
	}

	order.Status = ob.resolveStatus(order)

	// 限价单未完全成交 → 剩余量挂入 Bids 簿
	if order.Type == Limit && !order.IsFilled() {
		ob.addToBook(order)
	} else {
		// 市价单 或 限价单已全部成交 → 归还 Pool
		ReleaseOrder(order)
	}

	return trades
}

// ═══════════════════════════════════════════════════════════
// matchSell — 卖单撮合
// ═══════════════════════════════════════════════════════════
//
// 对称逻辑：从最高价 Bid 开始遍历，卖价 > 买价时停止。
// 成交价同样取 Maker 报价（卖单按买单的最高价成交）。

func (ob *OrderBook) matchSell(order *Order) []Trade {
	trades := make([]Trade, 0)
	var emptyLevels []*PriceLevel

	// B-Tree Ascend：按 Bids 的降序遍历（101 → 100 → 99...）
	ob.Bids.Ascend(func(pl *PriceLevel) bool {
		if order.Remaining() <= 0 {
			return false
		}
		// 限价单：卖价 > 买价 → 停止，后面的 Bid 只会更低
		if order.Type == Limit && order.Price > pl.Price {
			return false
		}

		for pl.Orders.Len() > 0 && order.Remaining() > 0 {
			front := pl.Orders.Front()
			maker := front.Value.(*Order)

			matchQty := minQty(order.Remaining(), maker.Remaining())

			t := AcquireTrade()
			t.ID = int64(len(trades) + 1)
			t.Pair = ob.Pair
			t.TakerID = order.ID
			t.MakerID = maker.ID
			t.Price = maker.Price
			t.Quantity = matchQty
			t.Side = Sell
			t.CreatedAt = time.Now()
			trades = append(trades, *t)
			ReleaseTrade(t)

			order.FilledQty += matchQty
			maker.FilledQty += matchQty

			if maker.IsFilled() {
				pl.Orders.Remove(front)
			}
		}

		if pl.Orders.Len() == 0 {
			emptyLevels = append(emptyLevels, pl)
		}

		return true
	})

	for _, pl := range emptyLevels {
		ob.Bids.Delete(pl)
	}

	order.Status = ob.resolveStatus(order)

	if order.Type == Limit && !order.IsFilled() {
		ob.addToBook(order)
	} else {
		ReleaseOrder(order)
	}

	return trades
}

// ═══════════════════════════════════════════════════════════
// addToBook / upsertPriceLevel — 限价单挂入订单簿
// ═══════════════════════════════════════════════════════════
//
// 算法：
//   1. 查 B-Tree：Get(probe) 找该价格是否已有档位 → O(log n)
//   2. 有 → PushBack 到链表尾部（保证同价 FIFO）→ O(1)
//   3. 没有 → 创建 PriceLevel{Orders: list.New()}，ReplaceOrInsert → O(log n)
//
// 复杂度说明：
//   大部分订单落在一个已有价格上（人群聚集效应），所以绝大多数走 O(1) 路径。
//   只有新价位挂单才走 O(log n)，而新价位的产生频次远低于同价加单。

func (ob *OrderBook) addToBook(order *Order) {
	switch order.Side {
	case Buy:
		ob.upsertPriceLevel(ob.Bids, order.Price, order)
	case Sell:
		ob.upsertPriceLevel(ob.Asks, order.Price, order)
	}
}

func (ob *OrderBook) upsertPriceLevel(
	tree *btree.BTreeG[*PriceLevel],
	price Price,
	order *Order,
) {
	probe := &PriceLevel{Price: price}
	if pl, exists := tree.Get(probe); exists {
		// 档位已存在 → O(1) 追加到队列尾部
		pl.Orders.PushBack(order)
	} else {
		// 新档位 → O(log n) 插入 B-Tree
		pl := &PriceLevel{
			Price:  price,
			Orders: list.New(),
		}
		pl.Orders.PushBack(order)
		tree.ReplaceOrInsert(pl)
	}
}

// ═══════════════════════════════════════════════════════════
// 查询辅助方法
// ═══════════════════════════════════════════════════════════

func (ob *OrderBook) resolveStatus(order *Order) OrderStatus {
	if order.IsFilled() {
		return Filled
	}
	if order.FilledQty > 0 {
		return Partial
	}
	return Open
}

// Depth 前 N 档深度（价格 + 该价位聚合量），用于行情展示
func (ob *OrderBook) Depth(n int) (bids, asks [][2]float64) {
	bids = make([][2]float64, 0, n)
	count := 0
	ob.Bids.Ascend(func(pl *PriceLevel) bool {
		if count >= n {
			return false
		}
		var totalQty Qty
		for e := pl.Orders.Front(); e != nil; e = e.Next() {
			totalQty += e.Value.(*Order).Remaining()
		}
		bids = append(bids, [2]float64{pl.Price.Float64(), totalQty.Float64()})
		count++
		return true
	})

	asks = make([][2]float64, 0, n)
	count = 0
	ob.Asks.Ascend(func(pl *PriceLevel) bool {
		if count >= n {
			return false
		}
		var totalQty Qty
		for e := pl.Orders.Front(); e != nil; e = e.Next() {
			totalQty += e.Value.(*Order).Remaining()
		}
		asks = append(asks, [2]float64{pl.Price.Float64(), totalQty.Float64()})
		count++
		return true
	})

	return
}

// 最优价差
func (ob *OrderBook) BestBid() float64 {
	if min, ok := ob.Bids.Min(); ok {
		return min.Price.Float64()
	}
	return 0
}

func (ob *OrderBook) BestAsk() float64 {
	if min, ok := ob.Asks.Min(); ok {
		return min.Price.Float64()
	}
	return 0
}

func (ob *OrderBook) Spread() float64 {
	bestBid, bestAsk := ob.BestBid(), ob.BestAsk()
	if bestBid == 0 || bestAsk == 0 {
		return 0
	}
	return bestAsk - bestBid
}

// SortedBids / SortedAsks 供 PrintBook 使用，返回有序的价位列表
func (ob *OrderBook) SortedBids() []*PriceLevel {
	var levels []*PriceLevel
	ob.Bids.Ascend(func(pl *PriceLevel) bool {
		levels = append(levels, pl)
		return true
	})
	return levels
}

func (ob *OrderBook) SortedAsks() []*PriceLevel {
	var levels []*PriceLevel
	ob.Asks.Ascend(func(pl *PriceLevel) bool {
		levels = append(levels, pl)
		return true
	})
	return levels
}
