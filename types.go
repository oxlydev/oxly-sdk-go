package oxly

import (
	"encoding/json"
	"time"
)

// NetworkInfo describes a chain: contract addresses, tokens and markets.
type NetworkInfo struct {
	Key            string   `json:"key"`
	Name           string   `json:"name"`
	Type           string   `json:"type"`
	ChainID        int64    `json:"chain_id"`
	IsTestnet      bool     `json:"is_testnet"`
	ExplorerURL    string   `json:"explorer_url"`
	ExplorerQuery  string   `json:"explorer_query"` // append to every explorer link ("?cluster=devnet" on Solana devnet)
	RPCURLs        []string `json:"rpc_urls"`
	APIURL         string   `json:"api_url"`
	WSURL          string   `json:"ws_url"`
	IconURL        string   `json:"icon_url"`
	NativeCurrency struct {
		Symbol   string `json:"symbol"`
		Name     string `json:"name"`
		Decimals int    `json:"decimals"`
		Address  string `json:"address"`
	} `json:"native_currency"`
	StartBlock int64             `json:"start_block"`
	Contracts  map[string]string `json:"contracts"` // oxly, relayer, oxly_token, gas_staking, config, event_authority
	Features   struct {
		Relay              bool `json:"relay"`
		GasStakingDiscount bool `json:"gas_staking_discount"`
	} `json:"features"`
	Currencies []Currency `json:"currencies"`
	Markets    []Market   `json:"markets"`

	// Only in Platform.Networks, which leaves out Currencies and Markets.
	Service     string `json:"service"`
	MarketCount int    `json:"market_count"`
	Available   bool   `json:"available"`
}

type Currency struct {
	ID                  string `json:"id"`
	Symbol              string `json:"symbol"`
	Name                string `json:"name"`
	Address             string `json:"address"`
	Decimals            int    `json:"decimals"`
	Precision           int    `json:"precision"`
	IconURL             string `json:"icon_url"`
	USDPrice            string `json:"usd_price"` // plain USD, "0" when unknown
	ExplorerTransaction string `json:"explorer_transaction"`
	ExplorerAddress     string `json:"explorer_address"`
	Type                string `json:"type"`
	NetworkKey          string `json:"network_key"`
}

type Ticker struct {
	MarketID           string `json:"market_id"`
	Symbol             string `json:"symbol"`
	BaseName           string `json:"base_name"`
	BaseIconURL        string `json:"base_icon_url"`
	Last               string `json:"last"` // "0" while the market has no trades
	PrevClose          string `json:"prev_close"`
	High               string `json:"high"`
	Low                string `json:"low"`
	Amount             string `json:"amount"` // 24 h quote volume
	Volume             string `json:"volume"` // 24 h base volume
	PriceChangePercent string `json:"price_change_percent"`
}

// DepthLevel is price, amount, cumulative amount.
type DepthLevel [3]string

func (l DepthLevel) Price() string      { return l[0] }
func (l DepthLevel) Amount() string     { return l[1] }
func (l DepthLevel) Cumulative() string { return l[2] }

type Depth struct {
	MarketID  string       `json:"market_id"`
	Timestamp int64        `json:"timestamp"` // ms
	Bids      []DepthLevel `json:"bids"`      // best price first
	Asks      []DepthLevel `json:"asks"`
}

type PublicTrade struct {
	ID        string    `json:"id"`
	Price     string    `json:"price"`
	Amount    string    `json:"amount"`
	Total     string    `json:"total"` // quote value
	TakerType Side      `json:"taker_type"`
	TxHash    string    `json:"tx_hash"`
	CreatedAt time.Time `json:"created_at"`
}

type Candle struct {
	Time                           int64 // unix seconds
	Open, High, Low, Close, Volume string
}

type Fees struct {
	MakerFeeBps  int    `json:"maker_fee_bps"`
	TakerFeeBps  int    `json:"taker_fee_bps"`
	MakerFeeRate string `json:"maker_fee_rate"`
	TakerFeeRate string `json:"taker_fee_rate"`
	AMMFeeBps    int    `json:"amm_fee_bps"`

	// Only when a trader address was given.
	Trader                string `json:"trader"`
	DiscountBps           int    `json:"discount_bps"`
	DiscountedMakerFeeBps int    `json:"discounted_maker_fee_bps"`
	DiscountedTakerFeeBps int    `json:"discounted_taker_fee_bps"`
}

// UserOrder is an order of the logged-in account.
type UserOrder struct {
	UUID            string     `json:"uuid"`           // unique order key of the API
	ChainOrderID    string     `json:"chain_order_id"` // id computed before sending; equal to UUID on EVM
	Market          string     `json:"market"`
	Side            Side       `json:"side"`
	State           string     `json:"state"`  // wait, done, cancel
	Status          string     `json:"status"` // OPEN, PARTIAL, FILLED, CANCELLED
	Price           string     `json:"price"`
	AvgPrice        string     `json:"avg_price"` // "0" while nothing is filled
	OriginVolume    string     `json:"origin_volume"`
	RemainingVolume string     `json:"remaining_volume"`
	ExecutedVolume  string     `json:"executed_volume"`
	ExecutedQuote   string     `json:"executed_quote"`
	TradesCount     int        `json:"trades_count"`
	EscrowTxHash    string     `json:"escrow_tx_hash"`
	CancelTxHash    *string    `json:"cancel_tx_hash"`
	RefundTxHash    *string    `json:"refund_tx_hash"`
	ExpiresAt       *time.Time `json:"expires_at"`
	Seq             *uint64    `json:"seq"`          // order in the market: the lower one is the maker
	Slot            *uint32    `json:"slot"`         // Solana only
	CloseReason     *string    `json:"close_reason"` // evicted, expired
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

type UserTrade struct {
	ID               string    `json:"id"`
	Market           string    `json:"market"`
	Price            string    `json:"price"`
	Amount           string    `json:"amount"`
	Total            string    `json:"total"`
	Side             Side      `json:"side"`
	TakerType        Side      `json:"taker_type"`
	FeeAmount        string    `json:"fee_amount"`
	FeeCurrency      string    `json:"fee_currency"`
	OrderUUID        string    `json:"order_uuid"`
	SettlementTxHash string    `json:"settlement_tx_hash"`
	CreatedAt        time.Time `json:"created_at"`
}

type LockedAsset struct {
	Currency   string `json:"currency"`
	Address    string `json:"address"`
	Decimals   int    `json:"decimals"`
	Locked     string `json:"locked"`
	OrderCount int    `json:"order_count"`
}

type Claim struct {
	Market   string `json:"market"`
	Currency string `json:"currency"`
	Address  string `json:"address"`
	Decimals int    `json:"decimals"`
	Amount   string `json:"amount"`
}

type User struct {
	ID           int64  `json:"id"`
	ReferralCode string `json:"referral_code"`
	Role         string `json:"role"`
	Status       string `json:"status"`
	Wallets      []struct {
		Address string `json:"address"`
		Type    string `json:"type"`
	} `json:"wallets"`
}

type Session struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	Address   string    `json:"address"`
	User      User      `json:"user"`
}

func (c *Candle) UnmarshalJSON(b []byte) error {
	var r [6]string
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	t, err := json.Number(r[0]).Int64()
	if err != nil {
		return err
	}
	*c = Candle{t, r[1], r[2], r[3], r[4], r[5]}
	return nil
}
