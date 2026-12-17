package solana

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"strings"
	"time"

	sol "github.com/gagliardetto/solana-go"
	computebudget "github.com/gagliardetto/solana-go/programs/compute-budget"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"

	oxly "github.com/oxlydev/oxly-sdk-go"
)

// Trader is a wallet on Solana. The private key stays in memory and signs locally. Safe for concurrent use.
type Trader struct {
	Client    *oxly.Client
	RPC       *rpc.Client
	ProgramID sol.PublicKey
	Address   sol.PublicKey
	// Commitment to wait for and read with. Default confirmed.
	Commitment rpc.CommitmentType
	// PriorityFee in micro-lamports per compute unit. Default 0.
	PriorityFee uint64

	key sol.PrivateKey
}

// LoadKeypair reads a key file made by solana-keygen.
func LoadKeypair(path string) (sol.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var nums []uint8ish
	if json.Unmarshal(b, &nums) != nil || len(nums) != 64 {
		return nil, oxly.Errorf("invalid_argument", "%s is not a Solana key file", path)
	}
	k := make(sol.PrivateKey, 64)
	for i, n := range nums {
		k[i] = byte(n)
	}
	return k, nil
}

type uint8ish uint8 // []uint8 would be read as base64

// New creates a trader. rpcURL "" uses the network's public RPC, which is rate limited; use your own for a bot.
func New(ctx context.Context, client *oxly.Client, key sol.PrivateKey, rpcURL string) (*Trader, error) {
	if len(key) != 64 || key.Validate() != nil {
		return nil, oxly.Errorf("invalid_argument", "the private key is not valid") // never show key material
	}
	info, err := client.Info(ctx)
	if err != nil {
		return nil, err
	}
	if info.Type != "solana" {
		return nil, oxly.Errorf("invalid_argument", "%s is not a Solana network, use the evm package", info.Name)
	}
	if rpcURL == "" {
		if len(info.RPCURLs) == 0 {
			return nil, oxly.Errorf("invalid_argument", "%s has no public RPC, pass your own", info.Name)
		}
		rpcURL = info.RPCURLs[0]
	}
	program, err := sol.PublicKeyFromBase58(info.Contracts["oxly"])
	if err != nil {
		return nil, oxly.Errorf("invalid_response", "%s has no program address", info.Name)
	}
	return &Trader{Client: client, RPC: rpc.New(rpcURL), ProgramID: program, Address: key.PublicKey(), Commitment: rpc.CommitmentConfirmed, key: key}, nil
}

// Login logs in with this wallet so Client.Orders, Client.UserTrades and private streams work.
func (t *Trader) Login(ctx context.Context) (*oxly.Session, error) {
	return t.Client.Platform.Login(ctx, t.Address.String(), t.SignMessage)
}

// SignMessage signs text and returns the signature in base58.
func (t *Trader) SignMessage(message string) (string, error) {
	s, err := t.key.Sign([]byte(message))
	return s.String(), err
}

// PreparedOrder is a validated order with its instruction, for example to add to your own transaction.
type PreparedOrder struct {
	*oxly.ResolvedOrder
	OrderID     string
	Account     *MarketAccount
	Instruction sol.Instruction
}

// Prepare builds and validates an order without sending it.
func (t *Trader) Prepare(ctx context.Context, r oxly.OrderRequest) (*PreparedOrder, error) {
	m, err := t.Client.Market(ctx, r.Market)
	if err != nil {
		return nil, err
	}
	o, err := r.Resolve(m, 64)
	if err != nil {
		return nil, err
	}
	price, err := toU64(o.Price, "price")
	if err != nil {
		return nil, err
	}
	amount, err := toU64(o.Amount, "amount")
	if err != nil {
		return nil, err
	}
	account, err := t.MarketAccount(ctx, m)
	if err != nil {
		return nil, err
	}
	id, err := ComputeOrderID(t.Address, account.BaseMint, account.QuoteMint, o.Side, price, amount, o.Nonce, o.ExpiresAt)
	if err != nil {
		return nil, err
	}
	book, err := t.bookOf(ctx, account, o.Side)
	if err != nil {
		return nil, err
	}
	ix, err := PlaceOrderInstruction(t.ProgramID, account, t.Address, o.Side, id, o.Nonce, price, amount, o.ExpiresAt, EvictionAccounts(t.ProgramID, book, time.Now()))
	return &PreparedOrder{o, id, account, ix}, err
}

// PlaceOrder places a limit order and waits for confirmation. One signature, no approval. Slot and Seq are nil when the
// order matched at once and is already gone from the book.
func (t *Trader) PlaceOrder(ctx context.Context, r oxly.OrderRequest) (*oxly.PlacedOrder, error) {
	p, err := t.Prepare(ctx, r)
	if err != nil {
		return nil, err
	}
	hash, err := t.Send(ctx, p.Instruction)
	if err != nil {
		return nil, err
	}
	out := &oxly.PlacedOrder{OrderID: p.OrderID, TxHash: hash, Market: p.Market.Symbol, Side: p.Side, Price: p.Price, Amount: p.Amount, Nonce: p.Nonce, ExpiresAt: p.ExpiresAt}
	if o := t.find(ctx, p.Account, p.Side, p.OrderID); o != nil {
		out.Slot, out.Seq = &o.Slot, &o.Seq
	}
	return out, nil
}

func (t *Trader) find(ctx context.Context, a *MarketAccount, side oxly.Side, id string) *BookOrder {
	b, err := t.bookOf(ctx, a, side)
	if err != nil {
		return nil
	}
	for i := len(b.Orders) - 1; i >= 0; i-- {
		if o := &b.Orders[i]; strings.EqualFold(o.OrderID, id) && o.Trader == t.Address {
			return o
		}
	}
	return nil
}

// CancelOrder cancels an order by its id and returns the transaction signature. The remaining escrow goes back to the wallet.
func (t *Trader) CancelOrder(ctx context.Context, market string, side oxly.Side, orderID string) (string, error) {
	if side != oxly.Buy && side != oxly.Sell {
		return "", oxly.Errorf("invalid_argument", "side must be \"buy\" or \"sell\"")
	}
	a, err := t.account(ctx, market)
	if err != nil {
		return "", err
	}
	b, err := t.bookOf(ctx, a, side)
	if err != nil {
		return "", err
	}
	for _, o := range b.Orders {
		if strings.EqualFold(o.OrderID, orderID) && o.Trader == t.Address {
			mint, program := a.BaseMint, a.BaseTokenProgram
			if side == oxly.Buy {
				mint, program = a.QuoteMint, a.QuoteTokenProgram
			}
			to := TokenAccountAddress(t.Address, mint, program)
			return t.Send(ctx, CreateTokenAccountInstruction(t.Address, t.Address, mint, program),
				CancelOrderInstruction(t.ProgramID, a, t.Address, side, o.Slot, o.Seq, &to))
		}
	}
	return "", oxly.Errorf("OrderNotFound", "the order is not in the book any more")
}

// Settlement is the result of Settle.
type Settlement struct {
	TxHash      string
	Base, Quote uint64
}

// Settle collects unclaimed balances of a market (refunds of expired or replaced orders). nil when there is nothing.
func (t *Trader) Settle(ctx context.Context, market string) (*Settlement, error) {
	a, err := t.account(ctx, market)
	if err != nil {
		return nil, err
	}
	s, err := t.stateOf(ctx, a)
	if err != nil || s == nil || (s.BaseAmount == 0 && s.QuoteAmount == 0) {
		return nil, err
	}
	var ixs []sol.Instruction
	target := func(amount uint64, mint, program sol.PublicKey) *sol.PublicKey {
		if amount == 0 {
			return nil
		}
		ixs = append(ixs, CreateTokenAccountInstruction(t.Address, t.Address, mint, program))
		to := TokenAccountAddress(t.Address, mint, program)
		return &to
	}
	base, quote := target(s.BaseAmount, a.BaseMint, a.BaseTokenProgram), target(s.QuoteAmount, a.QuoteMint, a.QuoteTokenProgram)
	hash, err := t.Send(ctx, append(ixs, SettleInstruction(t.ProgramID, a, t.Address, t.Address, base, quote))...)
	if err != nil {
		return nil, err
	}
	return &Settlement{hash, s.BaseAmount, s.QuoteAmount}, nil
}

// -- Reads ------------------------------------------------------------------------------------------------------------

// Book is one side of the book straight from the chain.
func (t *Trader) Book(ctx context.Context, market string, side oxly.Side) (*Book, error) {
	a, err := t.account(ctx, market)
	if err != nil {
		return nil, err
	}
	return t.bookOf(ctx, a, side)
}

// TraderState has unclaimed balances and the open order count, nil before the first order in this market.
func (t *Trader) TraderState(ctx context.Context, market string) (*TraderState, error) {
	a, err := t.account(ctx, market)
	if err != nil {
		return nil, err
	}
	return t.stateOf(ctx, a)
}

// Balance is the raw token balance of the wallet's associated token account.
func (t *Trader) Balance(ctx context.Context, mint string) (uint64, error) {
	m, err := sol.PublicKeyFromBase58(mint)
	if err != nil {
		return 0, oxly.Errorf("invalid_argument", "%q is not a mint address", mint)
	}
	info, err := t.accountInfo(ctx, m)
	if err != nil {
		return 0, err
	}
	if info == nil {
		return 0, oxly.Errorf("invalid_argument", "mint %s does not exist", mint)
	}
	acc, err := t.accountInfo(ctx, TokenAccountAddress(t.Address, m, info.Owner))
	if err != nil || acc == nil {
		return 0, err
	}
	d := acc.Data.GetBinary()
	if len(d) < 72 {
		return 0, oxly.Errorf("invalid_account", "not a token account")
	}
	return u64(d, 64), nil
}

func (t *Trader) MarketAccount(ctx context.Context, m *oxly.Market) (*MarketAccount, error) {
	base, err := sol.PublicKeyFromBase58(m.Base.Address)
	if err != nil {
		return nil, oxly.Errorf("invalid_response", "%s has no valid base mint", m.Symbol)
	}
	quote, err := sol.PublicKeyFromBase58(m.Quote.Address)
	if err != nil {
		return nil, oxly.Errorf("invalid_response", "%s has no valid quote mint", m.Symbol)
	}
	address := MarketAddress(t.ProgramID, base, quote)
	d, err := t.data(ctx, address)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, oxly.Errorf("market_not_found", "%s does not exist on chain", m.Symbol)
	}
	return DecodeMarket(address, d)
}

func (t *Trader) account(ctx context.Context, market string) (*MarketAccount, error) {
	m, err := t.Client.Market(ctx, market)
	if err != nil {
		return nil, err
	}
	return t.MarketAccount(ctx, m)
}

func (t *Trader) stateOf(ctx context.Context, a *MarketAccount) (*TraderState, error) {
	d, err := t.data(ctx, TraderStateAddress(t.ProgramID, a.Address, t.Address))
	if err != nil || d == nil {
		return nil, err
	}
	return DecodeTraderState(d)
}

func (t *Trader) bookOf(ctx context.Context, a *MarketAccount, side oxly.Side) (*Book, error) {
	address := a.Bids
	if side == oxly.Sell {
		address = a.Asks
	}
	d, err := t.data(ctx, address)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, oxly.Errorf("invalid_account", "order book account not found")
	}
	return DecodeBook(d)
}

func (t *Trader) data(ctx context.Context, address sol.PublicKey) ([]byte, error) {
	a, err := t.accountInfo(ctx, address)
	if err != nil || a == nil {
		return nil, err
	}
	return a.Data.GetBinary(), nil
}

func (t *Trader) accountInfo(ctx context.Context, address sol.PublicKey) (*rpc.Account, error) {
	r, err := read(ctx, func() (*rpc.GetAccountInfoResult, error) {
		r, err := t.RPC.GetAccountInfoWithOpts(ctx, address, &rpc.GetAccountInfoOpts{Encoding: sol.EncodingBase64, Commitment: t.Commitment})
		if errors.Is(err, rpc.ErrNotFound) {
			return nil, nil
		}
		return r, err
	})
	if err != nil || r == nil {
		return nil, err
	}
	return r.Value, nil
}

// -- Sending ----------------------------------------------------------------------------------------------------------

// Send signs and sends a transaction, and sends it again until it is confirmed or expired.
func (t *Trader) Send(ctx context.Context, instructions ...sol.Instruction) (string, error) {
	ixs := []sol.Instruction{computebudget.NewSetComputeUnitLimitInstruction(400_000).Build()}
	if t.PriorityFee > 0 {
		ixs = append(ixs, computebudget.NewSetComputeUnitPriceInstruction(t.PriorityFee).Build())
	}
	latest, err := read(ctx, func() (*rpc.GetLatestBlockhashResult, error) { return t.RPC.GetLatestBlockhash(ctx, t.Commitment) })
	if err != nil {
		return "", err
	}
	tx, err := sol.NewTransaction(append(ixs, instructions...), latest.Value.Blockhash, sol.TransactionPayer(t.Address))
	if err != nil {
		return "", oxly.Errorf("invalid_argument", "cannot build the transaction: %v", err)
	}
	sigs, err := tx.Sign(func(k sol.PublicKey) *sol.PrivateKey {
		if k == t.Address {
			return &t.key
		}
		return nil
	})
	if err != nil {
		return "", oxly.Errorf("invalid_argument", "cannot sign the transaction: %v", err)
	}
	signature := sigs[0]
	hash := signature.String()
	// The same signed bytes can land only once, so sending them again is safe.
	if _, err := read(ctx, func() (sol.Signature, error) {
		s, err := t.RPC.SendTransactionWithOpts(ctx, tx, rpc.TransactionOpts{PreflightCommitment: t.Commitment, MaxRetries: new(uint)})
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "already been processed") {
			return signature, nil
		}
		return s, err
	}); err != nil {
		if e := new(oxly.Error); errors.As(err, &e) && e.Code == "rpc_error" {
			e.TxHash = hash
		}
		return "", err
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for i := 0; ; i++ {
		if err := sleep(ctx, time.Second); err != nil {
			return "", &oxly.Error{Code: "receipt_timeout", Message: "transaction " + hash + " was sent but is not confirmed yet; check it before sending again", TxHash: hash, Err: err}
		}
		// A hiccup of the RPC must not hide the result of a transaction that was already sent.
		var st *rpc.SignatureStatusesResult
		res, err := t.RPC.GetSignatureStatuses(ctx, false, signature)
		known := err == nil || errors.Is(err, rpc.ErrNotFound)
		if err == nil && len(res.Value) > 0 {
			st = res.Value[0]
		}
		if st != nil {
			if st.Err != nil {
				b, _ := json.Marshal(st.Err)
				code := programError(string(b))
				if code == "" {
					code = "tx_reverted"
				}
				return "", &oxly.Error{Code: code, Message: "transaction " + hash + " failed", TxHash: hash}
			}
			if st.ConfirmationStatus == rpc.ConfirmationStatusFinalized || (st.ConfirmationStatus == rpc.ConfirmationStatusConfirmed && t.Commitment != rpc.CommitmentFinalized) {
				return hash, nil
			}
			continue
		}
		if i%2 == 1 {
			_, _ = t.RPC.SendTransactionWithOpts(ctx, tx, rpc.TransactionOpts{SkipPreflight: true, MaxRetries: new(uint)})
		}
		if known && i%5 == 4 {
			// Past the last valid block plus a margin for a lagging node, it can no longer land.
			if h, err := t.RPC.GetBlockHeight(ctx, t.Commitment); err == nil && h > latest.Value.LastValidBlockHeight+20 {
				return "", &oxly.Error{Code: "tx_expired", Message: "transaction " + hash + " expired without being included, it is safe to send again", TxHash: hash}
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// read runs an RPC call, again when the node was only busy or unreachable.
func read[T any](ctx context.Context, f func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		v, err := f()
		if err == nil {
			return v, nil
		}
		if ctx.Err() != nil {
			return v, ctx.Err()
		}
		var re *jsonrpc.RPCError
		answered := errors.As(err, &re) && re.Code != 429 && re.Code != -32005
		if attempt == 4 || answered {
			return v, rpcError(err)
		}
		if err := sleep(ctx, 500*time.Millisecond<<attempt); err != nil {
			return v, err
		}
	}
}

func rpcError(err error) error {
	var re *jsonrpc.RPCError
	if !errors.As(err, &re) {
		return oxly.Errorf("rpc_error", "the RPC does not answer") // the cause can contain a URL with an API key
	}
	b, _ := json.Marshal(re.Data)
	text := re.Message + "\n" + string(b)
	if code := programError(text); code != "" {
		return &oxly.Error{Code: code, Message: "the program refused: " + code, Err: err}
	}
	low := strings.ToLower(text)
	for _, s := range []string{"insufficient funds", "insufficient lamports", "no record of a prior credit"} {
		if strings.Contains(low, s) {
			return &oxly.Error{Code: "insufficient_funds", Message: "not enough SOL for the fee and account rent", Err: err}
		}
	}
	return &oxly.Error{Code: "rpc_error", Message: re.Message, Err: err}
}

// Raw converts a u64 amount for OrderRequest.RawPrice and RawAmount.
func Raw(v uint64) *big.Int { return new(big.Int).SetUint64(v) }
