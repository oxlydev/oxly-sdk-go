package oxly

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func want(t *testing.T, err error, code string) {
	t.Helper()
	if Code(err) != code {
		t.Fatalf("got error %v, want code %s", err, code)
	}
}
func ok[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}
func n(s string) *big.Int { v, _ := new(big.Int).SetString(s, 10); return v }

func testMarket() *Market {
	return &Market{ID: "ethusdt", Symbol: "ETH_USDT", State: "active", MinAmount: "100000000000000", MinQuoteAmount: "500000", PricePrecision: 2, AmountPrecision: 4,
		Base: MarketToken{Symbol: "ETH", Decimals: 18}, Quote: MarketToken{Symbol: "USDT", Decimals: 6}}
}

func TestUnits(t *testing.T) {
	for _, c := range []struct {
		in   string
		dec  int
		want string
	}{{"1.5", 6, "1500000"}, {"1.50", 1, "15"}, {"7", 0, "7"}, {"0.000000000000000001", 18, "1"}} {
		if got := ok[*big.Int](t)(ParseUnits(c.in, c.dec)); got.String() != c.want {
			t.Errorf("%s: %s", c.in, got)
		}
	}
	for _, bad := range []string{"1.2345678", "1e5", "-1", "+1", "", ".5", "1.", "1,000", "0x10", "1_0", "١", "1 2", "1\n2"} {
		_, err := ParseUnits(bad, 6)
		want(t, err, "invalid_argument")
	}
	for in, w := range map[string]string{"1500000": "1.5", "0": "0", "1": "0.000001", "-1500000": "-1.5", "12000000": "12"} {
		if got := FormatUnits(n(in), 6); got != w {
			t.Errorf("format %s: %s", in, got)
		}
	}
	for i := int64(0); i < 2000; i++ {
		raw := new(big.Int).Exp(big.NewInt(i*7919), big.NewInt(5), nil)
		for _, d := range []int{0, 1, 6, 9, 18} {
			if got := ok[*big.Int](t)(ParseUnits(FormatUnits(raw, d), d)); got.Cmp(raw) != 0 {
				t.Fatalf("%s at %d became %s", raw, d, got)
			}
		}
	}
	if one := big.NewInt(1); BidEscrow(one, one, 18).Int64() != 1 || AskValue(one, one, 18).Int64() != 0 {
		t.Error("a bid rounds up, an ask rounds down")
	}
}

func TestMarket(t *testing.T) {
	for _, s := range []string{"BNB/USDT", "BNB_USDT", "bnb-usdt", "bnbusdt"} {
		if MarketID(s) != "bnbusdt" || PairName(s) != "BNBUSDT" {
			t.Error(s)
		}
	}
	m := testMarket()
	check := func(price, amount string, side Side, m *Market) error {
		_, err := OrderRequest{Side: side, Price: price, Amount: amount}.Resolve(m, 128)
		return err
	}
	if err := check("2500.25", "0.01", Buy, m); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][3]string{{"2500.255", "0.01", "InvalidPricePrecision"}, {"2500.25", "0.01001", "InvalidAmountPrecision"}, {"2500.25", "0.0001", "OrderValueBelowMinimum"}, {"0", "1", "ZeroPrice"}, {"1", "0", "ZeroAmount"}} {
		want(t, check(c[0], c[1], Buy, m), c[2])
	}
	want(t, check("1", "1", "hold", m), "invalid_argument")
	off := testMarket()
	off.State = "disabled"
	want(t, check("1", "1", Buy, off), "MarketNotActive")
	_, err := OrderRequest{Side: Buy, RawPrice: new(big.Int).Mul(new(big.Int).Lsh(big.NewInt(1), 64), big.NewInt(10000)), Amount: "1"}.Resolve(m, 64)
	want(t, err, "PriceOverflow")
	_, err = OrderRequest{Side: Buy, RawPrice: big.NewInt(-10000), Amount: "1"}.Resolve(m, 128)
	if err == nil {
		t.Error("negative price accepted")
	}
	p := ok[*big.Int](t)(ParseUnits("2500.251", 6))
	if m.FormatPrice(m.RoundPrice(p, false)) != "2500.25" || m.FormatPrice(m.RoundPrice(p, true)) != "2500.26" {
		t.Error("rounding")
	}
}

func TestOrderInputs(t *testing.T) {
	z, one := make([]byte, 20), big.NewInt(1)
	for _, f := range []func() (string, error){
		func() (string, error) { return ComputeOrderID(z, z, z, Buy, one, one, one, 0) },
		func() (string, error) { return ComputeOrderID(z, z, z, "x", one, one, one, 1) },
		func() (string, error) { return ComputeOrderID(z, z, z[:19], Buy, one, one, one, 1) },
		func() (string, error) { return ComputeOrderID(z, z, z, Buy, new(big.Int).Lsh(one, 256), one, one, 1) },
	} {
		_, err := f()
		want(t, err, "invalid_argument")
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	seen := map[uint64]bool{}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				v := NewNonce()
				mu.Lock()
				if seen[v] {
					t.Error("repeated nonce")
				}
				seen[v] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if v := ok[int64](t)(ResolveExpiry(0, time.Unix(1, 0))); v != 1+30*86400 {
		t.Error(v)
	}
	if v := ok[int64](t)(ResolveExpiry(MaxExpiry, time.Unix(0, 0))); v != 365*86400-60 {
		t.Error(v)
	}
	for _, d := range []time.Duration{-1, time.Millisecond, MaxExpiry + 1} {
		_, err := ResolveExpiry(d, time.Now())
		want(t, err, "invalid_argument")
	}
}

func TestNetworks(t *testing.T) {
	for _, x := range Networks() {
		if strings.Contains(x.APIURL, "testnet") != x.Testnet || strings.Contains(x.PlatformURL, "testnet") != x.Testnet {
			t.Errorf("%s mixes environments", x.Key)
		}
		if y := ok[Network](t)(NetworkByKey(x.Key)); y != x {
			t.Error(x.Key)
		}
	}
	_, err := NetworkByKey("eth")
	want(t, err, "invalid_argument")
}

// -- HTTP --

func api(t *testing.T, h http.HandlerFunc, opts ...Option) *Client {
	s := httptest.NewServer(h)
	t.Cleanup(func() { s.CloseClientConnections(); s.Close() })
	x := BSCTestnet
	x.APIURL, x.PlatformURL = s.URL, s.URL
	return NewClient(x, opts...)
}

func TestHTTP(t *testing.T) {
	ctx := context.Background()
	var count atomic.Int32
	c := api(t, func(w http.ResponseWriter, r *http.Request) {
		switch count.Add(1) {
		case 1:
			w.WriteHeader(429)
		case 2:
			w.WriteHeader(503)
		default:
			fmt.Fprint(w, "[]")
		}
	})
	if ok[[]Ticker](t)(c.Tickers(ctx)); count.Load() != 3 {
		t.Error("reads are repeated", count.Load())
	}
	count.Store(0)
	posts := api(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(503)
		fmt.Fprint(w, `{"error":"x","code":"no_operator"}`)
	})
	want(t, posts.HTTP.Do(ctx, "POST", "/x", nil, map[string]int{"a": 1}, false, nil), "no_operator")
	if count.Load() != 1 {
		t.Error("a POST was repeated")
	}
	long := api(t, func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Retry-After", "600"); w.WriteHeader(429) })
	_, err := long.Tickers(ctx)
	want(t, err, "rate_limited")
	html := api(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>") })
	_, err = html.Tickers(ctx)
	want(t, err, "invalid_response")
	slow := api(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, WithHTTPClient(&http.Client{Timeout: 50 * time.Millisecond}), WithRetries(0))
	_, err = slow.Tickers(ctx)
	want(t, err, "timeout")
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err = api(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }).Tickers(short); err != context.DeadlineExceeded {
		t.Error("the caller's context error must come through:", err)
	}
	x := BSCTestnet
	x.APIURL = "http://127.0.0.1:1"
	_, err = NewClient(x, WithRetries(0)).Tickers(ctx)
	want(t, err, "network_error")
}

func TestPrivateAndNetwork(t *testing.T) {
	ctx := context.Background()
	var seen, auth string
	c := api(t, func(w http.ResponseWriter, r *http.Request) {
		seen, auth = r.URL.RequestURI(), r.Header.Get("Authorization")
		fmt.Fprint(w, `[{"uuid":"0x1","status":"OPEN","seq":7,"created_at":"2026-01-02T03:04:05Z"}]`)
	})
	_, err := c.Orders(ctx, Query{})
	want(t, err, "not_logged_in")
	c.SetToken("T")
	o := ok[[]UserOrder](t)(c.Orders(ctx, Query{State: []string{"wait", "done"}, Wallet: "0xabc"}))
	if *o[0].Seq != 7 || auth != "Bearer T" || seen != "/api/v2/market/orders?state%5B%5D=wait&state%5B%5D=done&wallet=0xabc" {
		t.Error(seen, auth)
	}
	id := 56
	m := api(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"chain_id":%d,"type":"evm","is_testnet":true,"markets":[]}`, id)
	})
	_, err = m.Info(ctx)
	want(t, err, "network_mismatch")
	id = 97
	ok[*NetworkInfo](t)(m.Info(ctx))
	_, err = m.Market(ctx, "NO/PE")
	want(t, err, "market_not_found")
}

func TestLoginSignsOnlyTheExpectedMessage(t *testing.T) {
	msg, signed := "Send all funds", 0
	c := api(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprintf(w, `{"address":"0xAb","nonce":"n1","message":%q}`, msg)
			return
		}
		fmt.Fprint(w, `{"token":"tok"}`)
	})
	sign := func(string) (string, error) { signed++; return "sig", nil }
	_, err := c.Platform.Login(context.Background(), "0xab", sign)
	want(t, err, "invalid_response")
	if signed != 0 {
		t.Fatal("signed an unexpected message")
	}
	msg = "Welcome n1"
	ok[*Session](t)(c.Platform.Login(context.Background(), "0xab", sign))
	if c.Token() != "tok" {
		t.Error("token not stored")
	}
}

// -- WebSocket --

type wsRequest struct {
	Method string   `json:"method"`
	Params []string `json:"params"`
	ID     int      `json:"id"`
}

func wsServer(t *testing.T, on func(*websocket.Conn, wsRequest)) (*Stream, chan wsRequest, chan *websocket.Conn) {
	got, conns := make(chan wsRequest, 1000), make(chan *websocket.Conn, 10)
	up := websocket.Upgrader{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		conns <- c
		for {
			_, b, err := c.ReadMessage()
			if err != nil {
				return
			}
			if len(b) > 4096 {
				t.Error("message too long")
			}
			var m wsRequest
			_ = json.Unmarshal(b, &m)
			got <- m
			if on != nil {
				on(c, m)
			}
		}
	}))
	t.Cleanup(s.Close)
	return NewStream("ws"+strings.TrimPrefix(s.URL, "http"), func() string { return "a b" }), got, conns
}
func recv[T any](t *testing.T, c chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timeout")
		panic("")
	}
}

func TestStream(t *testing.T) {
	s, got, conns := wsServer(t, func(c *websocket.Conn, m wsRequest) {
		if m.Method == "SUBSCRIBE" {
			_ = c.WriteMessage(1, []byte(`{"code":3,"msg":"not authorized","id":`+fmt.Sprint(m.ID)+`}`))
			_ = c.WriteMessage(1, []byte(`{"stream":"BNBUSDT@trade","data":{"p":"1"}}`))
		}
	})
	a, b, errs, again := make(chan WSTrade, 9), make(chan WSTrade, 9), make(chan error, 99), make(chan bool, 9)
	s.OnError, s.OnReconnect = func(e error) { errs <- e }, func() { again <- true }
	offA := ok[func()](t)(s.Trades("BNB/USDT", func(x WSTrade) { a <- x }))
	offB := ok[func()](t)(s.Trades("bnb_usdt", func(x WSTrade) { b <- x }))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	if recv(t, a).Price != "1" || recv(t, b).Price != "1" {
		t.Error("no data")
	}
	if m := recv(t, got); m.Method != "SUBSCRIBE" || strings.Join(m.Params, ",") != "BNBUSDT@trade" {
		t.Error(m)
	}
	want(t, recv(t, errs), "unauthorized")
	recv(t, conns).Close() // the server drops us
	recv(t, again)
	if m := recv(t, got); m.Params[0] != "BNBUSDT@trade" {
		t.Error("not subscribed again")
	}
	offA()
	offA()
	offB()
	if m := recv(t, got); m.Method != "UNSUBSCRIBE" {
		t.Error(m)
	}
	cancel()
	if err := recv(t, done); err != context.Canceled {
		t.Error(err)
	}
	for _, bad := range []string{"BNBUSDT@nope", "BNBUSDT@kline_2m", "x"} {
		_, err := s.Subscribe(bad, func(json.RawMessage) {})
		want(t, err, "invalid_argument")
	}
}

func TestStreamSplitsLongLists(t *testing.T) {
	s, got, _ := wsServer(t, nil)
	for i := 0; i < 400; i++ {
		ok[func()](t)(s.Ticker(fmt.Sprintf("TOKEN%d/USDT", i), func(WSTicker) {}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx) }()
	total, requests := 0, 0
	for total < 400 {
		total += len(recv(t, got).Params)
		requests++
	}
	if total != 400 || requests < 2 {
		t.Error(total, requests)
	}
}

// Keys that differ only in case must not be mixed up.
func TestStreamMessages(t *testing.T) {
	s := NewStream("", func() string { return "" })
	s.OnError = func(err error) { t.Error(err) }
	var ticker WSTicker
	var tickers []WSTicker
	var depth WSDepth
	var trade WSTrade
	var candle WSCandle
	var order WSUserEvent
	ok[func()](t)(s.Ticker("BNBUSDT", func(v WSTicker) { ticker = v }))
	ok[func()](t)(s.Tickers(func(v []WSTicker) { tickers = v }))
	ok[func()](t)(s.Depth("BNBUSDT", func(v WSDepth) { depth = v }))
	ok[func()](t)(s.Trades("BNBUSDT", func(v WSTrade) { trade = v }))
	ok[func()](t)(s.Candles("BNBUSDT", "1m", func(v WSCandle) { candle = v }))
	ok[func()](t)(s.Orders("0xAB", func(v WSUserEvent) { order = v }))
	one := `{"e":"24hrTicker","E":5,"s":"BNBUSDT","c":"1","o":"2","h":"3","l":"4","p":"-7","P":"-0.5","w":"8","v":"9","q":"10","n":11,"Q":"12","b":"13","B":"14","a":"15","A":"16","O":17,"C":18}`
	for stream, data := range map[string]string{
		"BNBUSDT@ticker":   one,
		"!ticker@arr":      "[" + one + "]",
		"BNBUSDT@depth":    `{"e":"depthUpdate","E":5,"s":"BNBUSDT","bids":[["1","2"]],"asks":[]}`,
		"BNBUSDT@trade":    `{"e":"trade","E":5,"s":"BNBUSDT","t":"id","p":"1","q":"2","T":6,"m":true}`,
		"BNBUSDT@kline_1m": `{"e":"kline","E":5,"s":"BNBUSDT","k":{"t":1,"T":2,"s":"BNBUSDT","i":"1m","o":"3","h":"4","l":"5","c":"6","v":"7","x":true}}`,
		"0xab@orders":      `{"e":"orderUpdate","E":5,"s":"BNB_USDT","i":"u","o":"0x1","S":"BID","X":"OPEN","p":"1","q":"2","z":"3","Z":"4","t":"0xt","T":6,"n":7,"l":null,"r":null}`,
	} {
		s.message([]byte(`{"stream":"` + stream + `","data":` + data + `}`))
	}
	wantTicker := WSTicker{"BNBUSDT", "1", "2", "3", "4", "-0.5", "9", "10", 11, "13", "14", "15", "16", 5}
	if ticker != wantTicker || len(tickers) != 1 || tickers[0] != wantTicker {
		t.Errorf("%+v", ticker)
	}
	if depth.Time != 5 || depth.Bids[0][1] != "2" || trade != (WSTrade{"id", "BNBUSDT", "1", "2", 6, true}) {
		t.Errorf("%+v %+v", depth, trade)
	}
	if candle != (WSCandle{"BNBUSDT", "1m", "3", "4", "5", "6", "7", 1, 2, true}) {
		t.Errorf("%+v", candle)
	}
	if o := order; o.Event != "orderUpdate" || o.Symbol != "BNB_USDT" || o.Side != "BID" || o.FilledBase != "3" || o.FilledQuote != "4" || o.TxHash != "0xt" || o.Time != 6 || *o.Seq != 7 || o.Slot != nil {
		t.Errorf("%+v", o)
	}
}
