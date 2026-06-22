package matching

import (
	"fmt"
	"math"
	"testing"
)

const epsilon = 1e-9

func floatEqual(a, b float64) bool {
	return math.Abs(a-b) < epsilon
}

func resetOrderIDs() {
	orderIDCounter.Store(0)
}

func TestLimitBuyMatch(t *testing.T) {
	resetOrderIDs()
	ob := NewOrderBook("BTC-USDT")

	ob.PlaceOrder(1, Sell, Limit, ToPrice(100), ToQty(0.5)) // #1
	ob.PlaceOrder(2, Sell, Limit, ToPrice(101), ToQty(1.0)) // #2
	ob.PlaceOrder(3, Sell, Limit, ToPrice(99), ToQty(0.3))  // #3

	trades, err := ob.PlaceOrder(10, Buy, Limit, ToPrice(100), ToQty(1.0)) // #4
	if err != nil {
		t.Fatal(err)
	}

	if len(trades) != 2 {
		t.Fatalf("expected 2 trades, got %d", len(trades))
	}

	if !floatEqual(trades[0].Price.Float64(), 99.0) || !floatEqual(trades[0].Quantity.Float64(), 0.3) || trades[0].MakerID != 3 {
		t.Errorf("trade 0: expected 0.3@99 maker=3, got %.4f@%.2f maker=%d",
			trades[0].Quantity.Float64(), trades[0].Price.Float64(), trades[0].MakerID)
	}
	if !floatEqual(trades[1].Price.Float64(), 100.0) || !floatEqual(trades[1].Quantity.Float64(), 0.5) || trades[1].MakerID != 1 {
		t.Errorf("trade 1: expected 0.5@100 maker=1, got %.4f@%.2f maker=%d",
			trades[1].Quantity.Float64(), trades[1].Price.Float64(), trades[1].MakerID)
	}

	bids := ob.SortedBids()
	if len(bids) != 1 {
		t.Fatalf("expected 1 bid level, got %d", len(bids))
	}
	var bidQty Qty
	for e := bids[0].Orders.Front(); e != nil; e = e.Next() {
		bidQty += e.Value.(*Order).Remaining()
	}
	if !floatEqual(bids[0].Price.Float64(), 100.0) || !floatEqual(bidQty.Float64(), 0.2) {
		t.Errorf("remaining bid: expected 0.2@100, got %v@%v", bidQty.Float64(), bids[0].Price.Float64())
	}

	asks := ob.SortedAsks()
	if len(asks) != 1 {
		t.Fatalf("expected 1 ask level, got %d", len(asks))
	}
	var askQty Qty
	for e := asks[0].Orders.Front(); e != nil; e = e.Next() {
		askQty += e.Value.(*Order).Remaining()
	}
	if !floatEqual(asks[0].Price.Float64(), 101.0) || !floatEqual(askQty.Float64(), 1.0) {
		t.Errorf("remaining ask: expected 1.0@101, got %v@%v", askQty.Float64(), asks[0].Price.Float64())
	}
}

func TestMarketBuy(t *testing.T) {
	resetOrderIDs()
	ob := NewOrderBook("BTC-USDT")

	ob.PlaceOrder(1, Sell, Limit, ToPrice(100), ToQty(1.0))
	ob.PlaceOrder(2, Sell, Limit, ToPrice(102), ToQty(2.0))

	trades, err := ob.PlaceOrder(10, Buy, Market, 0, ToQty(2.5))
	if err != nil {
		t.Fatal(err)
	}

	if len(trades) != 2 {
		t.Fatalf("expected 2 trades, got %d", len(trades))
	}

	if len(ob.SortedBids()) > 0 {
		t.Errorf("market order should not be added to book")
	}

	asks := ob.SortedAsks()
	if len(asks) != 1 {
		t.Fatalf("expected 1 ask level, got %d", len(asks))
	}
	var askQty Qty
	for e := asks[0].Orders.Front(); e != nil; e = e.Next() {
		askQty += e.Value.(*Order).Remaining()
	}
	if !floatEqual(askQty.Float64(), 0.5) {
		t.Errorf("expected 0.5 remaining, got %f", askQty.Float64())
	}
}

func TestLimitSellMatch(t *testing.T) {
	resetOrderIDs()
	ob := NewOrderBook("BTC-USDT")

	ob.PlaceOrder(1, Buy, Limit, ToPrice(100), ToQty(1.0))
	ob.PlaceOrder(2, Buy, Limit, ToPrice(101), ToQty(2.0))

	trades, err := ob.PlaceOrder(10, Sell, Limit, ToPrice(100), ToQty(5.0))
	if err != nil {
		t.Fatal(err)
	}

	if len(trades) != 2 {
		t.Fatalf("expected 2 trades, got %d", len(trades))
	}

	if !floatEqual(trades[0].Price.Float64(), 101.0) || !floatEqual(trades[0].Quantity.Float64(), 2.0) || trades[0].MakerID != 2 {
		t.Errorf("trade 0: expected 2.0@101 maker=2, got %f@%f maker=%d",
			trades[0].Quantity.Float64(), trades[0].Price.Float64(), trades[0].MakerID)
	}
	if !floatEqual(trades[1].Price.Float64(), 100.0) || !floatEqual(trades[1].Quantity.Float64(), 1.0) || trades[1].MakerID != 1 {
		t.Errorf("trade 1: expected 1.0@100 maker=1, got %f@%f maker=%d",
			trades[1].Quantity.Float64(), trades[1].Price.Float64(), trades[1].MakerID)
	}

	asks := ob.SortedAsks()
	if len(asks) != 1 || !floatEqual(asks[0].Price.Float64(), 100.0) {
		t.Errorf("expected 1 ask level @100, got %+v", asks)
	}
	if len(ob.SortedBids()) != 0 {
		t.Errorf("bids should be empty")
	}
}

func TestPriceTimePriority(t *testing.T) {
	resetOrderIDs()
	ob := NewOrderBook("BTC-USDT")

	ob.PlaceOrder(1, Sell, Limit, ToPrice(100), ToQty(0.5))
	ob.PlaceOrder(2, Sell, Limit, ToPrice(100), ToQty(0.5))

	asks := ob.SortedAsks()
	if asks[0].Orders.Len() != 2 {
		t.Fatalf("expected 2 orders at price level, got %d", asks[0].Orders.Len())
	}
	first := asks[0].Orders.Front().Value.(*Order)
	second := asks[0].Orders.Back().Value.(*Order)
	if first.ID != 1 || second.ID != 2 {
		t.Errorf("FIFO broken: front=#%d back=#%d, expected #1 and #2", first.ID, second.ID)
	}

	trades, _ := ob.PlaceOrder(10, Buy, Limit, ToPrice(100), ToQty(0.6))

	if trades[0].MakerID != 1 || !floatEqual(trades[0].Quantity.Float64(), 0.5) {
		t.Errorf("trade 0: expected maker=1 qty=0.5, got maker=%d qty=%f",
			trades[0].MakerID, trades[0].Quantity.Float64())
	}
	if trades[1].MakerID != 2 || !floatEqual(trades[1].Quantity.Float64(), 0.1) {
		t.Errorf("trade 1: expected maker=2 qty=0.1, got maker=%d qty=%f",
			trades[1].MakerID, trades[1].Quantity.Float64())
	}

	remaining := asks[0].Orders.Front().Value.(*Order)
	if remaining.ID != 2 || !floatEqual(remaining.Remaining().Float64(), 0.4) {
		t.Errorf("expected order #2 remaining 0.4, got id=%d qty=%f",
			remaining.ID, remaining.Remaining().Float64())
	}
}

func TestNoMatch(t *testing.T) {
	resetOrderIDs()
	ob := NewOrderBook("BTC-USDT")

	ob.PlaceOrder(1, Sell, Limit, ToPrice(100), ToQty(1.0))

	trades, err := ob.PlaceOrder(10, Buy, Limit, ToPrice(99), ToQty(1.0))
	if err != nil {
		t.Fatal(err)
	}

	if len(trades) != 0 {
		t.Errorf("expected 0 trades, got %d", len(trades))
	}

	bids := ob.SortedBids()
	if len(bids) != 1 || !floatEqual(bids[0].Price.Float64(), 99.0) {
		t.Errorf("expected 1 bid @99, got %+v", bids)
	}
}

func TestMultipleOrdersSamePrice(t *testing.T) {
	resetOrderIDs()
	ob := NewOrderBook("BTC-USDT")

	for i := 1; i <= 5; i++ {
		ob.PlaceOrder(int64(i), Buy, Limit, ToPrice(100), ToQty(0.2))
	}

	bids := ob.SortedBids()
	if len(bids) != 1 {
		t.Fatalf("expected 1 price level, got %d", len(bids))
	}
	if bids[0].Orders.Len() != 5 {
		t.Fatalf("expected 5 orders, got %d", bids[0].Orders.Len())
	}

	i := 1
	for e := bids[0].Orders.Front(); e != nil; e = e.Next() {
		o := e.Value.(*Order)
		if o.ID != int64(i) {
			t.Errorf("FIFO broken at position %d: expected #%d, got #%d", i, i, o.ID)
		}
		i++
	}
}

func TestFixedPointPrecision(t *testing.T) {
	// 验证定点数精度：0.1 + 0.2 == 0.3 精确
	a := ToQty(0.1)
	b := ToQty(0.2)
	sum := a + b
	expected := ToQty(0.3)

	if sum != expected {
		t.Errorf("fixed-point precision FAIL: 0.1+0.2 != 0.3 (got %d, expected %d)", sum, expected)
	}
}

func TestEngineConcurrent(t *testing.T) {
	eng := NewEngine()
	eng.AddPair("BTC-USDT")

	eng.PlaceOrder("BTC-USDT", 1, Sell, Limit, ToPrice(100), ToQty(1.0))
	eng.PlaceOrder("BTC-USDT", 1, Sell, Limit, ToPrice(101), ToQty(1.0))

	done := make(chan bool, 5)
	for i := 0; i < 5; i++ {
		go func(uid int64) {
			_, err := eng.PlaceOrder("BTC-USDT", uid, Buy, Market, 0, ToQty(0.3))
			if err != nil {
				t.Logf("order error: %v", err)
			}
			done <- true
		}(int64(i + 10))
	}

	for i := 0; i < 5; i++ {
		<-done
	}

	trades := eng.Trades()
	fmt.Printf("Total trades: %d\n", len(trades))
	eng.PrintBook("BTC-USDT")

	eng.Stop()
}
