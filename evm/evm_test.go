package evm

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"

	oxly "github.com/oxlydev/oxly-sdk-go"
)

func TestVectors(t *testing.T) {
	b, err := os.ReadFile("../testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		EVM struct {
			PrivateKey, Address string
			OrderIDs            []struct{ Side, Base, Quote, Price, Amount, Nonce, ExpiresAt, OrderID string }
			TypedData           []struct {
				Name   string
				Domain struct {
					Name, Version, VerifyingContract string
					ChainID                          int64
				}
				Message   map[string]any
				Digest    string
				Signature string
			}
			Login    struct{ Message, Signature string }
			Calldata map[string]string
		}
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	v := f.EVM
	key, err := crypto.HexToECDSA(v.PrivateKey[2:])
	if err != nil {
		t.Fatal(err)
	}
	tr := &Trader{key: key, Address: crypto.PubkeyToAddress(key.PublicKey)}
	if tr.Address.Hex() != v.Address || len(v.OrderIDs) != 3 || len(v.TypedData) != 3 {
		t.Fatal("vectors")
	}
	n := func(s string) *big.Int { x, _ := new(big.Int).SetString(s, 10); return x }
	for _, o := range v.OrderIDs {
		base, quote := common.HexToAddress(o.Base), common.HexToAddress(o.Quote)
		got, err := oxly.ComputeOrderID(tr.Address[:], base[:], quote[:], oxly.Side(o.Side), n(o.Price), n(o.Amount), n(o.Nonce), n(o.ExpiresAt).Int64())
		if err != nil || got != o.OrderID {
			t.Errorf("order id %s, want %s (%v)", got, o.OrderID, err)
		}
	}
	r := &Relay{t: tr}
	for _, d := range v.TypedData {
		for k, x := range d.Message {
			if num, ok := x.(float64); ok {
				d.Message[k] = fmt.Sprint(int64(num))
			}
		}
		td := typedData(domain(d.Domain.Name, d.Domain.Version, big.NewInt(d.Domain.ChainID), common.HexToAddress(d.Domain.VerifyingContract)), d.Name, d.Message)
		hash, _, err := apitypes.TypedDataAndHash(td)
		if err != nil || "0x"+hex.EncodeToString(hash) != d.Digest {
			t.Errorf("%s digest %x (%v)", d.Name, hash, err)
		}
		if sig, err := r.sign(td); err != nil || sig != d.Signature {
			t.Errorf("%s signature %s (%v)", d.Name, sig, err)
		}
	}
	if sig, _ := tr.SignMessage(v.Login.Message); sig != v.Login.Signature {
		t.Error("login signature")
	}
	o := v.OrderIDs[0]
	data, err := OxlyABI.Pack("placeAskToken", common.HexToHash(o.OrderID), n(o.Nonce), common.HexToAddress(o.Base), common.HexToAddress(o.Quote), n(o.Price), n(o.Amount), n(o.ExpiresAt))
	if err != nil || "0x"+hex.EncodeToString(data) != v.Calldata["placeAskToken"] {
		t.Error("placeAskToken", err)
	}
	if data, err = OxlyABI.Pack("cancelOrder", common.HexToHash(o.OrderID)); err != nil || "0x"+hex.EncodeToString(data) != v.Calldata["cancelOrder"] {
		t.Error("cancelOrder", err)
	}
	if OxlyABI.Events["OrderPlaced"].ID.Hex() != v.Calldata["orderPlacedTopic"] {
		t.Error("OrderPlaced topic")
	}
	// The contract struct must decode by name.
	out := OxlyABI.Methods["getOrder"].Outputs
	if got := abi.ConvertType(reflectZero(out), new(orderTuple)); got == nil {
		t.Error("getOrder struct")
	}
}

func reflectZero(a abi.Arguments) any {
	v, err := a.Unpack(make([]byte, 32*13))
	if err != nil {
		panic(err)
	}
	return v[0]
}

// node is a fake API and RPC in one server.
func node(t *testing.T, rpc func(method string) (any, string)) *oxly.Client {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rpc" {
			fmt.Fprintf(w, `{"chain_id":97,"type":"evm","is_testnet":true,"name":"T","rpc_urls":["http://%s/rpc"],"contracts":{"oxly":"0x12D55D7Cb378e11446293b765037E206cDb0dEFF"},"markets":[]}`, r.Host)
			return
		}
		var q struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		res, fail := any("0x61"), ""
		if q.Method != "eth_chainId" {
			res, fail = rpc(q.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		if fail != "" {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":%s}`, q.ID, fail)
			return
		}
		b, _ := json.Marshal(res)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, q.ID, b)
	}))
	t.Cleanup(s.Close)
	n := oxly.BSCTestnet
	n.APIURL, n.PlatformURL = s.URL, s.URL
	return oxly.NewClient(n)
}

const testKey = "50f154a20e380b714fd9dbfb5fa7c554021fde7d59cc21cd542671a5f7b7bd09" // public test value from testdata

func TestRPCErrors(t *testing.T) {
	ctx, calls, answer := context.Background(), 0, ""
	c := node(t, func(string) (any, string) { calls++; return nil, answer })
	tr, err := New(ctx, c, "0x"+testKey, "")
	if err != nil {
		t.Fatal(err)
	}
	id := "0x" + strings.Repeat("11", 32)
	for _, x := range []struct {
		answer, code string
		calls        int
	}{
		{`{"code":3,"message":"execution reverted","data":"0x` + hex.EncodeToString(abiError("OrderNotFound")) + `"}`, "OrderNotFound", 1},
		{`{"code":3,"message":"execution reverted","data":"0xdeadbeef"}`, "unknown_revert", 1},
		{`{"code":-32000,"message":"insufficient funds for gas * price + value"}`, "insufficient_funds", 1},
		{`{"code":-32005,"message":"limit exceeded"}`, "rpc_error", 5},
	} {
		calls, answer = 0, x.answer
		_, err := tr.CancelOrder(ctx, id)
		if oxly.Code(err) != x.code || calls != x.calls {
			t.Errorf("%s: %v after %d calls", x.code, err, calls)
		}
	}
	if _, err := tr.CancelOrder(ctx, "0x12"); oxly.Code(err) != "invalid_argument" {
		t.Error(err)
	}
}

func abiError(name string) []byte { e := OxlyABI.Errors[name]; return e.ID[:4] }

func TestNewRefuses(t *testing.T) {
	ctx := context.Background()
	c := node(t, func(string) (any, string) { return nil, "" })
	_, err := New(ctx, c, "0xsecretkey", "")
	if oxly.Code(err) != "invalid_argument" || strings.Contains(err.Error(), "secret") {
		t.Error(err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
	}))
	defer other.Close()
	if _, err = New(ctx, c, testKey, other.URL); oxly.Code(err) != "wrong_chain" {
		t.Error(err)
	}
}
