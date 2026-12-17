package oxly

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type (
	// WSTicker is a 24 h ticker. Prices and amounts are raw integers.
	WSTicker struct {
		Pair          string `json:"s"`
		Last          string `json:"c"`
		Open          string `json:"o"`
		High          string `json:"h"`
		Low           string `json:"l"`
		ChangePercent string `json:"P"`
		BaseVolume    string `json:"v"`
		QuoteVolume   string `json:"q"`
		Trades        int64  `json:"n"`
		BidPrice      string `json:"b"`
		BidAmount     string `json:"B"`
		AskPrice      string `json:"a"`
		AskAmount     string `json:"A"`
		Time          int64  `json:"E"` // ms
	}
	// WSDepth is a full snapshot of up to 20 levels per side ([price, amount]): replace the whole book, it is not a delta.
	WSDepth struct {
		Pair string      `json:"s"`
		Bids [][2]string `json:"bids"`
		Asks [][2]string `json:"asks"`
		Time int64       `json:"E"`
	}
	WSTrade struct {
		ID         string `json:"t"`
		Pair       string `json:"s"`
		Price      string `json:"p"`
		Amount     string `json:"q"`
		Time       int64  `json:"T"`
		BuyerMaker bool   `json:"m"` // true = the taker sold
	}
	WSCandle struct {
		Pair     string `json:"s"`
		Interval string `json:"i"`
		Open     string `json:"o"`
		High     string `json:"h"`
		Low      string `json:"l"`
		Close    string `json:"c"`
		Volume   string `json:"v"`
		OpenTime int64  `json:"t"` // ms
		EndTime  int64  `json:"T"`
		Closed   bool   `json:"x"`
	}
	// WSUserEvent is an event of your wallet. Event is "orderUpdate", "relayUpdate" or "wbnbFallback"; only the fields
	// of that event are set.
	WSUserEvent struct {
		Event string `json:"e"`

		// orderUpdate
		Symbol       string  `json:"s"` // "BNB_USDT"
		UUID         string  `json:"i"`
		ChainOrderID string  `json:"o"`
		Side         string  `json:"S"` // ASK, BID
		Status       string  `json:"X"` // OPEN, PARTIAL, FILLED, CANCELLED
		Price        string  `json:"p"`
		Amount       string  `json:"q"`
		FilledBase   string  `json:"z"`
		FilledQuote  string  `json:"Z"`
		TxHash       string  `json:"t"`
		Time         int64   `json:"T"`
		Seq          *uint64 `json:"n"`
		Slot         *uint32 `json:"l"`
		CloseReason  *string `json:"r"` // evicted, expired

		// relayUpdate
		RelayID      int64  `json:"id"`
		RelayAction  string `json:"action"`
		RelayOrderID string `json:"order_id"`
		RelayTxHash  string `json:"tx_hash"`
		RelayStatus  string `json:"status"`
		RelayError   string `json:"error_code"`

		// wbnbFallback: the raw amount that arrived as wrapped native coin
		WrappedAmount string `json:"a"`
	}
)

const maxRequest = 3500 // the server closes a connection that sends a message above 4096 bytes

// Stream is a WebSocket client that reconnects by itself with back-off and subscribes again to everything.
// Handlers run one after another on the goroutine of Run, so keep them short.
type Stream struct {
	// OnError receives connection problems and refused subscriptions ("unauthorized"). Set it before Run.
	OnError func(error)
	// OnReconnect is the place to reload over REST anything that was missed while offline.
	OnReconnect func()
	// OnOpen is called on every successful connection.
	OnOpen func()

	url   string
	token func() string

	mu       sync.Mutex
	handlers map[string]map[int]func(json.RawMessage)
	nextID   int
	requests map[int][]string
	conn     *websocket.Conn
	writeMu  sync.Mutex
}

func NewStream(wsURL string, token func() string) *Stream {
	return &Stream{url: wsURL, token: token, handlers: map[string]map[int]func(json.RawMessage){}, requests: map[int][]string{}}
}

func handle[T any](s *Stream, name string, f func(T)) (func(), error) {
	return s.Subscribe(name, func(b json.RawMessage) {
		var v T
		if err := decodeExact(b, reflect.ValueOf(&v).Elem()); err != nil {
			s.fail(&Error{Code: "invalid_response", Message: name + ": unexpected message", Err: err})
			return
		}
		f(v)
	})
}

// decodeExact is json.Unmarshal with exact key names. encoding/json ignores case, but a message uses both "e" (event) and
// "E" (time), "s" and "S", "t" and "T".
func decodeExact(b json.RawMessage, v reflect.Value) error {
	switch {
	case v.Kind() == reflect.Struct:
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
		for i := 0; i < v.NumField(); i++ {
			if raw, ok := m[v.Type().Field(i).Tag.Get("json")]; ok {
				if err := decodeExact(raw, v.Field(i)); err != nil {
					return err
				}
			}
		}
		return nil
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Struct:
		var list []json.RawMessage
		if err := json.Unmarshal(b, &list); err != nil {
			return err
		}
		v.Set(reflect.MakeSlice(v.Type(), len(list), len(list)))
		for i, raw := range list {
			if err := decodeExact(raw, v.Index(i)); err != nil {
				return err
			}
		}
		return nil
	}
	return json.Unmarshal(b, v.Addr().Interface())
}

// Tickers delivers every market once per second.
func (s *Stream) Tickers(f func([]WSTicker)) (func(), error) { return handle(s, "!ticker@arr", f) }
func (s *Stream) Ticker(market string, f func(WSTicker)) (func(), error) {
	return handle(s, market+"@ticker", f)
}

// Depth sends a snapshot on every change. There is no first snapshot: load Client.Depth once as well.
func (s *Stream) Depth(market string, f func(WSDepth)) (func(), error) {
	return handle(s, market+"@depth", f)
}
func (s *Stream) Trades(market string, f func(WSTrade)) (func(), error) {
	return handle(s, market+"@trade", f)
}
func (s *Stream) Candles(market, interval string, f func(WSCandle)) (func(), error) {
	return handle(s, market+"@kline_"+interval, func(m struct {
		K WSCandle `json:"k"`
	}) {
		f(m.K)
	})
}

// Orders delivers events of your wallet. It needs a login; without one OnError gets "unauthorized".
func (s *Stream) Orders(address string, f func(WSUserEvent)) (func(), error) {
	return handle(s, address+"@orders", f)
}

// Subscribe adds a handler for a stream name, before or while Run is active. The returned function removes it.
func (s *Stream) Subscribe(name string, f func(json.RawMessage)) (func(), error) {
	stream, err := streamName(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	first := s.handlers[stream] == nil
	if first {
		s.handlers[stream] = map[int]func(json.RawMessage){}
	}
	s.handlers[stream][id] = f
	conn := s.conn
	s.mu.Unlock()
	if first {
		s.request(conn, "SUBSCRIBE", []string{stream})
	}
	return func() {
		s.mu.Lock()
		_, ok := s.handlers[stream][id]
		delete(s.handlers[stream], id)
		last := ok && len(s.handlers[stream]) == 0
		if last {
			delete(s.handlers, stream)
		}
		conn := s.conn
		s.mu.Unlock()
		if last {
			s.request(conn, "UNSUBSCRIBE", []string{stream})
		}
	}, nil
}

// Run connects and delivers messages until ctx ends. It returns ctx.Err().
func (s *Stream) Run(ctx context.Context) error {
	opened := false
	for attempt := 0; ; attempt++ {
		got, err := s.session(ctx, &opened)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if got {
			attempt = 0
		}
		s.fail(err)
		wait := min(30*time.Second, 500*time.Millisecond<<min(attempt, 10))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(float64(wait) * (0.5 + rand.Float64()/2))):
		}
	}
}

// session is one connection. It reports whether any message arrived.
func (s *Stream) session(ctx context.Context, opened *bool) (got bool, err error) {
	target := s.url
	if t := s.token(); t != "" {
		target += "?token=" + url.QueryEscape(t)
	}
	d := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 15 * time.Second}
	conn, res, err := d.DialContext(ctx, target, nil)
	if err != nil {
		if res != nil && errors.Is(err, websocket.ErrBadHandshake) {
			return false, Errorf("network_error", "WebSocket refused: HTTP %d", res.StatusCode)
		}
		return false, Errorf("network_error", "cannot open the WebSocket") // the cause can contain the URL with the token
	}
	done := make(chan struct{})
	defer func() {
		close(done)
		s.mu.Lock()
		s.conn = nil
		s.requests = map[int][]string{}
		s.mu.Unlock()
		conn.Close()
	}()
	// A connection that went silent is replaced: our pings must be answered.
	const pong = 60 * time.Second
	alive := func(string) error { return conn.SetReadDeadline(time.Now().Add(pong)) }
	_ = alive("")
	conn.SetPongHandler(alive)
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				conn.Close()
				return
			case <-t.C:
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			}
		}
	}()

	s.mu.Lock()
	s.conn = conn
	names := make([]string, 0, len(s.handlers))
	for n := range s.handlers {
		names = append(names, n)
	}
	s.mu.Unlock()
	s.request(conn, "SUBSCRIBE", names)
	if s.OnOpen != nil {
		s.OnOpen()
	}
	if *opened && s.OnReconnect != nil {
		s.OnReconnect()
	}
	*opened = true

	for {
		_, b, err := conn.ReadMessage()
		if err != nil {
			return got, &Error{Code: "network_error", Message: "WebSocket connection lost", Err: err}
		}
		got = true
		_ = alive("")
		s.message(b)
	}
}

func (s *Stream) message(b []byte) {
	var m struct {
		Stream string          `json:"stream"`
		Data   json.RawMessage `json:"data"`
		ID     int             `json:"id"`
		Code   *int            `json:"code"`
		Msg    string          `json:"msg"`
	}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	s.mu.Lock()
	if m.Stream == "" {
		names := s.requests[m.ID]
		delete(s.requests, m.ID)
		s.mu.Unlock()
		if m.Code != nil {
			code := "subscribe_failed"
			if *m.Code == 3 {
				code = "unauthorized"
			}
			s.fail(Errorf(code, "%s (%s)", m.Msg, strings.Join(names, ", ")))
		}
		return
	}
	list := make([]func(json.RawMessage), 0, len(s.handlers[m.Stream]))
	for _, f := range s.handlers[m.Stream] {
		list = append(list, f)
	}
	s.mu.Unlock()
	for _, f := range list {
		f(m.Data)
	}
}

func (s *Stream) request(conn *websocket.Conn, method string, params []string) {
	if conn == nil {
		return
	}
	for len(params) > 0 {
		n, size := 0, 0
		for n < len(params) && (n == 0 || size+len(params[n])+3 <= maxRequest) {
			size += len(params[n]) + 3
			n++
		}
		s.mu.Lock()
		s.nextID++
		id := s.nextID
		if method == "SUBSCRIBE" {
			s.requests[id] = params[:n]
		}
		s.mu.Unlock()
		s.writeMu.Lock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_ = conn.WriteJSON(map[string]any{"method": method, "params": params[:n], "id": id}) // a failure ends the read loop too
		s.writeMu.Unlock()
		params = params[n:]
	}
}

func (s *Stream) fail(err error) {
	if err != nil && s.OnError != nil {
		s.OnError(err)
	}
}

// streamName normalizes a name: messages always carry this form, and one bad name would make the server refuse a whole request.
func streamName(name string) (string, error) {
	if name == "!ticker@arr" {
		return name, nil
	}
	if at := strings.LastIndex(name, "@"); at > 0 {
		kind := name[at+1:]
		if kind == "orders" {
			return strings.ToLower(name), nil
		}
		_, candle := candleMinutes[strings.TrimPrefix(kind, "kline_")]
		candle = candle && strings.HasPrefix(kind, "kline_")
		if pair := PairName(name[:at]); pair != "" && (candle || kind == "ticker" || kind == "trade" || kind == "depth") {
			return pair + "@" + kind, nil
		}
	}
	return "", invalid("%q is not a stream name", name)
}
