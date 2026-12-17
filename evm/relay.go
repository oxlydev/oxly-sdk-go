package evm

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"

	oxly "github.com/oxlydev/oxly-sdk-go"
)

func fields(spec string) (out []apitypes.Type) {
	for _, f := range strings.Split(spec, ",") {
		t, n, _ := strings.Cut(f, " ")
		out = append(out, apitypes.Type{Name: n, Type: t})
	}
	return
}

// eip712Types are the types of the OxlyRelayer contract and EIP-2612 permits.
var eip712Types = map[string][]apitypes.Type{
	"EIP712Domain": fields("string name,string version,uint256 chainId,address verifyingContract"),
	"PlaceOrder":   fields("address trader,uint8 side,address baseToken,address quoteToken,uint256 price,uint256 amount,uint256 nonce,uint256 expiry,uint256 maxFeePerGas,uint256 deadline"),
	"CancelOrder":  fields("address trader,bytes32 orderId,uint256 maxFeePerGas,uint256 deadline"),
	"Permit":       fields("address owner,address spender,uint256 value,uint256 nonce,uint256 deadline"),
}

func typedData(domain apitypes.TypedDataDomain, primary string, m map[string]any) apitypes.TypedData {
	return apitypes.TypedData{Types: apitypes.Types{"EIP712Domain": eip712Types["EIP712Domain"], primary: eip712Types[primary]}, PrimaryType: primary, Domain: domain, Message: m}
}

func domain(name, version string, chainID *big.Int, contract common.Address) apitypes.TypedDataDomain {
	return apitypes.TypedDataDomain{Name: name, Version: version, ChainId: (*math.HexOrDecimal256)(chainID), VerifyingContract: contract.Hex()}
}

type RelayConfig struct {
	Enabled               bool              `json:"enabled"`
	Contracts             map[string]string `json:"contracts"`
	Costs                 map[string]string `json:"costs"` // OXG per ask, bid, cancel, permit
	FeePerGas             *string           `json:"fee_per_gas"`
	SuggestedMaxFeePerGas *string           `json:"suggested_max_fee_per_gas"`
	MinDeadlineSec        int64             `json:"min_deadline_sec"`
	Operators             struct {
		Healthy int `json:"healthy"`
		Total   int `json:"total"`
	} `json:"operators"`
}

type RelayQuote struct {
	Action                string  `json:"action"`
	Cost                  string  `json:"cost"` // OXG
	OXGAvailable          string  `json:"oxg_available"`
	Shortfall             string  `json:"shortfall"` // missing OXG, paid in OXLY
	FeePerGas             *string `json:"fee_per_gas"`
	SuggestedMaxFeePerGas *string `json:"suggested_max_fee_per_gas"`
	OXLYFeeNow            *string `json:"oxly_fee_now"`
	OXLYFeeMax            *string `json:"oxly_fee_max"` // the most you can be charged
}

type RelayRequest struct {
	ID        int64  `json:"id"`
	Action    string `json:"action"`
	OrderID   string `json:"order_id"`
	TxHash    string `json:"tx_hash"`
	Status    string `json:"status"` // pending, submitted, confirmed, reverted, timeout, …
	ErrorCode string `json:"error_code"`
	OXGUsed   string `json:"oxg_used"`
	OXLYFee   string `json:"oxly_fee"`
}

// Relay trades without gas: you sign, an Oxly operator sends the transaction. The cost is paid with OXG from gas
// staking; missing OXG is charged in OXLY, never above the maximum you sign.
type Relay struct {
	// MaxOXLYFee is the largest OXLY fee (raw) you accept for missing OXG. nil = the quoted maximum, 0 = pay with OXG only.
	MaxOXLYFee *big.Int

	t       *Trader
	mu      sync.Mutex
	domains map[common.Address]*tokenDomain
}

type tokenDomain struct{ name, version string }

type permit struct {
	Value    string `json:"value"`
	Deadline string `json:"deadline"`
	V        int64  `json:"v"`
	R        string `json:"r"`
	S        string `json:"s"`
}

// Available reports whether gasless trading can be used now.
func (r *Relay) Available(ctx context.Context) (bool, error) {
	info, err := r.t.Client.Info(ctx)
	if err != nil || !info.Features.Relay {
		return false, err
	}
	c, err := r.Config(ctx)
	return err == nil && c.Enabled && c.Operators.Healthy > 0, err
}

func (r *Relay) Config(ctx context.Context) (out RelayConfig, err error) {
	err = r.t.Client.HTTP.Get(ctx, "/api/relay/config", nil, &out)
	return
}

// Quote is the cost of "ask" (sell), "bid" (buy) or "cancel" for this wallet.
func (r *Relay) Quote(ctx context.Context, action string, withPermit bool) (out RelayQuote, err error) {
	q := url.Values{"trader": {r.t.Address.Hex()}, "action": {action}, "permit": {"0"}}
	if withPermit {
		q.Set("permit", "1")
	}
	err = r.t.Client.HTTP.Get(ctx, "/api/relay/quote", q, &out)
	return
}

func (r *Relay) Request(ctx context.Context, id int64) (out RelayRequest, err error) {
	err = r.t.Client.HTTP.Get(ctx, "/api/relay/requests/"+strconv.FormatInt(id, 10), nil, &out)
	return
}

// PlaceOrder places an order without gas and waits for the result. The escrow token needs an allowance: tokens with
// EIP-2612 get it by signature, others need one normal approve transaction. Native coins cannot be escrowed this way.
func (r *Relay) PlaceOrder(ctx context.Context, req oxly.OrderRequest) (*oxly.PlacedOrder, error) {
	t := r.t
	c, err := r.contracts(ctx)
	if err != nil {
		return nil, err
	}
	o, err := t.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	token, escrow := o.escrowToken(), o.escrow()
	if token == Native {
		return nil, oxly.Errorf("native_escrow_not_relayable", "native coins cannot be escrowed by the relay, use PlaceOrder of the trader")
	}
	have, err := t.Allowance(ctx, token, t.Contract)
	if err != nil {
		return nil, err
	}
	usePermit := false
	if have.Cmp(escrow) < 0 {
		d, err := r.permitDomain(ctx, token)
		if err != nil {
			return nil, err
		}
		if usePermit = d != nil; !usePermit {
			if err := t.ensureAllowance(ctx, token, escrow, t.Approve); err != nil {
				return nil, err
			}
		}
	}
	action := "ask"
	if o.Side == oxly.Buy {
		action = "bid"
	}
	reserved, feeOffset := new(big.Int), int64(0)
	if token == c.oxlyToken {
		reserved = escrow
		if usePermit {
			feeOffset = 1 // the relayer uses the escrow permit first
		}
	}
	res, err := retryFee(func() (RelayRequest, error) {
		none := RelayRequest{}
		q, err := r.Quote(ctx, action, usePermit)
		if err != nil {
			return none, err
		}
		fee, feeMax, err := r.fee(ctx, q, c, reserved)
		if err != nil {
			return none, err
		}
		var escrowPermit, feePermit *permit
		if usePermit {
			value := escrow
			if t.Approve == ApproveMax {
				value = MaxUint256
			}
			if escrowPermit, err = r.permit(ctx, token, t.Contract, value, 0); err != nil {
				return none, err
			}
		}
		if feeMax != nil {
			if feePermit, err = r.permit(ctx, c.oxlyToken, c.relayer, feeMax, feeOffset); err != nil {
				return none, err
			}
		}
		order := map[string]any{
			"trader": t.Address.Hex(), "side": strconv.Itoa(int(o.Side.Index())), "baseToken": o.base.Hex(), "quoteToken": o.quote.Hex(),
			"price": o.Price.String(), "amount": o.Amount.String(), "nonce": strconv.FormatUint(o.Nonce, 10), "expiry": strconv.FormatInt(o.ExpiresAt, 10),
			"maxFeePerGas": fee.String(), "deadline": c.deadline(),
		}
		sig, err := r.sign(typedData(c.domain, "PlaceOrder", order))
		if err != nil {
			return none, err
		}
		body := map[string]any{}
		for k, v := range order {
			body[k] = v
		}
		body["side"] = o.Side.Index()
		return r.post(ctx, "/api/relay/place", map[string]any{"order": body, "sig": sig, "escrowPermit": escrowPermit, "feePermit": feePermit})
	})
	if err != nil {
		return nil, err
	}
	if res.OrderID != "" && !strings.EqualFold(res.OrderID, o.id.Hex()) {
		return nil, oxly.Errorf("invalid_response", "the relay answered with a different order id")
	}
	done, err := r.Wait(ctx, res.ID)
	if err != nil {
		return nil, err
	}
	return o.result(done.TxHash), nil
}

// CancelOrder cancels without gas and returns the transaction hash.
func (r *Relay) CancelOrder(ctx context.Context, orderID string) (string, error) {
	id, err := parseID(orderID)
	if err != nil {
		return "", err
	}
	c, err := r.contracts(ctx)
	if err != nil {
		return "", err
	}
	res, err := retryFee(func() (RelayRequest, error) {
		none := RelayRequest{}
		q, err := r.Quote(ctx, "cancel", false)
		if err != nil {
			return none, err
		}
		fee, feeMax, err := r.fee(ctx, q, c, new(big.Int))
		if err != nil {
			return none, err
		}
		var feePermit *permit
		if feeMax != nil {
			if feePermit, err = r.permit(ctx, c.oxlyToken, c.relayer, feeMax, 0); err != nil {
				return none, err
			}
		}
		cancel := map[string]any{"trader": r.t.Address.Hex(), "orderId": id.Hex(), "maxFeePerGas": fee.String(), "deadline": c.deadline()}
		sig, err := r.sign(typedData(c.domain, "CancelOrder", cancel))
		if err != nil {
			return none, err
		}
		return r.post(ctx, "/api/relay/cancel", map[string]any{"cancel": cancel, "sig": sig, "feePermit": feePermit})
	})
	if err != nil {
		return "", err
	}
	done, err := r.Wait(ctx, res.ID)
	if err != nil {
		return "", err
	}
	return done.TxHash, nil
}

// Wait waits until a relayed transaction is final and fails with the relay's error code when it did not succeed.
func (r *Relay) Wait(ctx context.Context, id int64) (*RelayRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, 200*time.Second)
	defer cancel()
	for {
		q, err := r.Request(ctx, id)
		if err != nil {
			return nil, err
		}
		switch q.Status {
		case "confirmed":
			if q.TxHash != "" { // let our own RPC catch up with the operator's
				short, stop := context.WithTimeout(ctx, 30*time.Second)
				_, _ = r.t.WaitForReceipt(short, common.HexToHash(q.TxHash))
				stop()
			}
			return &q, nil
		case "pending", "submitted":
		default:
			code := q.ErrorCode
			if code == "" {
				code = q.Status
			}
			return nil, &oxly.Error{Code: code, Message: fmt.Sprintf("relay request %d: %s", id, code), TxHash: q.TxHash}
		}
		if sleep(ctx, 1500*time.Millisecond) != nil {
			return nil, &oxly.Error{Code: "receipt_timeout", Message: fmt.Sprintf("relay request %d is still %s", id, q.Status), TxHash: q.TxHash}
		}
	}
}

type relayContracts struct {
	relayer, oxlyToken common.Address
	domain             apitypes.TypedDataDomain
	minDeadline        int64
}

func (c *relayContracts) deadline() string {
	return strconv.FormatInt(time.Now().Unix()+max(600, c.minDeadline+60), 10)
}

func (r *Relay) contracts(ctx context.Context) (*relayContracts, error) {
	info, err := r.t.Client.Info(ctx)
	if err != nil {
		return nil, err
	}
	relayer, token := info.Contracts["relayer"], info.Contracts["oxly_token"]
	if !info.Features.Relay || relayer == "" || token == "" {
		return nil, oxly.Errorf("relay_disabled", "%s has no gasless trading", info.Name)
	}
	c, err := r.Config(ctx)
	if err != nil {
		return nil, err
	}
	if !c.Enabled {
		return nil, oxly.Errorf("relay_disabled", "gasless trading is switched off at the moment")
	}
	if !strings.EqualFold(c.Contracts["relayer"], relayer) || !strings.EqualFold(c.Contracts["oxly"], info.Contracts["oxly"]) {
		return nil, oxly.Errorf("invalid_response", "relay and network disagree about the contract addresses")
	}
	a := common.HexToAddress(relayer)
	return &relayContracts{a, common.HexToAddress(token), domain("OxlyRelayer", "1", r.t.chainID, a), c.MinDeadlineSec}, nil
}

// fee returns the maxFeePerGas to sign and what the fee permit must cover, nil when no permit is needed.
func (r *Relay) fee(ctx context.Context, q RelayQuote, c *relayContracts, reserved *big.Int) (*big.Int, *big.Int, error) {
	num := func(s string) *big.Int { v, _ := new(big.Int).SetString(s, 10); return v }
	short, cost := num(q.Shortfall), num(q.Cost)
	if short == nil || cost == nil {
		return nil, nil, oxly.Errorf("invalid_response", "unexpected relay quote")
	}
	if short.Sign() == 0 {
		// Covered by OXG now. Another order could use it up first, so still sign a cap, unless the caller set a limit.
		if r.MaxOXLYFee == nil && q.SuggestedMaxFeePerGas != nil {
			if v := num(*q.SuggestedMaxFeePerGas); v != nil {
				return v, nil, nil
			}
		}
		return new(big.Int), nil, nil
	}
	if r.MaxOXLYFee != nil && r.MaxOXLYFee.Sign() == 0 {
		return nil, nil, oxly.Errorf("fee_too_high", "not enough OXG: %s missing", q.Shortfall)
	}
	if q.SuggestedMaxFeePerGas == nil || q.FeePerGas == nil {
		return nil, nil, oxly.Errorf("fee_price_unavailable", "not enough OXG, and there is no OXLY price to pay the rest")
	}
	fee := num(*q.SuggestedMaxFeePerGas)
	if fee == nil {
		return nil, nil, oxly.Errorf("invalid_response", "unexpected relay quote")
	}
	total := new(big.Int).Mul(cost, fee)
	if r.MaxOXLYFee != nil && total.Cmp(r.MaxOXLYFee) > 0 {
		return nil, nil, oxly.Errorf("fee_too_high", "the OXLY fee can be up to %s, above your limit %s", total, r.MaxOXLYFee)
	}
	balance, err := r.t.Balance(ctx, c.oxlyToken)
	if err != nil {
		return nil, nil, err
	}
	if balance.Cmp(new(big.Int).Add(total, reserved)) < 0 {
		return nil, nil, oxly.Errorf("oxly_fee_insufficient", "not enough OXLY for the relay fee")
	}
	have, err := r.t.Allowance(ctx, c.oxlyToken, c.relayer)
	if err != nil {
		return nil, nil, err
	}
	if have.Cmp(total) >= 0 {
		return fee, nil, nil
	}
	return fee, total, nil
}

// permitDomain returns the token's EIP-2612 domain, or nil when it has no permit. Checked against DOMAIN_SEPARATOR().
func (r *Relay) permitDomain(ctx context.Context, token common.Address) (*tokenDomain, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.domains[token]; ok {
		return d, nil
	}
	var name string
	var separator [32]byte
	for _, m := range []string{"name", "DOMAIN_SEPARATOR", "nonces"} {
		var args []any
		if m == "nonces" {
			args = []any{r.t.Address}
		}
		v, err := r.t.call(ctx, ERC20ABI, token, m, args...)
		if err != nil {
			if oxly.Code(err) == "rpc_error" || ctx.Err() != nil {
				return nil, err
			}
			r.domains[token] = nil
			return nil, nil
		}
		switch x := v[0].(type) {
		case string:
			name = x
		case [32]byte:
			separator = x
		}
	}
	r.domains[token] = nil
	for _, version := range []string{"1", "2"} {
		td := typedData(domain(name, version, r.t.chainID, token), "Permit", nil)
		if h, err := td.HashStruct("EIP712Domain", td.Domain.Map()); err == nil && common.BytesToHash(h) == separator {
			r.domains[token] = &tokenDomain{name, version}
		}
	}
	return r.domains[token], nil
}

func (r *Relay) permit(ctx context.Context, token, spender common.Address, value *big.Int, offset int64) (*permit, error) {
	d, err := r.permitDomain(ctx, token)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, oxly.Errorf("permit_unsupported", "%s has no EIP-2612 permit", token)
	}
	nonce, err := r.t.callInt(ctx, token, "nonces", r.t.Address)
	if err != nil {
		return nil, err
	}
	nonce = new(big.Int).Add(nonce, big.NewInt(offset))
	until := strconv.FormatInt(time.Now().Unix()+3600, 10)
	sig, err := r.sign(typedData(domain(d.name, d.version, r.t.chainID, token), "Permit", map[string]any{
		"owner": r.t.Address.Hex(), "spender": spender.Hex(), "value": value.String(), "nonce": nonce.String(), "deadline": until,
	}))
	if err != nil {
		return nil, err
	}
	b, err := hex.DecodeString(sig[2:])
	if err != nil {
		return nil, err
	}
	return &permit{value.String(), until, int64(b[64]), "0x" + hex.EncodeToString(b[:32]), "0x" + hex.EncodeToString(b[32:64])}, nil
}

func (r *Relay) sign(d apitypes.TypedData) (string, error) {
	hash, _, err := apitypes.TypedDataAndHash(d)
	if err != nil {
		return "", err
	}
	return r.t.signHash(hash)
}

func (r *Relay) post(ctx context.Context, path string, body any) (out RelayRequest, err error) {
	err = r.t.Client.HTTP.Do(ctx, http.MethodPost, path, nil, body, false, &out)
	return
}

// retryFee: the OXLY price can move between quote and submit, so quote and sign once more.
func retryFee(f func() (RelayRequest, error)) (RelayRequest, error) {
	res, err := f()
	if oxly.Code(err) == "FeeTooHigh" {
		return f()
	}
	return res, err
}
