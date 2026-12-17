# Oxly SDK for Go

Oxly is an exchange with a real order book that lives on chain: orders wait in a smart contract and your funds never pass
through a company account. This SDK reads the market, streams it live and trades straight from your own wallet.

Go 1.22+, safe for concurrent use. Also available for [TypeScript](https://github.com/oxlydev/oxly-sdk-js) · [Python](https://github.com/oxlydev/oxly-sdk-python).

> Oxly runs on testnets today: tokens have no value, and it is the right moment to build.

## Install

```bash
go get github.com/oxlydev/oxly-sdk-go
```

The root package has market data, account data and streams. Trading is in `evm` (BSC, Arbitrum) and `solana`, so you only build
what you import.

## Read the market

No account and no key needed.

```go
import oxly "github.com/oxlydev/oxly-sdk-go"

client := oxly.NewClient(oxly.BSCTestnet)

ticker, err := client.Ticker(ctx, "BNB/USDT")
if err != nil {
	return err
}
fmt.Println("last price", ticker.Last) // raw integer, see "Prices and amounts"

book, err := client.Depth(ctx, "BNB/USDT", 10)
```

## Trade on BSC and Arbitrum

```go
import "github.com/oxlydev/oxly-sdk-go/evm"

client := oxly.NewClient(oxly.ArbitrumSepolia)
trader, err := evm.New(ctx, client, os.Getenv("PRIVATE_KEY"), "") // "" = public RPC
if err != nil {
	return err
}

order, err := trader.PlaceOrder(ctx, oxly.OrderRequest{Market: "ETH/USDT", Side: oxly.Buy, Price: "1500", Amount: "0.01"})
if err != nil {
	return err
}
_, err = trader.CancelOrder(ctx, order.OrderID)
```

When the exchange may not use your token yet, the SDK sends an approval first, for this order's amount only. Set
`trader.Approve = evm.ApproveMax` to approve once, or `evm.ApproveNever` to handle it yourself.

## Trade on Solana

```go
import "github.com/oxlydev/oxly-sdk-go/solana"

key, err := solana.LoadKeypair("/path/to/keypair.json")
trader, err := solana.New(ctx, oxly.NewClient(oxly.SolanaDevnet), key, "")

order, err := trader.PlaceOrder(ctx, oxly.OrderRequest{Market: "TEST/USDC", Side: oxly.Sell, Price: "150", Amount: "0.1"})
_, err = trader.CancelOrder(ctx, "TEST/USDC", oxly.Sell, order.OrderID)
```

One signature, no approval. `trader.Settle(ctx, "TEST/USDC")` collects unclaimed balances.

## Trade without gas

On BSC you can sign an order and let Oxly send it. You pay with OXG, which you earn by staking OXLY. If OXG runs short, the
rest is paid in OXLY, and `MaxOXLYFee` caps that. Zero means OXG only.

```go
trader.Relay.MaxOXLYFee, _ = oxly.ParseUnits("25", 18) // at most 25 OXLY
order, err := trader.Relay.PlaceOrder(ctx, oxly.OrderRequest{Market: "BTCB/USDT", Side: oxly.Buy, Price: "60000", Amount: "0.001"})
_, err = trader.Relay.CancelOrder(ctx, order.OrderID)
```

## Your orders and trades

Signing in is a signature, not a transaction. One login works on every network for 24 hours.

```go
_, err = trader.Login(ctx)

open, err := client.Orders(ctx, oxly.Query{State: []string{"wait"}})
trades, err := client.UserTrades(ctx, oxly.Query{Market: "ETH/USDT"})
filled, err := client.WaitForOrder(ctx, order.OrderID, "", "FILLED")
```

## Live data

```go
stream := client.Stream()
stream.OnError = func(err error) { log.Println(err) }
stream.OnReconnect = func() { /* reload over REST what you may have missed */ }

stop, err := stream.Trades("ETH/USDT", func(t oxly.WSTrade) { fmt.Println(t.Price, t.Amount) })
_, err = stream.Orders(trader.Address.Hex(), func(e oxly.WSUserEvent) { fmt.Println(e.Status) }) // needs a login

err = stream.Run(ctx) // until ctx ends
```

The stream reconnects by itself and subscribes again. Depth messages are full snapshots, not changes.

## Networks

| Variable | Network | Status |
| --- | --- | --- |
| `BSCTestnet` | BNB Smart Chain testnet | live |
| `ArbitrumSepolia` | Arbitrum Sepolia | live |
| `SolanaDevnet` | Solana devnet | live |
| `BSC`, `Arbitrum`, `Solana` | Mainnet | not launched yet |

The mainnet entries are ready in the SDK, so going live will be a change of one word in your code. Until Oxly launches on
mainnet, calls to them fail with `network_error`.

You never configure contract addresses. The SDK reads them from the network you picked, and refuses to work when the server
turns out to serve a different chain.

## Prices and amounts

Write prices and amounts the way people do: `"650.25"`, `"0.1"`. A price is the quote token per one base token.

* They are **strings**, never floating point numbers. `0.1 + 0.2` has no place in an order.
* The SDK checks precision and minimums before it sends anything. It never rounds your order silently: use `market.RoundPrice()` and `market.RoundAmount()` when you want that.
* Values that come back from the API are raw integers in text form. Use `market.FormatPrice()` and `market.FormatAmount()` for display. To pass raw integers in, set `RawPrice` and `RawAmount`.

## Errors

Every failure has a stable `code`. It is the API's code, the exact name of the contract's error, or one of the SDK's own.

```go
order, err := trader.PlaceOrder(ctx, request)
if oxly.Code(err) == "OrderValueBelowMinimum" {
	fmt.Println("a little more, please")
}
```

| Code | Meaning |
| --- | --- |
| `InvalidPricePrecision`, `InvalidAmountPrecision` | more decimals than the market allows |
| `OrderValueBelowMinimum`, `AmountBelowMinimum` | the order is too small |
| `ERC20InsufficientBalance`, `insufficient_funds` | not enough tokens, or not enough coins for gas |
| `OrderNotFound`, `NotYourOrder` | nothing to cancel |
| `TooManyOrders` | 24 open orders in this market (Solana) |
| `not_logged_in`, `unauthorized` | log in first, or again after 24 hours |
| `rate_limited`, `timeout`, `network_error`, `rpc_error` | temporary, reads were already repeated |
| `receipt_timeout` | **the transaction was sent** but is not confirmed yet: look at its hash before you try again |
| `tx_expired` | Solana dropped the transaction, sending a new one is safe |

Reads are repeated after a temporary failure. Orders never are, so a network problem cannot turn one order into two.

## Good to know

* **Orders expire.** The default is 30 days and the maximum is 365.
* **The older order is the maker.** A trade always happens at the maker's price, so a buy above the best ask fills at the ask.
* **The fee is 0.10 %** for maker and taker, taken from what you receive. Selling and buying cost nothing extra up front.
* **Your funds stay in the contract** only while an order is open. Cancelling works even when trading is paused.
* **Solana** allows 24 open orders per wallet and market. When a book is full, the worst-priced order makes room for a better
  one. Its owner gets the money back as an unclaimed balance, which `Settle` collects.
* **Rate limit:** 100 requests per second per IP. Prefer the stream over polling.

## Examples

Runnable programs are in [`examples/`](examples). `go test ./...` runs the unit tests, and `go test -tags live ./livetest` trades on the
testnets with your own test wallets.

## Security

Your private key stays in your process and only signs. Use a separate wallet for a bot, keep its key in an environment
variable or a secret manager, and never commit it.

Found a vulnerability? Please report it privately through
[GitHub security advisories](https://github.com/oxlydev/oxly-sdk-go/security/advisories/new).

## License

MIT
