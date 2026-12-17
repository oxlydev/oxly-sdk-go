// Package oxly is the Go SDK for Oxly, the on-chain order book exchange on BNB Smart Chain, Arbitrum and Solana.
//
// Client covers market and account data, Stream covers live data. Trading lives in the packages evm
// (BSC and Arbitrum) and solana.
//
// Prices and amounts in API responses are raw on-chain integers as strings. Market converts them exactly.
package oxly
