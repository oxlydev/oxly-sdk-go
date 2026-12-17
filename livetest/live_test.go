//go:build live

// Package livetest sends real transactions on the public testnets.
//
//	EVM_PRIVATE_KEY, EVM_PRIVATE_KEY_2   two funded test wallets (BSC testnet + Arbitrum Sepolia)
//	SOLANA_KEYPAIR, SOLANA_KEYPAIR_2     paths of two funded keypair files (devnet)
//
// Run with: go test -tags live -v -p 1 ./livetest
package livetest

import (
	"context"
	"math/big"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	oxly "github.com/oxlydev/oxly-sdk-go"
	"github.com/oxlydev/oxly-sdk-go/evm"
	"github.com/oxlydev/oxly-sdk-go/solana"
)

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}
func code(t *testing.T, err error, want ...string) {
	t.Helper()
	for _, w := range want {
		if oxly.Code(err) == w {
			return
		}
	}
	t.Fatalf("error %v, want %v", err, want)
}
func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatal("timeout: " + what)
}
func env(t *testing.T, a, b string) (string, string) {
	x, y := os.Getenv(a), os.Getenv(b)
	if x == "" || y == "" {
		t.Skip("no test wallets")
	}
	return x, y
}

type listener struct {
	mu     sync.Mutex
	states map[string][]string
	trades []oxly.WSTrade
}

func listen(t *testing.T, ctx context.Context, c *oxly.Client, address, market string) *listener {
	l, s, open := &listener{states: map[string][]string{}}, c.Stream(), make(chan bool, 10)
	s.OnOpen = func() { open <- true }
	s.OnError = func(err error) { t.Error("stream:", err) }
	must[func()](t)(s.Orders(address, func(e oxly.WSUserEvent) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if e.Event == "orderUpdate" {
			l.states[e.ChainOrderID] = append(l.states[e.ChainOrderID], e.Status)
		}
	}))
	must[func()](t)(s.Trades(market, func(x oxly.WSTrade) { l.mu.Lock(); l.trades = append(l.trades, x); l.mu.Unlock() }))
	go func() { _ = s.Run(ctx) }()
	<-open
	time.Sleep(time.Second)
	return l
}
func (l *listener) check(t *testing.T, id string, price *big.Int) {
	t.Helper()
	get := func() []string { l.mu.Lock(); defer l.mu.Unlock(); return append([]string(nil), l.states[id]...) }
	until(t, "order events", func() bool { return len(get()) >= 3 })
	if got := get(); !reflect.DeepEqual(got, []string{"OPEN", "PARTIAL", "CANCELLED"}) {
		t.Error("events", got)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, x := range l.trades {
		if x.Price == price.String() {
			return
		}
	}
	t.Error("no trade event")
}

func TestReads(t *testing.T) {
	ctx := context.Background()
	for net, name := range map[string]string{"bsc-testnet": "BNB/USDT", "arb-sepolia": "ETH/USDT", "sol-devnet": "TEST/USDC"} {
		c := oxly.NewClient(must[oxly.Network](t)(oxly.NetworkByKey(net)))
		m := must[*oxly.Market](t)(c.Market(ctx, name))
		if !c.Healthy(ctx) || len(must[[]oxly.Currency](t)(c.Currencies(ctx))) < 2 || len(must[[]oxly.Ticker](t)(c.Tickers(ctx))) < 2 {
			t.Error(net)
		}
		if k := must[oxly.Ticker](t)(c.Ticker(ctx, name)); k.Symbol != m.Symbol || k.Last == "" {
			t.Errorf("%+v", k)
		}
		must[oxly.Depth](t)(c.Depth(ctx, name, 5))
		must[[]oxly.PublicTrade](t)(c.Trades(ctx, name, 3))
		for _, i := range []string{"1m", "1h", "1w"} {
			must[[]oxly.Candle](t)(c.Candles(ctx, name, i, time.Time{}, time.Time{}, 10))
		}
		if f := must[oxly.Fees](t)(c.Fees(ctx, "")); f.TakerFeeRate == "" {
			t.Errorf("%+v", f)
		}
		_, err := c.Depth(ctx, "NOPE/NOPE", 0)
		code(t, err, "not_found")
		sctx, stop := context.WithTimeout(ctx, 20*time.Second)
		st, got := c.Stream(), 0
		st.OnError = func(err error) { t.Error(err); stop() }
		must[func()](t)(st.Tickers(func(x []oxly.WSTicker) { got = len(x); stop() }))
		if _ = st.Run(sctx); got < 2 {
			t.Error("no tickers on the stream")
		}
		if len(must[[]oxly.NetworkInfo](t)(c.Platform.Networks(ctx))) < 3 {
			t.Error("networks")
		}
	}
}

func TestEVM(t *testing.T) {
	k1, k2 := env(t, "EVM_PRIVATE_KEY", "EVM_PRIVATE_KEY_2")
	for _, x := range [][4]string{{"bsc-testnet", "BTCB/USDT", "BNB/USDT", "0.002"}, {"arb-sepolia", "WBTC/USDT", "ETH/USDT", "0.0008"}} {
		t.Run(x[0], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			net := must[oxly.Network](t)(oxly.NetworkByKey(x[0]))
			c1, c2, token := oxly.NewClient(net), oxly.NewClient(net), x[1]
			seller, buyer := must[*evm.Trader](t)(evm.New(ctx, c1, k1, "")), must[*evm.Trader](t)(evm.New(ctx, c2, k2, ""))
			must[*oxly.Session](t)(seller.Login(ctx))
			must[*oxly.Session](t)(buyer.Login(ctx))
			if len(must[oxly.User](t)(c1.Platform.Me(ctx)).Wallets) == 0 {
				t.Error("me")
			}
			live, m := listen(t, ctx, c2, buyer.Address.Hex(), token), must[*oxly.Market](t)(c1.Market(ctx, token))
			_, err := seller.PlaceOrder(ctx, oxly.OrderRequest{Market: token, Side: oxly.Sell, Price: "63000.001", Amount: "0.0005"})
			code(t, err, "InvalidPricePrecision")
			_, err = seller.CancelOrder(ctx, "0x"+strings.Repeat("11", 32))
			code(t, err, "OrderNotFound")

			ask := must[*oxly.PlacedOrder](t)(seller.PlaceOrder(ctx, oxly.OrderRequest{Market: token, Side: oxly.Sell, Price: "63000", Amount: "0.0005"}))
			_, err = buyer.CancelOrder(ctx, ask.OrderID)
			code(t, err, "NotYourOrder")
			bid := must[*oxly.PlacedOrder](t)(buyer.PlaceOrder(ctx, oxly.OrderRequest{Market: token, Side: oxly.Buy,
				RawPrice: new(big.Int).Add(ask.Price, new(big.Int).Mul(m.PriceTick(), big.NewInt(100))), RawAmount: new(big.Int).Mul(ask.Amount, big.NewInt(2))}))
			if ask.Seq == nil || bid.Seq == nil || *bid.Seq <= *ask.Seq {
				t.Error("seq")
			}
			if o := must[*oxly.UserOrder](t)(c1.WaitForOrder(ctx, ask.OrderID, "", "FILLED")); o.ExecutedVolume != ask.Amount.String() {
				t.Errorf("%+v", o)
			}
			part := must[*oxly.UserOrder](t)(c2.WaitForOrder(ctx, bid.OrderID, "", "PARTIAL"))
			chain := must[*evm.OnChainOrder](t)(buyer.GetOrder(ctx, bid.OrderID))
			if part.AvgPrice != ask.Price.String() || chain.Status != "PARTIAL" || chain.Side != oxly.Buy || chain.FilledBase.Cmp(ask.Amount) != 0 || chain.Seq != *bid.Seq || chain.Trader != buyer.Address || chain.ExpiresAt != bid.ExpiresAt {
				t.Errorf("%+v %+v", part, chain)
			}
			if len(must[[]oxly.LockedAsset](t)(c2.LockedAssets(ctx, ""))) == 0 {
				t.Error("locked")
			}
			must[string](t)(buyer.CancelOrder(ctx, part.ChainOrderID))
			must[*oxly.UserOrder](t)(c2.WaitForOrder(ctx, bid.OrderID, "", "CANCELLED"))
			if tr := must[[]oxly.UserTrade](t)(c2.UserTrades(ctx, oxly.Query{Market: token, Limit: 5})); len(tr) == 0 || tr[0].OrderUUID != part.UUID {
				t.Errorf("%+v", tr)
			}
			if o := must[*evm.OnChainOrder](t)(buyer.GetOrder(ctx, "0x"+strings.Repeat("11", 32))); o != nil {
				t.Error("unknown order")
			}
			live.check(t, bid.OrderID, ask.Price)

			// native coin, and several goroutines on one wallet
			if must[*big.Int](t)(seller.Balance(ctx, evm.Native)).Sign() <= 0 {
				t.Error("balance")
			}
			var wg sync.WaitGroup
			ids := make([]string, 3)
			for i := range ids {
				wg.Add(1)
				go func() {
					defer wg.Done()
					p, err := seller.PlaceOrder(ctx, oxly.OrderRequest{Market: x[2], Side: oxly.Sell, Price: "90000", Amount: x[3]})
					if err != nil {
						t.Error(err)
						return
					}
					ids[i] = p.OrderID
				}()
			}
			wg.Wait()
			for _, id := range ids {
				if id != "" {
					must[string](t)(seller.CancelOrder(ctx, id))
				}
			}
		})
	}
}

func TestRelay(t *testing.T) {
	k, _ := env(t, "EVM_PRIVATE_KEY", "EVM_PRIVATE_KEY_2")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c := oxly.NewClient(oxly.BSCTestnet)
	tr := must[*evm.Trader](t)(evm.New(ctx, c, k, ""))
	if !must[bool](t)(tr.Relay.Available(ctx)) {
		t.Fatal("relay is off")
	}
	must[string](t)(tr.ApproveToken(ctx, common.HexToAddress(must[*oxly.NetworkInfo](t)(c.Info(ctx)).Contracts["oxly_token"]), tr.Contract, new(big.Int))) // force the escrow permit
	for _, r := range []oxly.OrderRequest{{Market: "BTCB/USDT", Side: oxly.Buy, Price: "1000", Amount: "0.001"}, {Market: "OXLY/USDT", Side: oxly.Sell, Price: "50", Amount: "100"}} {
		p := must[*oxly.PlacedOrder](t)(tr.Relay.PlaceOrder(ctx, r))
		status := func() string {
			o, err := tr.GetOrder(ctx, p.OrderID)
			if err != nil || o == nil {
				return ""
			}
			return o.Status
		}
		until(t, "open", func() bool { return status() == "OPEN" })
		must[string](t)(tr.Relay.CancelOrder(ctx, p.OrderID))
		until(t, "cancelled", func() bool { return status() == "CANCELLED" })
	}
	_, err := tr.Relay.PlaceOrder(ctx, oxly.OrderRequest{Market: "BNB/USDT", Side: oxly.Sell, Price: "90000", Amount: "0.002"})
	code(t, err, "native_escrow_not_relayable")
	arb := must[*evm.Trader](t)(evm.New(ctx, oxly.NewClient(oxly.ArbitrumSepolia), k, ""))
	_, err = arb.Relay.PlaceOrder(ctx, oxly.OrderRequest{Market: "WBTC/USDT", Side: oxly.Buy, Price: "1000", Amount: "0.001"})
	code(t, err, "relay_disabled")
}

func TestSolana(t *testing.T) {
	k1, k2 := env(t, "SOLANA_KEYPAIR", "SOLANA_KEYPAIR_2")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	const M = "TEST/USDC"
	open := func(path string) *solana.Trader {
		key, err := solana.LoadKeypair(path)
		if err != nil {
			t.Fatal(err)
		}
		tr := must[*solana.Trader](t)(solana.New(ctx, oxly.NewClient(oxly.SolanaDevnet), key, ""))
		must[*oxly.Session](t)(tr.Login(ctx))
		return tr
	}
	seller, buyer := open(k1), open(k2)
	live := listen(t, ctx, buyer.Client, buyer.Address.String(), M)
	m := must[*oxly.Market](t)(seller.Client.Market(ctx, M))
	if must[uint64](t)(seller.Balance(ctx, m.Base.Address)) == 0 {
		t.Error("balance")
	}
	ask := must[*oxly.PlacedOrder](t)(seller.PlaceOrder(ctx, oxly.OrderRequest{Market: M, Side: oxly.Sell, Price: "133", Amount: "0.01"}))
	if ask.Slot == nil {
		t.Error("slot")
	}
	bid := must[*oxly.PlacedOrder](t)(buyer.PlaceOrder(ctx, oxly.OrderRequest{Market: M, Side: oxly.Buy, Price: "133.5", Amount: "0.02"}))
	part := must[*oxly.UserOrder](t)(buyer.Client.WaitForOrder(ctx, bid.OrderID, "", "PARTIAL"))
	if part.AvgPrice != ask.Price.String() {
		t.Errorf("%+v", part)
	}
	must[*oxly.UserOrder](t)(seller.Client.WaitForOrder(ctx, ask.OrderID, "", "FILLED"))
	if s := must[*solana.TraderState](t)(buyer.TraderState(ctx, M)); s == nil || s.OrderCount == 0 {
		t.Errorf("%+v", s)
	}
	must[string](t)(buyer.CancelOrder(ctx, M, part.Side, part.ChainOrderID))
	must[*oxly.UserOrder](t)(buyer.Client.WaitForOrder(ctx, bid.OrderID, "", "CANCELLED"))
	until(t, "gone", func() bool {
		_, err := buyer.CancelOrder(ctx, M, oxly.Buy, bid.OrderID)
		return oxly.Code(err) == "OrderNotFound"
	})
	live.check(t, bid.OrderID, ask.Price)
	if _, err := seller.Settle(ctx, M); err != nil {
		t.Error(err)
	}
}
