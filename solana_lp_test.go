package portfolio

import (
	"context"
	"encoding/binary"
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
	if len(response.Errors) != 0 || snapshot == nil {
		t.Fatalf("errors %+v", response.Errors)
	}
	group := snapshot.Groups[0]
	// A tenth of the supply: 100 of 1000 SOL-side and 200 of 2000 USDC-side.
	if group.Components[0].AmountRaw != "100" || group.Components[1].AmountRaw != "200" || group.Receipts[0].Mint != testLPMint {
		t.Fatalf("group %+v", group)
	}

	// A resolver that names another pool is not believed.
	engine, _ = NewSolanaEngine(SolanaConfig{Reader: reader, Prices: fakeSolanaPrices{}, Pools: fixedPools{testLPMint: testLPVault0}})
	response = engine.Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}}})
	if len(response.Errors) != 1 || response.Errors[0].ProtocolID != solanaRaydiumProtocol {
		t.Fatalf("errors %+v", response.Errors)
	}
	// Without a resolver, a Raydium LP is reported unread.
	response = newTestSolanaEngine(t, reader, fakeSolanaPrices{}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaRaydiumProtocol: {}}})
	if len(response.Errors) != 1 || response.Errors[0].ProtocolID != solanaRaydiumProtocol {
		t.Fatalf("errors %+v", response.Errors)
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
	if len(response.Errors) != 0 || snapshot == nil {
		t.Fatalf("errors %+v", response.Errors)
	}
	components := snapshot.Groups[0].Components
	if components[0].AmountRaw != "200" || components[0].Token.Decimals != 6 || components[1].AmountRaw != "100" || components[1].Token.Decimals != 9 {
		t.Fatalf("a quarter of 800 and of 440-40: %+v", components)
	}
}
