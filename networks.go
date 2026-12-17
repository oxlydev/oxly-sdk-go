package oxly

// Network is one chain Oxly runs on. Build your own for a private deployment.
type Network struct {
	Key         string
	Name        string
	Type        string // "evm" or "solana"
	Testnet     bool
	ChainID     int64 // on Solana only a label used by the API (103 devnet, 101 mainnet)
	APIURL      string
	WSURL       string
	PlatformURL string // login and account service, shared by every network of the environment
}

func network(key, name, typ string, testnet bool, chainID int64, host string) Network {
	platform := "https://api.oxly.xyz"
	if testnet {
		platform = "https://api-testnet.oxly.xyz"
	}
	return Network{key, name, typ, testnet, chainID, "https://" + host, "wss://" + host + "/ws", platform}
}

// Known networks. Contract addresses are not listed on purpose: they are read from /api/v2/public/network.
var (
	BSCTestnet      = network("bsc-testnet", "BSC Testnet", "evm", true, 97, "bsc-testnet-api.oxly.xyz")
	ArbitrumSepolia = network("arb-sepolia", "Arbitrum Sepolia", "evm", true, 421614, "arb-testnet-api.oxly.xyz")
	SolanaDevnet    = network("sol-devnet", "Solana Devnet", "solana", true, 103, "sol-testnet-api.oxly.xyz")

	// The mainnet entries hold the planned hosts; they start answering when Oxly launches on mainnet.
	BSC      = network("bsc", "BNB Smart Chain", "evm", false, 56, "bsc-api.oxly.xyz")
	Arbitrum = network("arbitrum", "Arbitrum One", "evm", false, 42161, "arb-api.oxly.xyz")
	Solana   = network("solana", "Solana", "solana", false, 101, "sol-api.oxly.xyz")
)

// Networks lists every known network.
func Networks() []Network {
	return []Network{BSCTestnet, ArbitrumSepolia, SolanaDevnet, BSC, Arbitrum, Solana}
}

// NetworkByKey finds a network by its key, for example "bsc-testnet".
func NetworkByKey(key string) (Network, error) {
	for _, n := range Networks() {
		if n.Key == key {
			return n, nil
		}
	}
	return Network{}, invalid("unknown network %q", key)
}
