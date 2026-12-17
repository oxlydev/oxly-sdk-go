package oxly

import (
	"encoding/hex"
	"math/big"
	"math/rand"
	"sync"
	"time"

	"golang.org/x/crypto/sha3"
)

const (
	DefaultExpiry = 30 * 24 * time.Hour
	MaxExpiry     = 365 * 24 * time.Hour
)

// OrderRequest is the same on every network.
type OrderRequest struct {
	Market string // "BNB/USDT", "BNB_USDT" or "bnbusdt"
	Side   Side
	Price  string // human value, "650.25": quote per one base token
	Amount string // human value, "0.1": base tokens

	// Raw on-chain integers; when set they replace Price and Amount.
	RawPrice  *big.Int
	RawAmount *big.Int

	ExpiresIn time.Duration // default 30 days, maximum 365 days
	Nonce     uint64        // only needed to reproduce an order id; default: unique
}

// PlacedOrder is the result of PlaceOrder on any network.
type PlacedOrder struct {
	OrderID   string // chain_order_id in the API
	TxHash    string
	Market    string
	Side      Side
	Price     *big.Int
	Amount    *big.Int
	Nonce     uint64
	ExpiresAt int64 // unix seconds
	Seq       *uint64
	Slot      *uint32 // Solana only
}

// ResolvedOrder is a request checked against the market, ready to be signed.
type ResolvedOrder struct {
	Market    *Market
	Side      Side
	Price     *big.Int
	Amount    *big.Int
	Nonce     uint64
	ExpiresAt int64
}

// Resolve converts and validates a request. bits: 128 on EVM, 64 on Solana.
func (r OrderRequest) Resolve(m *Market, bits int) (*ResolvedOrder, error) {
	pick := func(raw *big.Int, human string, parse func(string) (*big.Int, error)) (*big.Int, error) {
		if raw != nil {
			return new(big.Int).Set(raw), nil
		}
		return parse(human)
	}
	price, err := pick(r.RawPrice, r.Price, m.ParsePrice)
	if err != nil {
		return nil, err
	}
	amount, err := pick(r.RawAmount, r.Amount, m.ParseAmount)
	if err != nil {
		return nil, err
	}
	if err := m.Validate(r.Side, price, amount, bits); err != nil {
		return nil, err
	}
	expires, err := ResolveExpiry(r.ExpiresIn, time.Now())
	if err != nil {
		return nil, err
	}
	nonce := r.Nonce
	if nonce == 0 {
		nonce = NewNonce()
	}
	return &ResolvedOrder{m, r.Side, price, amount, nonce, expires}, nil
}

// ComputeOrderID returns keccak256(abi.encode(trader, base, quote, side, price, amount, nonce, expiresAt)) as 0x hex.
// Addresses are 20 bytes on EVM and 32 bytes on Solana. expiresAt must be the exact value sent to the contract, never 0:
// the contract recomputes the id and rejects the order when it differs.
func ComputeOrderID(trader, base, quote []byte, side Side, price, amount, nonce *big.Int, expiresAt int64) (string, error) {
	if side != Buy && side != Sell {
		return "", invalid("side must be \"buy\" or \"sell\"")
	}
	if expiresAt <= 0 {
		return "", invalid("expiresAt must be a fixed time: with 0 the contract picks the time and the id cannot be computed")
	}
	var buf [256]byte
	for i, a := range [][]byte{trader, base, quote} {
		if len(a) != 20 && len(a) != 32 {
			return "", invalid("address must be 20 (EVM) or 32 (Solana) bytes")
		}
		copy(buf[i*32+32-len(a):], a)
	}
	for i, v := range []*big.Int{big.NewInt(int64(side.Index())), price, amount, nonce, big.NewInt(expiresAt)} {
		if v == nil || v.Sign() < 0 || v.BitLen() > 256 {
			return "", invalid("value does not fit in uint256")
		}
		v.FillBytes(buf[(i+3)*32 : (i+4)*32])
	}
	h := sha3.NewLegacyKeccak256()
	h.Write(buf[:])
	return "0x" + hex.EncodeToString(h.Sum(nil)), nil
}

var (
	nonceMu   sync.Mutex
	lastNonce uint64
)

// NewNonce returns a unique, increasing nonce.
func NewNonce() uint64 {
	nonceMu.Lock()
	defer nonceMu.Unlock()
	n := uint64(time.Now().UnixMilli())*1000 + uint64(rand.Intn(1000))
	if n <= lastNonce {
		n = lastNonce + 1
	}
	lastNonce = n
	return n
}

// ResolveExpiry turns a duration from now into a fixed unix time. 0 means 30 days.
func ResolveExpiry(in time.Duration, now time.Time) (int64, error) {
	if in == 0 {
		in = DefaultExpiry
	}
	if in < time.Second || in > MaxExpiry {
		return 0, invalid("ExpiresIn must be between 1 second and 365 days")
	}
	// A minute below the limit, so a chain clock slightly behind ours does not reject the order.
	if in > MaxExpiry-time.Minute {
		in = MaxExpiry - time.Minute
	}
	return now.Unix() + int64(in/time.Second), nil
}
