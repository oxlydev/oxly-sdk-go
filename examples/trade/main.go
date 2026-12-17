// Command trade places a sell far above the market and cancels it again.
//
//	PRIVATE_KEY=0x... go run ./examples/trade bsc-testnet
//	PRIVATE_KEY=0x... go run ./examples/trade arb-sepolia
//	KEYPAIR=/path/id.json go run ./examples/trade sol-devnet
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	oxly "github.com/oxlydev/oxly-sdk-go"
	"github.com/oxlydev/oxly-sdk-go/evm"
	"github.com/oxlydev/oxly-sdk-go/solana"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: trade <network>")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := run(ctx, os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, key string) error {
	network, err := oxly.NetworkByKey(key)
	if err != nil {
		return err
	}
	client := oxly.NewClient(network)
	request := oxly.OrderRequest{Side: oxly.Sell, ExpiresIn: time.Hour}

	var place func(context.Context, oxly.OrderRequest) (*oxly.PlacedOrder, error)
	var cancel func(context.Context, string) (string, error)
	var login func(context.Context) (*oxly.Session, error)

	if network.Type == "solana" {
		request.Market, request.Price, request.Amount = "TEST/USDC", "900", "0.01"
		k, err := solana.LoadKeypair(os.Getenv("KEYPAIR"))
		if err != nil {
			return err
		}
		t, err := solana.New(ctx, client, k, "")
		if err != nil {
			return err
		}
		place, login = t.PlaceOrder, t.Login
		cancel = func(ctx context.Context, id string) (string, error) {
			return t.CancelOrder(ctx, request.Market, request.Side, id)
		}
	} else {
		request.Market, request.Price, request.Amount = "ETH/USDT", "90000", "0.001"
		if network.Key == oxly.BSCTestnet.Key {
			request.Market, request.Amount = "BNB/USDT", "0.002"
		}
		t, err := evm.New(ctx, client, os.Getenv("PRIVATE_KEY"), "")
		if err != nil {
			return err
		}
		place, cancel, login = t.PlaceOrder, t.CancelOrder, t.Login
	}

	if _, err := login(ctx); err != nil {
		return err
	}
	order, err := place(ctx, request)
	if err != nil {
		return err
	}
	fmt.Println("placed", order.OrderID, order.TxHash)
	seen, err := client.WaitForOrder(ctx, order.OrderID, "")
	if err != nil {
		return err
	}
	fmt.Println("status", seen.Status)
	hash, err := cancel(ctx, order.OrderID)
	if err != nil {
		return err
	}
	fmt.Println("cancelled", hash)
	return nil
}
