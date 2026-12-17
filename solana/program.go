// Package solana trades on Solana, straight to the Oxly program from your wallet.
package solana

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	sol "github.com/gagliardetto/solana-go"

	oxly "github.com/oxlydev/oxly-sdk-go"
)

// MaxOrdersPerMarket is how many open orders one wallet can have in one market.
const MaxOrdersPerMarket = 24

// Anchor discriminators, sha256("global:<name>")[:8] and sha256("account:<Name>")[:8].
var (
	tagPlaceAsk = []byte{171, 148, 17, 225, 237, 43, 22, 212}
	tagPlaceBid = []byte{238, 77, 148, 91, 200, 151, 92, 146}
	tagCancel   = []byte{95, 129, 237, 240, 8, 49, 223, 132}
	tagSettle   = []byte{175, 42, 185, 87, 144, 131, 102, 212}
	tagMarket   = []byte{219, 190, 213, 55, 0, 227, 198, 154}
	tagTrader   = []byte{124, 33, 101, 17, 158, 79, 26, 140}
	tagBook     = []byte{72, 44, 225, 141, 178, 130, 97, 57}
)

// ComputeOrderID is the EVM formula with public keys as bytes32.
func ComputeOrderID(trader, baseMint, quoteMint sol.PublicKey, side oxly.Side, price, amount, nonce uint64, expiresAt int64) (string, error) {
	u := func(v uint64) *big.Int { return new(big.Int).SetUint64(v) }
	return oxly.ComputeOrderID(trader[:], baseMint[:], quoteMint[:], side, u(price), u(amount), u(nonce), expiresAt)
}

// -- Accounts ---------------------------------------------------------------------------------------------------------

func pda(program sol.PublicKey, seeds ...[]byte) sol.PublicKey {
	a, _, err := sol.FindProgramAddress(seeds, program)
	if err != nil {
		panic(err) // no bump out of 256 works: practically impossible
	}
	return a
}

func MarketAddress(program, baseMint, quoteMint sol.PublicKey) sol.PublicKey {
	return pda(program, []byte("market"), baseMint[:], quoteMint[:])
}
func TraderStateAddress(program, market, trader sol.PublicKey) sol.PublicKey {
	return pda(program, []byte("trader"), market[:], trader[:])
}

// TokenAccountAddress is the owner's associated token account.
func TokenAccountAddress(owner, mint, tokenProgram sol.PublicKey) sol.PublicKey {
	return pda(sol.SPLAssociatedTokenAccountProgramID, owner[:], tokenProgram[:], mint[:])
}

type MarketAccount struct {
	Address, BaseMint, QuoteMint, BaseTokenProgram, QuoteTokenProgram, BaseVault, QuoteVault, Bids, Asks sol.PublicKey

	BaseDecimals, QuoteDecimals, PricePrecision, AmountPrecision uint8

	Active                                 bool
	MinBaseAmount, MinQuoteAmount, NextSeq uint64
}

func check(d, tag []byte, size int, what string) error {
	if len(d) < size || !bytes.HasPrefix(d, tag) {
		return oxly.Errorf("invalid_account", "not a %s account", what)
	}
	return nil
}
func key(d []byte, at int) sol.PublicKey { return sol.PublicKeyFromBytes(d[at : at+32]) }
func u64(d []byte, at int) uint64        { return binary.LittleEndian.Uint64(d[at:]) }

func DecodeMarket(address sol.PublicKey, d []byte) (*MarketAccount, error) {
	if err := check(d, tagMarket, 310, "market"); err != nil {
		return nil, err
	}
	return &MarketAccount{
		Address: address, BaseMint: key(d, 8), QuoteMint: key(d, 40), BaseTokenProgram: key(d, 72), QuoteTokenProgram: key(d, 104),
		BaseVault: key(d, 136), QuoteVault: key(d, 168), Bids: key(d, 246), Asks: key(d, 278),
		BaseDecimals: d[200], QuoteDecimals: d[201], PricePrecision: d[202], AmountPrecision: d[203], Active: d[204] == 1,
		MinBaseAmount: u64(d, 206), MinQuoteAmount: u64(d, 214), NextSeq: u64(d, 222),
	}, nil
}

type TraderState struct {
	Market, Trader sol.PublicKey
	BaseAmount     uint64 // unclaimed base
	QuoteAmount    uint64 // unclaimed quote
	OrderCount     uint16
}

func DecodeTraderState(d []byte) (*TraderState, error) {
	if err := check(d, tagTrader, 91, "trader state"); err != nil {
		return nil, err
	}
	return &TraderState{key(d, 8), key(d, 40), u64(d, 72), u64(d, 80), binary.LittleEndian.Uint16(d[88:])}, nil
}

type BookOrder struct {
	Slot                                           uint32
	Seq                                            uint64
	OrderID                                        string
	Trader                                         sol.PublicKey
	Price, Amount, FilledBase, FilledQuote, Escrow uint64
	ExpiresAt, PlacedAt                            int64
	Status                                         string // OPEN or PARTIAL
}

type Book struct {
	Market          sol.PublicKey
	Side            oxly.Side
	Capacity, Count uint32
	Orders          []BookOrder
}

const (
	bookHeader = 56
	slotSize   = 136
)

func DecodeBook(d []byte) (*Book, error) {
	if err := check(d, tagBook, bookHeader, "order book"); err != nil {
		return nil, err
	}
	b := &Book{Market: key(d, 8), Side: oxly.Buy, Capacity: binary.LittleEndian.Uint32(d[44:]), Count: binary.LittleEndian.Uint32(d[48:])}
	if d[40] == 0 {
		b.Side = oxly.Sell
	}
	if uint64(len(d)) < bookHeader+uint64(b.Capacity)*slotSize {
		return nil, oxly.Errorf("invalid_account", "order book account is truncated")
	}
	for slot := uint32(0); slot < b.Capacity; slot++ {
		s := d[bookHeader+int(slot)*slotSize:][:slotSize]
		if s[132] == 0 {
			continue
		}
		o := BookOrder{
			Slot: slot, Seq: u64(s, 120), OrderID: "0x" + hex.EncodeToString(s[:32]), Trader: key(s, 32),
			Price: u64(s, 64), Amount: u64(s, 72), FilledQuote: u64(s, 80), FilledBase: u64(s, 88), Escrow: u64(s, 96),
			ExpiresAt: int64(u64(s, 104)), PlacedAt: int64(u64(s, 112)), Status: "OPEN",
		}
		if b.Side == oxly.Sell {
			o.Escrow = o.Amount
		}
		if s[132] == 2 {
			o.Status = "PARTIAL"
		}
		b.Orders = append(b.Orders, o)
	}
	return b, nil
}

// EvictionAccounts are extra accounts for placing into a nearly full book: the new order then replaces the order that
// expired first, or the worst-priced one, and the program credits that owner. Empty while the book has room.
func EvictionAccounts(program sol.PublicKey, b *Book, now time.Time) []*sol.AccountMeta {
	return evictionAccounts(program, b, now, 5, 5)
}

func evictionAccounts(program sol.PublicKey, b *Book, now time.Time, each, margin int) []*sol.AccountMeta {
	if int64(b.Capacity)-int64(b.Count) > int64(margin) {
		return nil
	}
	var expired []BookOrder
	for _, o := range b.Orders {
		if o.ExpiresAt <= now.Unix()+60 {
			expired = append(expired, o)
		}
	}
	sort.Slice(expired, func(i, j int) bool {
		x, y := expired[i], expired[j]
		return x.ExpiresAt < y.ExpiresAt || x.ExpiresAt == y.ExpiresAt && x.Seq < y.Seq
	})
	worst := append([]BookOrder(nil), b.Orders...)
	sort.Slice(worst, func(i, j int) bool {
		x, y := worst[i], worst[j]
		if x.Price != y.Price {
			return (x.Price > y.Price) == (b.Side == oxly.Sell)
		}
		return x.Seq > y.Seq
	})
	var out []*sol.AccountMeta
	seen := map[sol.PublicKey]bool{}
	for _, o := range append(expired[:min(each, len(expired))], worst[:min(each, len(worst))]...) {
		if !seen[o.Trader] {
			seen[o.Trader] = true
			out = append(out, writable(TraderStateAddress(program, b.Market, o.Trader)))
		}
	}
	return out
}

// -- Instructions -----------------------------------------------------------------------------------------------------

func writable(k sol.PublicKey) *sol.AccountMeta { return sol.NewAccountMeta(k, true, false) }
func readonly(k sol.PublicKey) *sol.AccountMeta { return sol.NewAccountMeta(k, false, false) }

func eventAuthority(program sol.PublicKey) sol.PublicKey {
	return pda(program, []byte("__event_authority"))
}

// PlaceOrderInstruction builds place_ask or place_bid. remaining comes from EvictionAccounts.
func PlaceOrderInstruction(program sol.PublicKey, m *MarketAccount, trader sol.PublicKey, side oxly.Side, orderID string, nonce, price, amount uint64, expiresAt int64, remaining []*sol.AccountMeta) (sol.Instruction, error) {
	id, err := hex.DecodeString(strings.TrimPrefix(orderID, "0x"))
	if err != nil || len(id) != 32 {
		return nil, oxly.Errorf("invalid_argument", "%q is not an order id", orderID)
	}
	tag, book := tagPlaceAsk, m.Asks
	if side == oxly.Buy {
		tag, book = tagPlaceBid, m.Bids
	}
	data := append(append([]byte{}, tag...), id...)
	for _, v := range []uint64{nonce, price, amount, uint64(expiresAt)} {
		data = binary.LittleEndian.AppendUint64(data, v)
	}
	keys := []*sol.AccountMeta{
		sol.NewAccountMeta(trader, true, true), readonly(pda(program, []byte("config"))), readonly(m.BaseMint), readonly(m.QuoteMint), writable(m.Address),
		writable(book), writable(TraderStateAddress(program, m.Address, trader)),
		writable(TokenAccountAddress(trader, m.BaseMint, m.BaseTokenProgram)), writable(TokenAccountAddress(trader, m.QuoteMint, m.QuoteTokenProgram)),
		writable(m.BaseVault), writable(m.QuoteVault), readonly(m.BaseTokenProgram), readonly(m.QuoteTokenProgram),
		readonly(sol.SPLAssociatedTokenAccountProgramID), readonly(sol.SystemProgramID), readonly(eventAuthority(program)), readonly(program),
	}
	return sol.NewInstruction(program, append(keys, remaining...), data), nil
}

// optional is an optional account: the program id stands for "none".
func optional(program sol.PublicKey, k *sol.PublicKey) *sol.AccountMeta {
	if k == nil {
		return readonly(program)
	}
	return writable(*k)
}

// CancelOrderInstruction cancels the order in a slot. With refundTo nil the refund stays as an unclaimed balance, collected later with Settle.
func CancelOrderInstruction(program sol.PublicKey, m *MarketAccount, trader sol.PublicKey, side oxly.Side, slot uint32, seq uint64, refundTo *sol.PublicKey) sol.Instruction {
	book, mint, vault, tokenProgram := m.Asks, m.BaseMint, m.BaseVault, m.BaseTokenProgram
	if side == oxly.Buy {
		book, mint, vault, tokenProgram = m.Bids, m.QuoteMint, m.QuoteVault, m.QuoteTokenProgram
	}
	data := append(append([]byte{}, tagCancel...), side.Index())
	data = binary.LittleEndian.AppendUint32(data, slot)
	data = binary.LittleEndian.AppendUint64(data, seq)
	return sol.NewInstruction(program, []*sol.AccountMeta{
		sol.NewAccountMeta(trader, false, true), writable(m.Address), writable(book), writable(TraderStateAddress(program, m.Address, trader)),
		readonly(mint), writable(vault), optional(program, refundTo), readonly(tokenProgram), readonly(eventAuthority(program)), readonly(program),
	}, data)
}

// SettleInstruction pays out unclaimed balances. A nil account skips that side.
func SettleInstruction(program sol.PublicKey, m *MarketAccount, caller, owner sol.PublicKey, ownerBase, ownerQuote *sol.PublicKey) sol.Instruction {
	return sol.NewInstruction(program, []*sol.AccountMeta{
		sol.NewAccountMeta(caller, false, true), readonly(m.BaseMint), readonly(m.QuoteMint), writable(m.Address), writable(TraderStateAddress(program, m.Address, owner)),
		optional(program, ownerBase), optional(program, ownerQuote), writable(m.BaseVault), writable(m.QuoteVault),
		readonly(m.BaseTokenProgram), readonly(m.QuoteTokenProgram), readonly(eventAuthority(program)), readonly(program),
	}, append([]byte{}, tagSettle...))
}

// CreateTokenAccountInstruction creates the owner's associated token account; it does nothing when it exists.
func CreateTokenAccountInstruction(payer, owner, mint, tokenProgram sol.PublicKey) sol.Instruction {
	return sol.NewInstruction(sol.SPLAssociatedTokenAccountProgramID, []*sol.AccountMeta{
		sol.NewAccountMeta(payer, true, true), writable(TokenAccountAddress(owner, mint, tokenProgram)), readonly(owner), readonly(mint),
		readonly(sol.SystemProgramID), readonly(tokenProgram),
	}, []byte{1})
}

func toU64(v *big.Int, what string) (uint64, error) {
	if v == nil || !v.IsUint64() {
		return 0, oxly.Errorf("invalid_argument", "%s must fit in u64", what)
	}
	return v.Uint64(), nil
}

func programError(text string) string {
	code := -1
	if i := strings.Index(text, "custom program error: 0x"); i >= 0 {
		_, _ = fmt.Sscanf(text[i+len("custom program error: 0x"):], "%x", &code)
	} else if i := strings.Index(text, `"Custom":`); i >= 0 {
		_, _ = fmt.Sscanf(strings.TrimSpace(text[i+len(`"Custom":`):]), "%d", &code)
	}
	switch {
	case code == 1:
		return "insufficient_funds" // SPL Token and System Program: not enough tokens / lamports
	case code >= 6000 && code-6000 < len(ProgramErrors):
		return ProgramErrors[code-6000]
	}
	return ""
}
