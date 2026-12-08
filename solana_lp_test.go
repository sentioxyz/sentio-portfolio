package portfolio

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

const (
	testLPMint   = "5rASbyrUYh4eVmZpgN6MxVY2w83dC4PFg9U9WYc9HW7g"
	testLPPool   = "Q2sPHPdUWFMg7M7wwrQKLrn619cAucfRsmhVJffodSp"
	testLPVault0 = "9BEcn9aPEmhSPbPQeFGjidRiEKki46fVQDyPpSQXPA2D"
	testLPVault1 = "GcV9tEj62VncGithz4o4N9x6HWXARxuRgEAYk9zahNA8"
)

type fixedPools map[string]string

func (p fixedPools) RaydiumPools(context.Context, []string) (map[string]string, error) { return p, nil }
func (fixedPools) RaydiumPoolsChecked(map[string]string, map[string]string)            {}

// checkedPools answers with pools and err, and records what the engine made of each pair.
type checkedPools struct {
	pools               map[string]string
	err                 error
	confirmed, rejected map[string]string
}

func (p *checkedPools) RaydiumPools(context.Context, []string) (map[string]string, error) {
	return p.pools, p.err
}

func (p *checkedPools) RaydiumPoolsChecked(confirmed, rejected map[string]string) {
	p.confirmed, p.rejected = confirmed, rejected
}

func testMintAccount(program, authority string, decimals byte) *SolanaAccount {
	data := make([]byte, solanaMintSize)
	binary.LittleEndian.PutUint32(data, 1)
	putKey(data, 4, authority)
	data[44] = decimals
	return &SolanaAccount{Owner: program, Data: data}
}

func testVault(amount uint64) *SolanaAccount {
	data := make([]byte, solanaTokenAccountSize)
	binary.LittleEndian.PutUint64(data[64:], amount)
	return &SolanaAccount{Owner: solanaTokenProgram, Data: data}
}

func TestSolanaRaydiumCPMMRedeemsNetOfFees(t *testing.T) {
	pool := make([]byte, solanaCPMMSize)
	copy(pool, solanaCPMMTag)
	putKey(pool, solanaCPMMVault0, testLPVault0)
	putKey(pool, solanaCPMMVault1, testLPVault1)
	putKey(pool, solanaCPMMLPMint, testLPMint)
	putKey(pool, solanaCPMMMint0, testWSOLMint)
	putKey(pool, solanaCPMMMint1, testUSDCMint)
	pool[solanaCPMMMint0Dec], pool[solanaCPMMMint1Dec] = 9, 6
	binary.LittleEndian.PutUint64(pool[solanaCPMMLPSupply:], 1000)
	binary.LittleEndian.PutUint64(pool[solanaCPMMProtocolFee0:], 100) // 1100 - 100 owed
	binary.LittleEndian.PutUint64(pool[solanaCPMMCreatorFee1:], 50)   // 2050 - 50 owed
	reader := &fakeSolanaReader{
		tokens: map[string][]SolanaTokenAccount{solanaTokenProgram: {{Mint: testLPMint, Amount: 100}}},
		accounts: map[string]*SolanaAccount{
			testLPMint:   testMintAccount(solanaTokenProgram, solanaRaydiumCPMMAuthority, 9),
			testLPPool:   {Owner: solanaRaydiumCPMMProgram, Data: pool},
			testLPVault0: testVault(1100),
			testLPVault1: testVault(2050),
		},
	}
	engine, err := NewSolanaEngine(SolanaConfig{Reader: reader, Prices: fakeSolanaPrices{testWSOLMint: 1, testUSDCMint: 1}, Pools: fixedPools{testLPMint: testLPPool}})
	if err != nil {
		t.Fatal(err)
	}
	response := engine.Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}, solanaPumpSwapProtocol: {}}})
	snapshot := findSolanaSnapshot(response, solanaRaydiumProtocol)
	if len(failures(response)) != 0 || snapshot == nil {
		t.Fatalf("errors %+v", failures(response))
	}
	group := snapshot.Groups[0]
	// A tenth of the supply: 100 of 1000 SOL-side and 200 of 2000 USDC-side.
	if group.Components[0].AmountRaw != "100" || group.Components[1].AmountRaw != "200" || group.Receipts[0].Mint != testLPMint {
		t.Fatalf("group %+v", group)
	}

	// A resolver that names another pool is not believed.
	engine, _ = NewSolanaEngine(SolanaConfig{Reader: reader, Prices: fakeSolanaPrices{}, Pools: fixedPools{testLPMint: testLPVault0}})
	response = engine.Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}}})
	if len(failures(response)) != 1 || failures(response)[0].ProtocolID != solanaRaydiumProtocol {
		t.Fatalf("errors %+v", failures(response))
	}
	// Without a resolver, a Raydium LP is reported unread.
	response = newTestSolanaEngine(t, reader, fakeSolanaPrices{}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}}})
	if len(failures(response)) != 1 || failures(response)[0].ProtocolID != solanaRaydiumProtocol {
		t.Fatalf("errors %+v", failures(response))
	}
}

func TestSolanaPumpSwapFindsThePoolByMintAuthority(t *testing.T) {
	pool := make([]byte, 301)
	copy(pool, solanaPumpPoolTag)
	putKey(pool, solanaPumpBaseMint, testUSDCMint)
	putKey(pool, solanaPumpQuoteMint, testWSOLMint)
	putKey(pool, solanaPumpLPMint, testLPMint)
	putKey(pool, solanaPumpBaseVault, testLPVault0)
	putKey(pool, solanaPumpQuoteVault, testLPVault1)
	binary.LittleEndian.PutUint64(pool[solanaPumpLPSupply:], 400)
	binary.LittleEndian.PutUint64(pool[solanaPumpProtocolFees:], 30)
	binary.LittleEndian.PutUint64(pool[solanaPumpCreatorFees:], 10)
	reader := &fakeSolanaReader{
		tokens: map[string][]SolanaTokenAccount{solanaToken2022Program: {{Mint: testLPMint, Amount: 100}}},
		accounts: map[string]*SolanaAccount{
			testLPMint:   testMintAccount(solanaToken2022Program, testLPPool, 6),
			testLPPool:   {Owner: solanaPumpSwapProgram, Data: pool},
			testLPVault0: testVault(800),
			testLPVault1: testVault(440), // 40 owed in fees
			testUSDCMint: testMintAccount(solanaTokenProgram, testLPPool, 6),
			testWSOLMint: testMintAccount(solanaTokenProgram, testLPPool, 9),
		},
	}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{testWSOLMint: 1, testUSDCMint: 1}).
		Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaPumpSwapProtocol: {}, solanaRaydiumProtocol: {}}})
	snapshot := findSolanaSnapshot(response, solanaPumpSwapProtocol)
	if len(failures(response)) != 0 || snapshot == nil {
		t.Fatalf("errors %+v", failures(response))
	}
	components := snapshot.Groups[0].Components
	if components[0].AmountRaw != "200" || components[0].Token.Decimals != 6 || components[1].AmountRaw != "100" || components[1].Token.Decimals != 9 {
		t.Fatalf("a quarter of 800 and of 440-40: %+v", components)
	}
}

func TestSolanaRaydiumAMMSettlesPnLBeforeRedeeming(t *testing.T) {
	const target = "Q2sPHPdUWFMg7M7wwrQKLrn619cAucfRsmhVJffodSp"
	amm := make([]byte, solanaAMMSize)
	binary.LittleEndian.PutUint64(amm[solanaAMMStatus:], 6) // SwapOnly
	amm[solanaAMMCoinDecimals], amm[solanaAMMPCDecimals] = 6, 6
	binary.LittleEndian.PutUint64(amm[solanaAMMSysDecimals:], 1_000_000)
	binary.LittleEndian.PutUint64(amm[solanaAMMPnLNumerator:], 12)
	binary.LittleEndian.PutUint64(amm[solanaAMMPnLDenom:], 100)
	putKey(amm, solanaAMMCoinVault, testLPVault0)
	putKey(amm, solanaAMMPCVault, testLPVault1)
	putKey(amm, solanaAMMCoinMint, testWSOLMint)
	putKey(amm, solanaAMMPCMint, testUSDCMint)
	putKey(amm, solanaAMMLPMint, testLPMint)
	putKey(amm, solanaAMMTargetOrders, target)
	binary.LittleEndian.PutUint64(amm[solanaAMMLPAmount:], 1000)
	orders := make([]byte, 2208)
	binary.LittleEndian.PutUint64(orders[solanaTargetCalcPnLX:], 1_000_000_000)
	binary.LittleEndian.PutUint64(orders[solanaTargetCalcPnLY:], 1_000_000_000)
	const pool = "AgFnRLUScRD2E4nWQxW73hdbSN7eKEUb2jHX7tx9YTYc"
	reader := &fakeSolanaReader{
		tokens: map[string][]SolanaTokenAccount{solanaTokenProgram: {{Mint: testLPMint, Amount: 100}}},
		accounts: map[string]*SolanaAccount{
			testLPMint:   testMintAccount(solanaTokenProgram, solanaRaydiumAMMAuthority, 6),
			pool:         {Owner: solanaRaydiumAMMProgram, Data: amm},
			target:       {Owner: solanaRaydiumAMMProgram, Data: orders},
			testLPVault0: testVault(1_100_000_000),
			testLPVault1: testVault(1_100_000_000),
		},
	}
	engine, err := NewSolanaEngine(SolanaConfig{Reader: reader, Prices: fakeSolanaPrices{testWSOLMint: 1, testUSDCMint: 1}, Pools: fixedPools{testLPMint: pool}})
	if err != nil {
		t.Fatal(err)
	}
	response := engine.Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}}})
	snapshot := findSolanaSnapshot(response, solanaRaydiumProtocol)
	if len(failures(response)) != 0 || snapshot == nil {
		t.Fatalf("errors %+v", failures(response))
	}
	// The product grew from 1e9² to 1.1e9²: 1e8 a side, 12% of it taken as PnL, leaving
	// 1.088e9; a tenth of that.
	for _, component := range snapshot.Groups[0].Components {
		if component.AmountRaw != "108800000" {
			t.Fatalf("components %+v", snapshot.Groups[0].Components)
		}
	}
	// WithdrawOnly settles nothing.
	binary.LittleEndian.PutUint64(amm[solanaAMMStatus:], solanaAMMWithdrawOnly)
	response = engine.Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}}})
	if got := findSolanaSnapshot(response, solanaRaydiumProtocol).Groups[0].Components[0].AmountRaw; got != "110000000" {
		t.Fatalf("withdraw-only %s", got)
	}
}

func TestSolanaRaydiumKeepsResolvedPoolsBesideALookupFailure(t *testing.T) {
	const missingMint = "JUPyiwrYJFskUPiHa7hkeR8VUtAeFoSYbKedZNsDvCN"
	pool := make([]byte, solanaCPMMSize)
	copy(pool, solanaCPMMTag)
	putKey(pool, solanaCPMMVault0, testLPVault0)
	putKey(pool, solanaCPMMVault1, testLPVault1)
	putKey(pool, solanaCPMMLPMint, testLPMint)
	putKey(pool, solanaCPMMMint0, testWSOLMint)
	putKey(pool, solanaCPMMMint1, testUSDCMint)
	pool[solanaCPMMMint0Dec], pool[solanaCPMMMint1Dec] = 9, 6
	binary.LittleEndian.PutUint64(pool[solanaCPMMLPSupply:], 1000)
	reader := &fakeSolanaReader{
		tokens: map[string][]SolanaTokenAccount{solanaTokenProgram: {{Mint: testLPMint, Amount: 100}, {Mint: missingMint, Amount: 7}}},
		accounts: map[string]*SolanaAccount{
			testLPMint:   testMintAccount(solanaTokenProgram, solanaRaydiumCPMMAuthority, 9),
			missingMint:  testMintAccount(solanaTokenProgram, solanaRaydiumCPMMAuthority, 9),
			testLPPool:   {Owner: solanaRaydiumCPMMProgram, Data: pool},
			testLPVault0: testVault(1000),
			testLPVault1: testVault(2000),
		},
	}
	resolver := &checkedPools{pools: map[string]string{testLPMint: testLPPool}, err: errors.New("Raydium API: HTTP 503")}
	engine, err := NewSolanaEngine(SolanaConfig{Reader: reader, Prices: fakeSolanaPrices{testWSOLMint: 1, testUSDCMint: 1}, Pools: resolver})
	if err != nil {
		t.Fatal(err)
	}
	response := engine.Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}}})
	snapshot := findSolanaSnapshot(response, solanaRaydiumProtocol)
	if snapshot == nil || len(snapshot.Groups) != 1 || snapshot.Groups[0].Receipts[0].Mint != testLPMint {
		t.Fatalf("the resolved LP must be read: %+v", response.Snapshots)
	}
	if len(failures(response)) != 1 || failures(response)[0].Scope != "protocol" || !strings.Contains(failures(response)[0].Message, missingMint) {
		t.Fatalf("the unresolved LP must be reported: %+v", failures(response))
	}
	if resolver.confirmed[testLPMint] != testLPPool || len(resolver.rejected) != 0 {
		t.Fatalf("checked %v %v", resolver.confirmed, resolver.rejected)
	}

	// A pair the chain refuses goes back as rejected, not confirmed.
	resolver = &checkedPools{pools: map[string]string{testLPMint: testLPVault0}}
	engine, _ = NewSolanaEngine(SolanaConfig{Reader: reader, Prices: fakeSolanaPrices{}, Pools: resolver})
	engine.Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}}})
	if resolver.rejected[testLPMint] != testLPVault0 || len(resolver.confirmed) != 0 {
		t.Fatalf("checked %v %v", resolver.confirmed, resolver.rejected)
	}
}
