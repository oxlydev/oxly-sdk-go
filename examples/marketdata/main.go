// Command marketdata prints the book of a market and then its trades as they happen.
//
//	go run ./examples/marketdata [network] [market]
package main

import (
	"context"
	"fmt"
	"log"
	"math/big"
	"os"
	"os/signal"

	oxly "github.com/oxlydev/oxly-sdk-go"
)

func main() {
	key, name := "bsc-testnet", "BNB/USDT"
	if len(os.Args) > 2 {
		key, name = os.Args[1], os.Args[2]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, key, name); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, key, name string) error {
	network, err := oxly.NetworkByKey(key)
	if err != nil {
		return err
	}
	client := oxly.NewClient(network)
	market, err := client.Market(ctx, name)
	if err != nil {
		return err
	}
	show := func(kind, price, amount string) {
		p, _ := new(big.Int).SetString(price, 10)
		a, _ := new(big.Int).SetString(amount, 10)
		if p != nil && a != nil {
			fmt.Println(kind, market.FormatPrice(p), market.FormatAmount(a))
		}
	}
	book, err := client.Depth(ctx, name, 5)
	if err != nil {
		return err
	}
	for i := len(book.Asks) - 1; i >= 0; i-- {
		show("ask", book.Asks[i].Price(), book.Asks[i].Amount())
	}
	for _, l := range book.Bids {
		show("bid", l.Price(), l.Amount())
	}

	stream := client.Stream()
	stream.OnError = func(err error) { log.Println(err) }
	if _, err := stream.Trades(name, func(t oxly.WSTrade) { show("trade", t.Price, t.Amount) }); err != nil {
		return err
	}
	fmt.Println("waiting for trades, Ctrl+C to stop")
	return stream.Run(ctx)
}
