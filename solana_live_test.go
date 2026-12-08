package portfolio

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// The live test reads real Solana mainnet accounts. PORTFOLIO_SOLANA_RPC_URL names a JSON-RPC
// endpoint and PORTFOLIO_SOLANA_LIVE_ADDRESSES a comma-separated list of accounts to scan. It
// checks that every stake pool, the JLP pool and Kamino's obligations and reserves still decode,
// not any particular balance: SOL and wrapped SOL are priced at 1 and USDC at 1, so LST values are
// in SOL, while JLP carries its own USD price; a component in another token stays unpriced.
func TestSolanaLiveScan(t *testing.T) {
	endpoint := os.Getenv("PORTFOLIO_SOLANA_RPC_URL")
	addresses := os.Getenv("PORTFOLIO_SOLANA_LIVE_ADDRESSES")
	if endpoint == "" || addresses == "" {
		t.Skip("set PORTFOLIO_SOLANA_RPC_URL and PORTFOLIO_SOLANA_LIVE_ADDRESSES to scan real accounts")
	}
	engine := newTestSolanaEngine(t, NewSolanaRPC(endpoint, nil), fakeSolanaPrices{"": 1, testWSOLMint: 1, testUSDCMint: 1})
	for _, address := range strings.Split(addresses, ",") {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		response := engine.Scan(ctx, strings.TrimSpace(address), SolanaScanOptions{})
		cancel()
		for _, scanError := range response.Errors {
			if scanError.Scope != "pricing" {
				t.Fatalf("%s: %+v", address, response.Errors)
			}
		}
		for _, snapshot := range response.Snapshots {
			for _, group := range snapshot.Groups {
				t.Logf("%s %s %s: receipts %v, components %+v, metadata %v", address, snapshot.ProtocolID, group.Label, group.Receipts, group.Components, group.Metadata)
			}
		}
	}
}
