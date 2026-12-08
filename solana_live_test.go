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
// checks that every stake pool and the JLP pool still decode, not any particular balance: SOL is
// priced at 1, so LST values are in SOL, while JLP carries its own USD price.
func TestSolanaLiveScan(t *testing.T) {
	endpoint := os.Getenv("PORTFOLIO_SOLANA_RPC_URL")
	addresses := os.Getenv("PORTFOLIO_SOLANA_LIVE_ADDRESSES")
	if endpoint == "" || addresses == "" {
		t.Skip("set PORTFOLIO_SOLANA_RPC_URL and PORTFOLIO_SOLANA_LIVE_ADDRESSES to scan real accounts")
	}
	engine := newTestSolanaEngine(t, NewSolanaRPC(endpoint, nil), fakeSolanaPrices{"": 1})
	for _, address := range strings.Split(addresses, ",") {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		response := engine.Scan(ctx, strings.TrimSpace(address), SolanaScanOptions{})
		cancel()
		if len(response.Errors) != 0 {
			t.Fatalf("%s: %+v", address, response.Errors)
		}
		for _, snapshot := range response.Snapshots {
			for _, group := range snapshot.Groups {
				if group.ValueUSD == nil || len(group.Receipts) == 0 {
					t.Fatalf("%s %s: unvalued group %+v", address, snapshot.ProtocolID, group)
				}
				t.Logf("%s %s %s: receipts %v, value %.4f", address, snapshot.ProtocolID, group.Label, group.Receipts, *group.ValueUSD)
			}
		}
	}
}
