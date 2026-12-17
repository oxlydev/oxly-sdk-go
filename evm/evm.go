// Package evm trades on BSC and Arbitrum, straight to the contract from your wallet.
package evm

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	oxly "github.com/oxlydev/oxly-sdk-go"
)

//go:embed oxly.abi.json
var oxlyJSON []byte

//go:embed erc20.abi.json
var erc20JSON []byte

var (
	// OxlyABI is the trading part of the Oxly contract with every custom error.
	OxlyABI = mustABI(oxlyJSON)
	// ERC20ABI has the token functions the SDK uses.
	ERC20ABI = mustABI(erc20JSON)

	// Native is the native coin (BNB, ETH) in the contract.
	Native = common.Address{}
	// MaxUint256 is an unlimited approval.
	MaxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
)

func mustABI(b []byte) abi.ABI {
	a, err := abi.JSON(bytes.NewReader(b))
	if err != nil {
		panic(err)
	}
	return a
}

// ApproveMode says what to do when the contract may not yet move the escrow token.
type ApproveMode int

const (
	ApproveExact ApproveMode = iota // approve only this order's amount (default)
	ApproveMax                      // approve once for all later orders
	ApproveNever                    // fail with allowance_too_low
)

// Trader is a wallet on BSC or Arbitrum. The private key stays in memory and signs locally. Safe for concurrent use.
type Trader struct {
	Client   *oxly.Client
	RPC      *ethclient.Client
	Contract common.Address
	Address  common.Address
	// Approve is used by PlaceOrder.
	Approve ApproveMode
	// Relay is gasless trading with OXG, on networks that have it (BSC).
	Relay *Relay

	key     *ecdsa.PrivateKey
	chainID *big.Int
	mu      sync.Mutex
	last    uint64
	lastAt  time.Time
}

// New creates a trader from a hex private key. rpcURL "" uses the network's public RPC; use your own for a bot.
func New(ctx context.Context, client *oxly.Client, privateKey, rpcURL string) (*Trader, error) {
	key, err := crypto.HexToECDSA(strings.TrimPrefix(privateKey, "0x"))
	if err != nil {
		return nil, oxly.Errorf("invalid_argument", "the private key is not valid") // never show key material
	}
	info, err := client.Info(ctx)
	if err != nil {
		return nil, err
	}
	if info.Type != "evm" {
		return nil, oxly.Errorf("invalid_argument", "%s is not an EVM network, use the solana package", info.Name)
	}
	if rpcURL == "" {
		if len(info.RPCURLs) == 0 {
			return nil, oxly.Errorf("invalid_argument", "%s has no public RPC, pass your own", info.Name)
		}
		rpcURL = info.RPCURLs[0]
	}
	if !common.IsHexAddress(info.Contracts["oxly"]) {
		return nil, oxly.Errorf("invalid_response", "%s has no contract address", info.Name)
	}
	conn, err := ethclient.DialContext(ctx, rpcURL)
	if err != nil {
		return nil, oxly.Errorf("rpc_error", "cannot open the RPC") // the cause can contain a URL with an API key
	}
	t := &Trader{Client: client, RPC: conn, Contract: common.HexToAddress(info.Contracts["oxly"]), Address: crypto.PubkeyToAddress(key.PublicKey),
		key: key, chainID: big.NewInt(client.Network.ChainID)}
	t.Relay = &Relay{t: t, domains: map[common.Address]*tokenDomain{}}
	id, err := read(ctx, func() (*big.Int, error) { return conn.ChainID(ctx) })
	if err != nil {
		return nil, err
	}
	if id.Cmp(t.chainID) != 0 {
		return nil, oxly.Errorf("wrong_chain", "the RPC serves chain %s, expected %s", id, t.chainID)
	}
	return t, nil
}

// Login logs in with this wallet so Client.Orders, Client.UserTrades and private streams work.
func (t *Trader) Login(ctx context.Context) (*oxly.Session, error) {
	return t.Client.Platform.Login(ctx, t.Address.Hex(), t.SignMessage)
}

// SignMessage is personal_sign.
func (t *Trader) SignMessage(message string) (string, error) {
	return t.signHash(accounts.TextHash([]byte(message)))
}

func (t *Trader) signHash(hash []byte) (string, error) {
	sig, err := crypto.Sign(hash, t.key)
	if err != nil {
		return "", err
	}
	sig[64] += 27
	return "0x" + hex.EncodeToString(sig), nil
}

// prepared is a validated order with its addresses and id.
type prepared struct {
	*oxly.ResolvedOrder
	base, quote common.Address
	id          common.Hash
}

func (o *prepared) escrowToken() common.Address {
	if o.Side == oxly.Buy {
		return o.quote
	}
	return o.base
}
func (o *prepared) escrow() *big.Int { return o.Market.Escrow(o.Side, o.Price, o.Amount) }
func (o *prepared) result(txHash string) *oxly.PlacedOrder {
	return &oxly.PlacedOrder{OrderID: o.id.Hex(), TxHash: txHash, Market: o.Market.Symbol, Side: o.Side, Price: o.Price, Amount: o.Amount, Nonce: o.Nonce, ExpiresAt: o.ExpiresAt}
}

func (t *Trader) prepare(ctx context.Context, r oxly.OrderRequest) (*prepared, error) {
	m, err := t.Client.Market(ctx, r.Market)
	if err != nil {
		return nil, err
	}
	o, err := r.Resolve(m, 128)
	if err != nil {
		return nil, err
	}
	p := &prepared{ResolvedOrder: o, base: common.HexToAddress(m.Base.Address), quote: common.HexToAddress(m.Quote.Address)}
	id, err := oxly.ComputeOrderID(t.Address[:], p.base[:], p.quote[:], o.Side, o.Price, o.Amount, new(big.Int).SetUint64(o.Nonce), o.ExpiresAt)
	p.id = common.HexToHash(id)
	return p, err
}

// PlaceOrder places a limit order and waits for the receipt. It checks the market rules first, approves the escrow token
// when needed (a separate transaction) and simulates the call, so an invalid order fails before any gas is spent.
func (t *Trader) PlaceOrder(ctx context.Context, r oxly.OrderRequest) (*oxly.PlacedOrder, error) {
	o, err := t.prepare(ctx, r)
	if err != nil {
		return nil, err
	}
	value := new(big.Int)
	if o.escrowToken() == Native {
		value = o.escrow()
	} else if err := t.ensureAllowance(ctx, o.escrowToken(), o.escrow(), t.Approve); err != nil {
		return nil, err
	}
	nonce, expires := new(big.Int).SetUint64(o.Nonce), big.NewInt(o.ExpiresAt)
	var data []byte
	switch {
	case o.Side == oxly.Sell && o.base == Native:
		data, err = OxlyABI.Pack("placeAskNative", o.id, nonce, o.quote, o.Price, expires)
	case o.Side == oxly.Sell:
		data, err = OxlyABI.Pack("placeAskToken", o.id, nonce, o.base, o.quote, o.Price, o.Amount, expires)
	default:
		data, err = OxlyABI.Pack("placeBid", o.id, nonce, o.base, o.quote, o.Price, o.Amount, expires)
	}
	if err != nil {
		return nil, err
	}
	rc, err := t.send(ctx, t.Contract, value, data)
	if err != nil {
		return nil, err
	}
	out := o.result(rc.TxHash.Hex())
	event := OxlyABI.Events["OrderPlaced"]
	for _, l := range rc.Logs {
		if l.Address == t.Contract && len(l.Topics) > 1 && l.Topics[0] == event.ID && l.Topics[1] == o.id {
			if v, err := event.Inputs.NonIndexed().Unpack(l.Data); err == nil {
				if n, ok := v[len(v)-1].(*big.Int); ok {
					seq := n.Uint64()
					out.Seq = &seq
				}
			}
		}
	}
	return out, nil
}

// CancelOrder cancels an order by its id and returns the transaction hash. The remaining escrow goes back to the wallet.
// It works while the exchange is paused.
func (t *Trader) CancelOrder(ctx context.Context, orderID string) (string, error) {
	id, err := parseID(orderID)
	if err != nil {
		return "", err
	}
	data, err := OxlyABI.Pack("cancelOrder", id)
	if err != nil {
		return "", err
	}
	rc, err := t.send(ctx, t.Contract, new(big.Int), data)
	if err != nil {
		return "", err
	}
	return rc.TxHash.Hex(), nil
}

// OnChainOrder is an order read from the contract.
type OnChainOrder struct {
	Trader      common.Address
	Side        oxly.Side
	Status      string // OPEN, PARTIAL, FILLED, CANCELLED
	BaseToken   common.Address
	QuoteToken  common.Address
	Price       *big.Int
	Amount      *big.Int
	FilledBase  *big.Int
	FilledQuote *big.Int
	Escrow      *big.Int
	ExpiresAt   int64
	Seq         uint64
}

// orderTuple mirrors the struct of the contract.
type orderTuple struct {
	Trader       common.Address
	Side         uint8
	Status       uint8
	BaseDecimals uint8
	BaseToken    common.Address
	ExpiresAt    *big.Int
	Seq          *big.Int
	QuoteToken   common.Address
	Price        *big.Int
	Amount       *big.Int
	Filled       *big.Int
	BaseFilled   *big.Int
	EscrowAmount *big.Int
}

// GetOrder reads an order from the contract, or nil when it never existed. A filled or cancelled order keeps only Trader,
// Side and Status; its history is in Client.Orders.
func (t *Trader) GetOrder(ctx context.Context, orderID string) (*OnChainOrder, error) {
	id, err := parseID(orderID)
	if err != nil {
		return nil, err
	}
	v, err := t.call(ctx, OxlyABI, t.Contract, "getOrder", id)
	if err != nil {
		return nil, err
	}
	o := *abi.ConvertType(v[0], new(orderTuple)).(*orderTuple)
	if o.Trader == Native {
		return nil, nil
	}
	out := &OnChainOrder{o.Trader, oxly.Sell, "", o.BaseToken, o.QuoteToken, o.Price, o.Amount, o.BaseFilled, o.Filled, o.Amount, o.ExpiresAt.Int64(), o.Seq.Uint64()}
	if o.Side == 1 {
		out.Side, out.Escrow = oxly.Buy, o.EscrowAmount
	}
	if names := []string{"OPEN", "PARTIAL", "FILLED", "CANCELLED"}; int(o.Status) < len(names) {
		out.Status = names[o.Status]
	}
	return out, nil
}

// Paused reports whether trading is paused. Cancelling still works.
func (t *Trader) Paused(ctx context.Context) (bool, error) {
	v, err := t.call(ctx, OxlyABI, t.Contract, "paused")
	if err != nil {
		return false, err
	}
	return v[0].(bool), nil
}

// Balance is the raw balance of a token, or of the native coin for the zero address.
func (t *Trader) Balance(ctx context.Context, token common.Address) (*big.Int, error) {
	if token == Native {
		return read(ctx, func() (*big.Int, error) { return t.RPC.BalanceAt(ctx, t.Address, nil) })
	}
	return t.callInt(ctx, token, "balanceOf", t.Address)
}

// Allowance is how much of a token the spender may move. Use Trader.Contract for the exchange.
func (t *Trader) Allowance(ctx context.Context, token, spender common.Address) (*big.Int, error) {
	if token == Native {
		return MaxUint256, nil
	}
	return t.callInt(ctx, token, "allowance", t.Address, spender)
}

// ApproveToken lets spender move a token and returns the transaction hash. Amount 0 revokes, MaxUint256 is unlimited.
func (t *Trader) ApproveToken(ctx context.Context, token, spender common.Address, amount *big.Int) (string, error) {
	data, err := ERC20ABI.Pack("approve", spender, amount)
	if err != nil {
		return "", err
	}
	rc, err := t.send(ctx, token, new(big.Int), data)
	if err != nil {
		return "", err
	}
	return rc.TxHash.Hex(), nil
}

func (t *Trader) ensureAllowance(ctx context.Context, token common.Address, needed *big.Int, mode ApproveMode) error {
	have, err := t.Allowance(ctx, token, t.Contract)
	if err != nil || have.Cmp(needed) >= 0 {
		return err
	}
	if mode == ApproveNever {
		return oxly.Errorf("allowance_too_low", "approve %s first", token)
	}
	balance, err := t.Balance(ctx, token)
	if err != nil {
		return err
	}
	if balance.Cmp(needed) < 0 {
		return oxly.Errorf("ERC20InsufficientBalance", "not enough balance for this order")
	}
	amount := needed
	if mode == ApproveMax {
		amount = MaxUint256
	}
	if _, err := t.ApproveToken(ctx, token, t.Contract, amount); err != nil {
		return err
	}
	// Public RPCs are load balanced: wait until the node we read from has the approval too.
	for i := 0; i < 20; i++ {
		if have, err := t.Allowance(ctx, token, t.Contract); err == nil && have.Cmp(needed) >= 0 {
			return nil
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func (t *Trader) callInt(ctx context.Context, token common.Address, method string, args ...any) (*big.Int, error) {
	v, err := t.call(ctx, ERC20ABI, token, method, args...)
	if err != nil {
		return nil, err
	}
	return v[0].(*big.Int), nil
}

func (t *Trader) call(ctx context.Context, a abi.ABI, to common.Address, method string, args ...any) ([]any, error) {
	data, err := a.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	out, err := read(ctx, func() ([]byte, error) {
		return t.RPC.CallContract(ctx, ethereum.CallMsg{From: t.Address, To: &to, Data: data}, nil)
	})
	if err != nil {
		return nil, err
	}
	v, err := a.Unpack(method, out)
	if err != nil {
		return nil, oxly.Errorf("invalid_response", "%s of %s gave an unexpected answer", method, to)
	}
	return v, nil
}

// send simulates, signs, sends and waits for the receipt.
func (t *Trader) send(ctx context.Context, to common.Address, value *big.Int, data []byte) (*types.Receipt, error) {
	hash, err := t.submit(ctx, to, value, data)
	if err != nil {
		return nil, err
	}
	rc, err := t.WaitForReceipt(ctx, hash)
	if err != nil {
		return nil, err
	}
	if rc.Status != types.ReceiptStatusSuccessful {
		return nil, &oxly.Error{Code: "tx_reverted", Message: "transaction " + hash.Hex() + " reverted", TxHash: hash.Hex()}
	}
	return rc, nil
}

func (t *Trader) submit(ctx context.Context, to common.Address, value *big.Int, data []byte) (common.Hash, error) {
	t.mu.Lock() // concurrent calls must not fight over the account nonce
	defer t.mu.Unlock()
	none := common.Hash{}
	msg := ethereum.CallMsg{From: t.Address, To: &to, Value: value, Data: data}
	// The call gives the contract's error; some nodes drop it from the gas estimate.
	if _, err := read(ctx, func() ([]byte, error) { return t.RPC.PendingCallContract(ctx, msg) }); err != nil {
		return none, err
	}
	gas, err := read(ctx, func() (uint64, error) { return t.RPC.EstimateGas(ctx, msg) })
	if err != nil {
		return none, err
	}
	head, err := read(ctx, func() (*types.Header, error) { return t.RPC.HeaderByNumber(ctx, nil) })
	if err != nil {
		return none, err
	}
	tip, err := read(ctx, func() (*big.Int, error) { return t.RPC.SuggestGasTipCap(ctx) })
	if err != nil {
		return none, err
	}
	nonce, err := read(ctx, func() (uint64, error) { return t.RPC.PendingNonceAt(ctx, t.Address) })
	if err != nil {
		return none, err
	}
	if time.Since(t.lastAt) < 30*time.Second && nonce <= t.last { // a lagging node may not know our previous transaction yet
		nonce = t.last + 1
	}
	base := head.BaseFee
	if base == nil {
		base = new(big.Int)
	}
	tx, err := types.SignNewTx(t.key, types.LatestSignerForChainID(t.chainID), &types.DynamicFeeTx{
		ChainID: t.chainID, Nonce: nonce, To: &to, Value: value, Data: data, Gas: gas * 12 / 10,
		GasTipCap: tip, GasFeeCap: new(big.Int).Add(tip, new(big.Int).Mul(base, big.NewInt(2))),
	})
	if err != nil {
		return none, err
	}
	// Sending the same bytes again is harmless, so a dropped connection is retried without risking a second order.
	maybeSent := false
	for attempt := 0; ; attempt++ {
		err := t.RPC.SendTransaction(ctx, tx)
		if err == nil || knownTx.MatchString(err.Error()) || (maybeSent && strings.Contains(err.Error(), "nonce too low")) {
			break
		}
		if !transient(err) {
			return none, rpcError(err)
		}
		maybeSent = true
		if attempt == 4 || sleep(ctx, 500*time.Millisecond<<attempt) != nil {
			h := tx.Hash().Hex()
			return none, &oxly.Error{Code: "rpc_error", Message: "the RPC failed; transaction " + h + " may have been sent, check it before sending again", TxHash: h}
		}
	}
	t.last, t.lastAt = nonce, time.Now()
	return tx.Hash(), nil
}

// WaitForReceipt waits up to 3 minutes, or until ctx ends.
func (t *Trader) WaitForReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	for {
		// A hiccup of the RPC must not hide the result of a transaction that was already sent.
		if rc, err := t.RPC.TransactionReceipt(ctx, hash); err == nil {
			return rc, nil
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return nil, &oxly.Error{Code: "receipt_timeout", Message: "transaction " + hash.Hex() + " was sent but is not confirmed yet; check it before sending again", TxHash: hash.Hex(), Err: err}
		}
	}
}

// -- Helpers ----------------------------------------------------------------------------------------------------------

func parseID(id string) (common.Hash, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(id, "0x"))
	if err != nil || len(b) != 32 {
		return common.Hash{}, oxly.Errorf("invalid_argument", "%q is not an order id", id)
	}
	return common.BytesToHash(b), nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

var (
	knownTx = regexp.MustCompile(`(?i)already known|already imported|known transaction`)
	busy    = regexp.MustCompile(`(?i)backend|rate limit|limit exceeded|too many requests|timed? ?out|temporar|unavailable|header not found`)
)

// transient is trouble of the RPC itself, as opposed to an answer about our call.
func transient(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var re rpc.Error
	if errors.As(err, &re) {
		return re.ErrorCode() == -32005 || re.ErrorCode() == -32603 || busy.MatchString(re.Error())
	}
	return !errors.Is(err, ethereum.NotFound) // no JSON-RPC answer: connection or HTTP failure
}

// read runs an RPC read, again when the node was only busy or unreachable.
func read[T any](ctx context.Context, f func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		v, err := f()
		if err == nil {
			return v, nil
		}
		if ctx.Err() != nil {
			return v, ctx.Err()
		}
		if attempt == 4 || !transient(err) || revertData(err) != nil {
			return v, rpcError(err)
		}
		if err := sleep(ctx, 250*time.Millisecond<<attempt); err != nil {
			return v, err
		}
	}
}

func revertData(err error) []byte {
	var de rpc.DataError
	if errors.As(err, &de) {
		if s, ok := de.ErrorData().(string); ok {
			if b, err := hex.DecodeString(strings.TrimPrefix(s, "0x")); err == nil && len(b) >= 4 {
				return b
			}
		}
	}
	return nil
}

// rpcError turns an RPC error into an oxly.Error whose code is the contract's error name.
func rpcError(err error) error {
	if b := revertData(err); b != nil {
		for name, e := range OxlyABI.Errors {
			if bytes.Equal(e.ID[:4], b[:4]) {
				return &oxly.Error{Code: name, Message: "the contract refused: " + name, Err: err}
			}
		}
		if reason, e := abi.UnpackRevert(b); e == nil {
			return &oxly.Error{Code: "reverted", Message: reason, Err: err}
		}
		return &oxly.Error{Code: "unknown_revert", Message: fmt.Sprintf("the contract refused with 0x%x", b[:4]), Err: err}
	}
	var re rpc.Error
	if !errors.As(err, &re) {
		return oxly.Errorf("rpc_error", "the RPC does not answer") // the cause can contain a URL with an API key
	}
	switch text := re.Error(); {
	case strings.Contains(text, "insufficient funds"):
		return &oxly.Error{Code: "insufficient_funds", Message: "not enough native coin for the amount plus gas", Err: err}
	case strings.Contains(text, "execution reverted"):
		return &oxly.Error{Code: "reverted", Message: text, Err: err}
	default:
		return &oxly.Error{Code: "rpc_error", Message: text, Err: err}
	}
}
