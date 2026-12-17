package oxly

import (
	"math/big"
	"strings"
)

// Side of an order.
type Side string

const (
	Buy  Side = "buy"
	Sell Side = "sell"
)

// Index is the side as the contracts encode it: 0 = sell (ask), 1 = buy (bid).
func (s Side) Index() uint8 {
	if s == Buy {
		return 1
	}
	return 0
}

// MarketID turns "BNB/USDT" or "BNB_USDT" into "bnbusdt", the market id of the REST API.
func MarketID(market string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, market))
}

// PairName turns "BNB/USDT" into "BNBUSDT", the pair name of the WebSocket streams.
func PairName(market string) string { return strings.ToUpper(MarketID(market)) }

// MarketToken is the base or quote token of a market.
type MarketToken struct {
	Symbol   string `json:"symbol"`
	Name     string `json:"name"`
	Address  string `json:"address"` // zero address = native coin (EVM), base58 mint on Solana
	Decimals int    `json:"decimals"`
	IconURL  string `json:"icon_url"`
}

// Market holds the trading rules of one market, with exact conversions between human values and raw on-chain integers.
type Market struct {
	ID              string      `json:"id"`
	Symbol          string      `json:"symbol"`
	State           string      `json:"state"` // "active" or "disabled"
	Base            MarketToken `json:"base_currency"`
	Quote           MarketToken `json:"quote_currency"`
	PricePrecision  int         `json:"price_precision"`
	AmountPrecision int         `json:"amount_precision"`
	MinAmount       string      `json:"min_amount"`       // raw base units
	MinQuoteAmount  string      `json:"min_quote_amount"` // raw quote units
}

// PriceTick is the smallest price step, in raw quote units.
func (m *Market) PriceTick() *big.Int { return pow10(m.Quote.Decimals - m.PricePrecision) }

// AmountTick is the smallest amount step, in raw base units.
func (m *Market) AmountTick() *big.Int { return pow10(m.Base.Decimals - m.AmountPrecision) }

func (m *Market) ParsePrice(v string) (*big.Int, error)  { return ParseUnits(v, m.Quote.Decimals) }
func (m *Market) ParseAmount(v string) (*big.Int, error) { return ParseUnits(v, m.Base.Decimals) }
func (m *Market) FormatPrice(raw *big.Int) string        { return FormatUnits(raw, m.Quote.Decimals) }
func (m *Market) FormatAmount(raw *big.Int) string       { return FormatUnits(raw, m.Base.Decimals) }
func (m *Market) FormatQuote(raw *big.Int) string        { return FormatUnits(raw, m.Quote.Decimals) }

// RoundPrice rounds a raw price to a valid tick: down is safe for buying, up for selling.
func (m *Market) RoundPrice(raw *big.Int, up bool) *big.Int { return round(raw, m.PriceTick(), up) }

// RoundAmount rounds a raw amount to a valid lot.
func (m *Market) RoundAmount(raw *big.Int, up bool) *big.Int { return round(raw, m.AmountTick(), up) }

func round(v, tick *big.Int, up bool) *big.Int {
	rest := new(big.Int).Mod(v, tick)
	down := new(big.Int).Sub(v, rest)
	if up && rest.Sign() != 0 {
		return down.Add(down, tick)
	}
	return down
}

// Escrow is what the order locks: quote for a buy, base for a sell.
func (m *Market) Escrow(side Side, price, amount *big.Int) *big.Int {
	if side == Buy {
		return BidEscrow(amount, price, m.Base.Decimals)
	}
	return new(big.Int).Set(amount)
}

// Validate checks an order against the contract's rules and returns an Error with the contract's error name.
// bits is the integer size of the chain: 128 on EVM, 64 on Solana.
func (m *Market) Validate(side Side, price, amount *big.Int, bits int) error {
	if side != Buy && side != Sell {
		return invalid("side must be \"buy\" or \"sell\"")
	}
	if m.State != "active" {
		return Errorf("MarketNotActive", "%s is not active", m.Symbol)
	}
	minAmount, ok1 := new(big.Int).SetString(m.MinAmount, 10)
	minQuote, ok2 := new(big.Int).SetString(m.MinQuoteAmount, 10)
	if !ok1 || !ok2 {
		return Errorf("invalid_response", "%s has no valid minimum order size", m.Symbol)
	}
	switch {
	case price.Sign() <= 0:
		return Errorf("ZeroPrice", "price must be greater than 0")
	case amount.Sign() <= 0:
		return Errorf("ZeroAmount", "amount must be greater than 0")
	case price.BitLen() > bits:
		return Errorf("PriceOverflow", "price is too large")
	case amount.BitLen() > bits:
		return Errorf("AmountOverflow", "amount is too large")
	case new(big.Int).Mod(price, m.PriceTick()).Sign() != 0:
		return Errorf("InvalidPricePrecision", "price must be a multiple of %s %s", m.FormatPrice(m.PriceTick()), m.Quote.Symbol)
	case new(big.Int).Mod(amount, m.AmountTick()).Sign() != 0:
		return Errorf("InvalidAmountPrecision", "amount must be a multiple of %s %s", m.FormatAmount(m.AmountTick()), m.Base.Symbol)
	case amount.Cmp(minAmount) < 0:
		return Errorf("AmountBelowMinimum", "amount must be at least %s %s", m.FormatAmount(minAmount), m.Base.Symbol)
	}
	value := AskValue(amount, price, m.Base.Decimals)
	if side == Buy {
		value = BidEscrow(amount, price, m.Base.Decimals)
	}
	if value.BitLen() > bits {
		return Errorf("AmountOverflow", "order value is too large")
	}
	if value.Cmp(minQuote) < 0 {
		return Errorf("OrderValueBelowMinimum", "order value must be at least %s %s", m.FormatQuote(minQuote), m.Quote.Symbol)
	}
	return nil
}
