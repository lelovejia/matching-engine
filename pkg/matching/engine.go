package matching

import (
	"fmt"
	"sync"
	"time"
)

// ═══════════════════════════════════════════════════════════
// Engine — Actor 模型驱动的撮合引擎（集成 WAL 持久化）
// ═══════════════════════════════════════════════════════════
//
// Actor 模型设计见前文注释。新增 WAL 集成：
//   每个 Actor goroutine 在撮合前先写 WAL，保证"先落盘、再撮合"。
//   这样即使撮合过程中 crash，WAL 里已有该订单，恢复时可重放。

type Engine struct {
	mu     sync.RWMutex
	books  map[string]*orderBookActor
	trades []Trade
	wal    *WALWriter  // nil = 无持久化
}

type orderBookActor struct {
	pair   string
	book   *OrderBook
	wal    *WALWriter   // 引擎共享的 WAL
	orders chan *orderRequest
	stop   chan struct{}
}

type orderRequest struct {
	userID    int64
	side      Side
	orderType OrderType
	price     Price
	qty       Qty
	result    chan orderResult
}

type orderResult struct {
	trades []Trade
	err    error
}

var requestPool = sync.Pool{
	New: func() any { return &orderRequest{result: make(chan orderResult, 1)} },
}

// ═══════════════════════════════════════════════════════════
// 构造函数
// ═══════════════════════════════════════════════════════════

// NewEngine 创建无持久化的撮合引擎
func NewEngine() *Engine {
	return &Engine{books: make(map[string]*orderBookActor)}
}

// NewEngineWithWAL 创建带 WAL 持久化的撮合引擎
func NewEngineWithWAL(walDir string) (*Engine, error) {
	wal, err := NewWALWriter(walDir)
	if err != nil {
		return nil, fmt.Errorf("WAL init: %w", err)
	}

	return &Engine{
		books: make(map[string]*orderBookActor),
		wal:   wal,
	}, nil
}

// RecoverEngine 从 WAL 完全恢复引擎（重放所有订单）
func RecoverEngine(walDir string) (*Engine, error) {
	eng, err := NewEngineWithWAL(walDir)
	if err != nil {
		return nil, err
	}

	entries, err := RecoverFromWAL(walDir)
	if err != nil {
		return nil, fmt.Errorf("WAL recovery: %w", err)
	}

	start := time.Now()

	for _, e := range entries {
		// 动态添加交易对
		if _, exists := eng.books[e.Pair]; !exists {
			eng.AddPair(e.Pair)
		}
		eng.PlaceOrder(e.Pair, e.UserID, e.Side, e.OrderType, e.Price, e.Qty)
	}

	fmt.Printf("[WAL] Recovered %d orders in %v\n", len(entries), time.Since(start))
	return eng, nil
}

// ═══════════════════════════════════════════════════════════
// 交易对管理
// ═══════════════════════════════════════════════════════════

func (e *Engine) AddPair(pair string) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if _, exists := e.books[pair]; exists {
		return
	}

	actor := &orderBookActor{
		pair:   pair,
		book:   NewOrderBook(pair),
		wal:    e.wal,
		orders: make(chan *orderRequest, 1024),
		stop:   make(chan struct{}),
	}

	e.books[pair] = actor
	go actor.run(e)
}

// ═══════════════════════════════════════════════════════════
// 下单（阻塞式）
// ═══════════════════════════════════════════════════════════

func (e *Engine) PlaceOrder(pair string, userID int64, side Side, orderType OrderType, price Price, qty Qty) ([]Trade, error) {
	e.mu.RLock()
	actor, exists := e.books[pair]
	e.mu.RUnlock()

	if !exists {
		return nil, ErrPairNotFound
	}

	req := requestPool.Get().(*orderRequest)
	req.userID = userID
	req.side = side
	req.orderType = orderType
	req.price = price
	req.qty = qty

	actor.orders <- req
	result := <-req.result

	requestPool.Put(req)
	return result.trades, result.err
}

// ═══════════════════════════════════════════════════════════
// Actor 主循环（含 WAL 写入）
// ═══════════════════════════════════════════════════════════

func (a *orderBookActor) run(engine *Engine) {
	for {
		select {
		case req := <-a.orders:
			// ──── Step 1: 先写 WAL ────
			//   如果 WAL 写入失败 → 返回错误，不撮合（防止丢单）
			//   这样 crash 恢复时不丢数据
			if a.wal != nil && engine.wal != nil {
				entry := WALEntry{
					Type:      walTypePlaceOrder,
					Pair:      a.pair,
					UserID:    req.userID,
					Side:      req.side,
					OrderType: req.orderType,
					Price:     req.price,
					Qty:       req.qty,
				}
				if err := a.wal.Append(entry); err != nil {
					req.result <- orderResult{err: fmt.Errorf("WAL write: %w", err)}
					continue
				}
			}

			// ──── Step 2: 撮合 ────
			trades, err := a.book.PlaceOrder(req.userID, req.side, req.orderType, req.price, req.qty)
			if err == nil {
				engine.mu.Lock()
				engine.trades = append(engine.trades, trades...)
				engine.mu.Unlock()
			}
			req.result <- orderResult{trades: trades, err: err}

		case <-a.stop:
			return
		}
	}
}

// ═══════════════════════════════════════════════════════════
// 管理员操作
// ═══════════════════════════════════════════════════════════

// Stop 优雅关闭：先停 Actor，再刷盘 WAL
func (e *Engine) Stop() {
	e.mu.Lock()
	for _, actor := range e.books {
		close(actor.stop)
	}
	e.mu.Unlock()

	if e.wal != nil {
		e.wal.Close()
	}
}

func (e *Engine) Depth(pair string, n int) (bids, asks [][2]float64, err error) {
	e.mu.RLock()
	actor, exists := e.books[pair]
	e.mu.RUnlock()

	if !exists {
		return nil, nil, ErrPairNotFound
	}
	b, a := actor.book.Depth(n)
	return b, a, nil
}

func (e *Engine) PrintBook(pair string) {
	e.mu.RLock()
	actor, exists := e.books[pair]
	e.mu.RUnlock()

	if !exists {
		fmt.Printf("Pair %s not found\n", pair)
		return
	}

	book := actor.book
	fmt.Printf("══════════ %s Order Book ══════════\n", pair)
	fmt.Printf("Spread: %.2f\n\n", book.Spread())

	bids := book.SortedBids()
	asks := book.SortedAsks()
	n := max(len(bids), len(asks))

	getQty := func(pl *PriceLevel) float64 {
		var qty Qty
		for e := pl.Orders.Front(); e != nil; e = e.Next() {
			qty += e.Value.(*Order).Remaining()
		}
		return qty.Float64()
	}

	for i := 0; i < n; i++ {
		askStr := ""
		bidStr := ""
		if i < len(asks) {
			askStr = fmt.Sprintf("  %.2f  %.4f", asks[i].Price.Float64(), getQty(asks[i]))
		}
		if i < len(bids) {
			bidStr = fmt.Sprintf("%.4f  %.2f", getQty(bids[i]), bids[i].Price.Float64())
		}
		fmt.Printf("%-20s │ %20s\n", askStr, bidStr)
	}
	fmt.Println("─────────────────────────────────────")
	fmt.Println("     Asks (sell)     │     Bids (buy)")
}

func (e *Engine) Trades() []Trade {
	e.mu.RLock()
	defer e.mu.RUnlock()
	result := make([]Trade, len(e.trades))
	copy(result, e.trades)
	return result
}

// StartAutoSnapshot 启动定时快照（建议 10s 间隔）
func (e *Engine) StartAutoSnapshot(dir string, interval time.Duration) {
	e.StartSnapshotter(dir, interval, e.wal)
}

// FlushWAL 强制刷盘 WAL（测试/优雅关闭用）
func (e *Engine) FlushWAL() {
	if e.wal != nil {
		e.wal.Flush()
	}
}
