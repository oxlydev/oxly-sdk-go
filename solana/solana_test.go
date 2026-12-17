package solana

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	sol "github.com/gagliardetto/solana-go"

	oxly "github.com/oxlydev/oxly-sdk-go"
)

type instruction struct {
	Data string
	Keys [][3]any
}

func serialize(t *testing.T, i sol.Instruction) instruction {
	d, err := i.Data()
	if err != nil {
		t.Fatal(err)
	}
	out := instruction{Data: hex.EncodeToString(d)}
	b := func(v bool) any {
		if v {
			return 1.0
		}
		return 0.0
	}
	for _, a := range i.Accounts() {
		out.Keys = append(out.Keys, [3]any{a.PublicKey.String(), b(a.IsSigner), b(a.IsWritable)})
	}
	return out
}

func TestVectors(t *testing.T) {
	raw, err := os.ReadFile("../testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Solana struct {
			ProgramID, Trader, BaseMint, QuoteMint, Market string
			Price, Amount, Nonce, ExpiresAt                string
			OrderIDs                                       map[string]string
			Instructions                                   map[string]instruction
			MarketAccount, TraderState, Book               string
			Evictions                                      []string
			EvictionNow                                    int64
		}
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	v := f.Solana
	bin := func(s string) []byte { b, _ := hex.DecodeString(s); return b }
	n := func(s string) uint64 { x, _ := strconv.ParseUint(s, 10, 64); return x }
	program, trader := sol.MustPublicKeyFromBase58(v.ProgramID), sol.MustPublicKeyFromBase58(v.Trader)
	m, err := DecodeMarket(sol.MustPublicKeyFromBase58(v.Market), bin(v.MarketAccount))
	if err != nil {
		t.Fatal(err)
	}
	if m.BaseMint.String() != v.BaseMint || m.QuoteMint.String() != v.QuoteMint || MarketAddress(program, m.BaseMint, m.QuoteMint).String() != v.Market ||
		m.BaseDecimals != 9 || m.QuoteDecimals != 6 || m.PricePrecision != 2 || m.AmountPrecision != 4 || !m.Active || m.MinBaseAmount != 1000000 || m.MinQuoteAmount != 100000 || m.NextSeq != 4294967399 {
		t.Errorf("%+v", m)
	}
	s, err := DecodeTraderState(bin(v.TraderState))
	if err != nil || s.Trader != trader || s.BaseAmount != 11 || s.QuoteAmount != 22 || s.OrderCount != 3 {
		t.Errorf("%+v %v", s, err)
	}
	if _, err := DecodeBook(bin(v.TraderState)); oxly.Code(err) != "invalid_account" {
		t.Error(err)
	}
	same := func(name string, i sol.Instruction) {
		t.Helper()
		if got := serialize(t, i); !reflect.DeepEqual(got, v.Instructions[name]) {
			t.Errorf("%s\n got %v\nwant %v", name, got, v.Instructions[name])
		}
	}
	price, amount, nonce, expires := n(v.Price), n(v.Amount), n(v.Nonce), int64(n(v.ExpiresAt))
	for side, name := range map[oxly.Side]string{oxly.Sell: "placeAsk", oxly.Buy: "placeBid"} {
		id, err := ComputeOrderID(trader, m.BaseMint, m.QuoteMint, side, price, amount, nonce, expires)
		if err != nil || id != v.OrderIDs[string(side)] {
			t.Errorf("%s id %s", side, id)
		}
		i, err := PlaceOrderInstruction(program, m, trader, side, id, nonce, price, amount, expires, nil)
		if err != nil {
			t.Fatal(err)
		}
		same(name, i)
	}
	ata, qata := TokenAccountAddress(trader, m.BaseMint, m.BaseTokenProgram), TokenAccountAddress(trader, m.QuoteMint, m.QuoteTokenProgram)
	same("cancelAsk", CancelOrderInstruction(program, m, trader, oxly.Sell, 7, 4294967301, &ata))
	same("cancelBidNoAccount", CancelOrderInstruction(program, m, trader, oxly.Buy, 7, 4294967301, nil))
	same("settleQuote", SettleInstruction(program, m, trader, trader, nil, &qata))
	same("createTokenAccount", CreateTokenAccountInstruction(trader, trader, m.QuoteMint, m.QuoteTokenProgram))

	b, err := DecodeBook(bin(v.Book))
	if err != nil || b.Side != oxly.Sell || b.Capacity != 8 || b.Count != 6 || len(b.Orders) != 6 {
		t.Fatalf("%+v %v", b, err)
	}
	if o := b.Orders[1]; o.Slot != 1 || o.Price != 950 || o.Amount != 1000 || o.FilledBase != 400 || o.FilledQuote != 30 || o.Status != "PARTIAL" || o.Seq != 6 || o.ExpiresAt != 1800000000 || o.Escrow != 1000 {
		t.Errorf("%+v", o)
	}
	var got []string
	for _, a := range evictionAccounts(program, b, time.Unix(v.EvictionNow, 0), 2, 5) {
		got = append(got, a.PublicKey.String())
	}
	if !reflect.DeepEqual(got, v.Evictions) {
		t.Errorf("evictions %v, want %v", got, v.Evictions)
	}
	b.Capacity = 100
	if EvictionAccounts(program, b, time.Now()) != nil {
		t.Error("a book with room needs no extra accounts")
	}
}

func TestProgramError(t *testing.T) {
	for text, want := range map[string]string{
		"Transaction simulation failed: custom program error: 0x1770": ProgramErrors[0],
		`{"InstructionError":[2,{"Custom":6001}]}`:                    ProgramErrors[1],
		"custom program error: 0x1":                                   "insufficient_funds",
		"custom program error: 0xffff":                                "",
		`{"InstructionError":[0,"InvalidAccountData"]}`:               "",
	} {
		if got := programError(text); got != want {
			t.Errorf("%s: %q", text, got)
		}
	}
}

func TestLoadKeypair(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k.json")
	k := sol.NewWallet().PrivateKey
	nums := make([]int, 64)
	for i := range nums {
		nums[i] = int(k[i])
	}
	b, _ := json.Marshal(nums)
	_ = os.WriteFile(p, b, 0o600)
	if got, err := LoadKeypair(p); err != nil || got.PublicKey() != k.PublicKey() {
		t.Error(err)
	}
	_ = os.WriteFile(p, []byte(`"secret"`), 0o600)
	if _, err := LoadKeypair(p); oxly.Code(err) != "invalid_argument" || strings.Contains(err.Error(), "secret") {
		t.Error(err)
	}
}
