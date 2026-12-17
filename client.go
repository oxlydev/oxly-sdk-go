package oxly

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client reads market and account data of one network. It needs no wallet and is safe for concurrent use.
type Client struct {
	Network  Network
	HTTP     *HTTP
	Platform *Platform

	mu    sync.Mutex
	token func() string
	info  *NetworkInfo
}

// Option configures NewClient.
type Option func(*Client)

// WithToken sets a login token you already have.
func WithToken(token string) Option { return func(c *Client) { c.SetToken(token) } }

// WithHTTPClient replaces the HTTP client (default: 15 s timeout).
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.HTTP.client, c.Platform.HTTP.client = h, h }
}

// WithRetries sets how often a failed read is repeated (default 3).
func WithRetries(n int) Option {
	return func(c *Client) { c.HTTP.Retries, c.Platform.HTTP.Retries = n, n }
}

func NewClient(n Network, opts ...Option) *Client {
	c := &Client{Network: n, token: func() string { return "" }}
	h := &http.Client{Timeout: 15 * time.Second}
	c.HTTP = &HTTP{BaseURL: n.APIURL, Retries: 3, client: h, token: c.Token}
	c.Platform = &Platform{HTTP: &HTTP{BaseURL: n.PlatformURL, Retries: 3, client: h, token: c.Token}, setToken: c.SetToken}
	for _, o := range opts {
		o(c)
	}
	return c
}

// SetToken stores a login token. Login does it for you.
func (c *Client) SetToken(token string) { c.SetTokenSource(func() string { return token }) }

// SetTokenSource sets a function that returns the current token.
func (c *Client) SetTokenSource(f func() string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = f
}

// Token returns the current login token, or "".
func (c *Client) Token() string {
	c.mu.Lock()
	f := c.token
	c.mu.Unlock()
	return f()
}

// -- Public data ------------------------------------------------------------------------------------------------------

// Info returns contract addresses, tokens and markets. It is cached; Refresh reloads it.
func (c *Client) Info(ctx context.Context) (*NetworkInfo, error) {
	c.mu.Lock()
	info := c.info
	c.mu.Unlock()
	if info != nil {
		return info, nil
	}
	return c.Refresh(ctx)
}

// Refresh reloads Info.
func (c *Client) Refresh(ctx context.Context) (*NetworkInfo, error) {
	var n NetworkInfo
	if err := c.HTTP.Get(ctx, "/api/v2/public/network", nil, &n); err != nil {
		return nil, err
	}
	// Never trade against a server that is not the network the caller asked for.
	if n.ChainID != c.Network.ChainID || n.Type != c.Network.Type || n.IsTestnet != c.Network.Testnet {
		return nil, Errorf("network_mismatch", "%s serves %s (%d), expected %s (%d)", c.Network.APIURL, n.Name, n.ChainID, c.Network.Name, c.Network.ChainID)
	}
	c.mu.Lock()
	c.info = &n
	c.mu.Unlock()
	return &n, nil
}

func (c *Client) Markets(ctx context.Context) ([]Market, error) {
	n, err := c.Info(ctx)
	if err != nil {
		return nil, err
	}
	return append([]Market(nil), n.Markets...), nil
}

// Market finds a market by any spelling: "BNB/USDT", "BNB_USDT", "bnbusdt".
func (c *Client) Market(ctx context.Context, name string) (*Market, error) {
	id := MarketID(name)
	for _, load := range []func(context.Context) (*NetworkInfo, error){c.Info, c.Refresh} {
		n, err := load(ctx)
		if err != nil {
			return nil, err
		}
		for _, m := range n.Markets {
			if m.ID == id {
				return &m, nil
			}
		}
	}
	return nil, Errorf("market_not_found", "%s is not listed on %s", name, c.Network.Name)
}

func (c *Client) Currencies(ctx context.Context) (out []Currency, err error) {
	err = c.HTTP.Get(ctx, "/api/v2/public/currencies", nil, &out)
	return
}

func (c *Client) Tickers(ctx context.Context) (out []Ticker, err error) {
	err = c.HTTP.Get(ctx, "/api/v2/public/markets/tickers", nil, &out)
	return
}

func (c *Client) Ticker(ctx context.Context, market string) (out Ticker, err error) {
	err = c.marketGet(ctx, market, "tickers", nil, &out)
	return
}

// Depth returns the order book. limit per side, up to 500; 0 = 50.
func (c *Client) Depth(ctx context.Context, market string, limit int) (out Depth, err error) {
	err = c.marketGet(ctx, market, "depth", limitQuery(limit), &out)
	return
}

// Trades returns the latest trades, newest first. limit up to 200; 0 = 50.
func (c *Client) Trades(ctx context.Context, market string, limit int) (out []PublicTrade, err error) {
	err = c.marketGet(ctx, market, "trades", limitQuery(limit), &out)
	return
}

func (c *Client) marketGet(ctx context.Context, market, what string, q url.Values, out any) error {
	id := MarketID(market)
	if id == "" {
		return invalid("%q is not a market name", market)
	}
	return c.HTTP.Get(ctx, "/api/v2/public/markets/"+id+"/"+what, q, out)
}

var candleMinutes = map[string]int64{"1m": 1, "5m": 5, "15m": 15, "30m": 30, "1h": 60, "4h": 240, "1d": 1440, "1w": 10080}

// Candles returns candles, oldest first. interval: 1m 5m 15m 30m 1h 4h 1d 1w. A zero from means the last limit candles
// before to, a zero to means now, a zero limit means 500.
func (c *Client) Candles(ctx context.Context, market, interval string, from, to time.Time, limit int) (out []Candle, err error) {
	period, ok := candleMinutes[interval]
	if !ok {
		return nil, invalid("unknown interval %q", interval)
	}
	if limit <= 0 {
		limit = 500
	}
	if to.IsZero() {
		to = time.Now()
	}
	end, start := to.Unix(), to.Unix()-int64(limit)*period*60
	if !from.IsZero() {
		start = from.Unix()
	}
	q := limitQuery(limit)
	q.Set("period", strconv.FormatInt(period, 10))
	q.Set("time_from", strconv.FormatInt(max(0, start), 10))
	q.Set("time_to", strconv.FormatInt(end, 10))
	err = c.marketGet(ctx, market, "k-line", q, &out)
	return
}

// Fees returns maker and taker fees. With a trader address it includes the gas staking discount where available.
func (c *Client) Fees(ctx context.Context, trader string) (out Fees, err error) {
	q := url.Values{}
	if trader != "" {
		q.Set("trader", trader)
	}
	err = c.HTTP.Get(ctx, "/api/v2/public/fees", q, &out)
	return
}

// Healthy reports whether the API answers.
func (c *Client) Healthy(ctx context.Context) bool {
	var s string
	return c.HTTP.Get(ctx, "/health", nil, &s) == nil && strings.TrimSpace(s) == "ok"
}

func limitQuery(limit int) url.Values {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return q
}

// -- Account data (login required) ------------------------------------------------------------------------------------

// Query filters account data.
type Query struct {
	State  []string // orders only: wait (open), done (filled), cancel (cancelled or expired)
	Market string   // trades only
	Limit  int      // up to 200
	Page   int
	Wallet string // which wallet, when the account has several for this network
}

func (q Query) values() url.Values {
	v := limitQuery(q.Limit)
	for _, s := range q.State {
		v.Add("state[]", s)
	}
	if q.Market != "" {
		v.Set("market", MarketID(q.Market))
	}
	if q.Page > 0 {
		v.Set("page", strconv.Itoa(q.Page))
	}
	if q.Wallet != "" {
		v.Set("wallet", q.Wallet)
	}
	return v
}

func (c *Client) private(ctx context.Context, path string, q Query, out any) error {
	return c.HTTP.Do(ctx, http.MethodGet, "/api/v2/market/"+path, q.values(), nil, true, out)
}

func (c *Client) Orders(ctx context.Context, q Query) (out []UserOrder, err error) {
	q.Market = ""
	err = c.private(ctx, "orders", q, &out)
	return
}

func (c *Client) UserTrades(ctx context.Context, q Query) (out []UserTrade, err error) {
	q.State = nil
	err = c.private(ctx, "trades", q, &out)
	return
}

// LockedAssets returns the funds locked in open orders, per token. wallet may be "".
func (c *Client) LockedAssets(ctx context.Context, wallet string) (out []LockedAsset, err error) {
	err = c.private(ctx, "locked_assets", Query{Wallet: wallet}, &out)
	return
}

// Claims returns balances waiting to be collected with Settle. Solana only, always empty on EVM. wallet may be "".
func (c *Client) Claims(ctx context.Context, wallet string) (out []Claim, err error) {
	err = c.private(ctx, "claims", Query{Wallet: wallet}, &out)
	return
}

// WaitForOrder waits until the API shows an order, optionally until it reaches one of the statuses.
// It takes the id returned by PlaceOrder or a UUID. Bound the wait with ctx.
func (c *Client) WaitForOrder(ctx context.Context, orderID, wallet string, statuses ...string) (*UserOrder, error) {
	id := strings.ToLower(orderID)
	for {
		list, err := c.Orders(ctx, Query{Limit: 200, Wallet: wallet})
		if err != nil {
			return nil, err
		}
		for _, o := range list {
			if o.ChainOrderID != id && o.UUID != id {
				continue
			}
			if len(statuses) == 0 {
				return &o, nil
			}
			for _, s := range statuses {
				if o.Status == s {
					return &o, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// Stream returns a WebSocket client. Private streams use this client's login token.
func (c *Client) Stream() *Stream { return NewStream(c.Network.WSURL, c.Token) }
