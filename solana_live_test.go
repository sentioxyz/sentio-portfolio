package portfolio

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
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
	engine, err := NewSolanaEngine(SolanaConfig{
		Reader: NewSolanaRPC(endpoint, nil),
		Prices: fakeSolanaPrices{"": 1, testWSOLMint: 1, testUSDCMint: 1},
		Pools:  raydiumAPIPools{},
	})
	if err != nil {
		t.Fatal(err)
	}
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

// raydiumAPIPools resolves LP mints through Raydium's public API, as a host would.
type raydiumAPIPools struct{}

func (raydiumAPIPools) RaydiumPoolsChecked(map[string]string, map[string]string) {}

func (raydiumAPIPools) RaydiumPools(ctx context.Context, lpMints []string) (map[string]string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api-v3.raydium.io/pools/info/lps?lps="+url.QueryEscape(strings.Join(lpMints, ",")), nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var body struct {
		Data []*struct {
			ID     string `json:"id"`
			LPMint struct {
				Address string `json:"address"`
			} `json:"lpMint"`
		} `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		return nil, err
	}
	pools := map[string]string{}
	for _, pool := range body.Data {
		if pool != nil {
			pools[pool.LPMint.Address] = pool.ID
		}
	}
	return pools, nil
}
