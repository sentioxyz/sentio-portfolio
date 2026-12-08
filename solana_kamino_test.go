package portfolio

import (
	"context"
	"encoding/binary"
	"math"
	"math/big"
	"testing"
	"time"
)

const (
	testKaminoMarket     = "7u3HeHxYDLhnCoErrtycNokbQYbWGzLs6JSDqGAv5PfF"
	testKaminoSOLReserve = "d4A2prbA2whesmvHaL88BH6Ewn5N4bTSU2Ze8P6Bc4Q"
	testKaminoUSDReserve = "D6q6wuQSrifJKZYpR1M8R4YawnLDtDsMmWM1NbBmgJ59"
	testUSDCMint         = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	testWSOLMint         = "So11111111111111111111111111111111111111112"
)

func putKey(data []byte, at int, key string) {
	decoded, err := solanaDecodeKey(key)
	if err != nil {
		panic(err)
	}
	copy(data[at:], decoded)
}

func putLittle(data []byte, at int, value *big.Int, size int) {
	be := value.FillBytes(make([]byte, size))
	for i := range size {
		data[at+i] = be[size-1-i]
	}
}

func scaled(units int64) *big.Int { return new(big.Int).Lsh(big.NewInt(units), solanaKaminoScaleBits) }

// testKaminoObligation deposits collateral in the SOL reserve and borrows scaled debt from the USD
// one, the debt last accrued at cumulative rate 1.
func testKaminoObligation(owner string, collateral uint64, debt int64) *SolanaAccount {
	data := make([]byte, solanaKaminoObligationSize)
	copy(data, solanaKaminoObligationTag)
	putKey(data, solanaKaminoObligationMarket, testKaminoMarket)
	putKey(data, solanaKaminoObligationOwner, owner)
	putKey(data, solanaKaminoDeposits, testKaminoSOLReserve)
	binary.LittleEndian.PutUint64(data[solanaKaminoDeposits+32:], collateral)
	putKey(data, solanaKaminoBorrows, testKaminoUSDReserve)
	putLittle(data, solanaKaminoBorrows+solanaKaminoBorrowCumulative, scaled(1), 32)
	putLittle(data, solanaKaminoBorrows+solanaKaminoBorrowAmountScaled, scaled(debt), 16)
	return &SolanaAccount{Owner: solanaKaminoProgram, Data: data}
}

// testKaminoReserve has available liquidity, borrows, collateral supply and a cumulative rate,
// last updated at slot 1000 with a flat curve of rateBps.
func testKaminoReserve(mint, name string, decimals uint64, available uint64, borrowed int64, collateral uint64, cumulative int64, rateBps uint32) *SolanaAccount {
	data := make([]byte, 8616)
	copy(data, solanaKaminoReserveTag)
	binary.LittleEndian.PutUint64(data[solanaKaminoReserveSlot:], 1000)
	putKey(data, solanaKaminoReserveMarket, testKaminoMarket)
	putKey(data, solanaKaminoLiquidityMint, mint)
	binary.LittleEndian.PutUint64(data[solanaKaminoAvailable:], available)
	putLittle(data, solanaKaminoBorrowedScaled, scaled(borrowed), 16)
	binary.LittleEndian.PutUint64(data[solanaKaminoMintDecimals:], decimals)
	putLittle(data, solanaKaminoReserveCumulative, scaled(cumulative), 32)
	binary.LittleEndian.PutUint64(data[solanaKaminoCollateralSupply:], collateral)
	for i := range 11 {
		binary.LittleEndian.PutUint32(data[solanaKaminoBorrowCurve+8*i:], uint32(i*1000))
		binary.LittleEndian.PutUint32(data[solanaKaminoBorrowCurve+8*i+4:], rateBps)
	}
	copy(data[solanaKaminoTokenName:], name)
	return &SolanaAccount{Owner: solanaKaminoProgram, Data: data}
}

func TestSolanaKaminoValuesAPlainObligation(t *testing.T) {
	obligations, err := solanaKaminoObligations(testSolanaOwner)
	if err != nil {
		t.Fatal(err)
	}
	var address string
	for candidate, market := range obligations {
		if market.Market == testKaminoMarket {
			address = candidate
		}
	}
	reader := &fakeSolanaReader{accounts: map[string]*SolanaAccount{
		address: testKaminoObligation(testSolanaOwner, 100, 50),
		// 300 liquidity (100 available + 200 borrowed) backs 200 collateral: 1.5 per collateral.
		testKaminoSOLReserve: testKaminoReserve(testWSOLMint, "SOL", 9, 100, 200, 200, 1, 0),
		testKaminoUSDReserve: testKaminoReserve(testUSDCMint, "USDC", 6, 1000, 0, 1000, 0, 0),
	}}
	// The debt was taken at rate 1 and the reserve has since reached 1.1.
	putLittle(reader.accounts[testKaminoUSDReserve].Data, solanaKaminoReserveCumulative, new(big.Int).Div(scaled(11), big.NewInt(10)), 32)

	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{testWSOLMint: 100, testUSDCMint: 1}).
		Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaKaminoProtocol: {}}})
	if len(failures(response)) != 0 {
		t.Fatalf("errors %+v", failures(response))
	}
	kamino := findSolanaSnapshot(response, solanaKaminoProtocol)
	if kamino == nil || len(kamino.Groups) != 1 {
		t.Fatalf("snapshot %+v", kamino)
	}
	group := kamino.Groups[0]
	if group.Label != "SOL/BTC Market" || len(group.Components) != 2 {
		t.Fatalf("group %+v", group)
	}
	deposit, borrow := group.Components[0], group.Components[1]
	if deposit.Kind != "asset" || deposit.Token != (SolanaToken{Mint: testWSOLMint, Symbol: "SOL", Decimals: 9}) || deposit.AmountRaw != "150" {
		t.Fatalf("100 collateral at 1.5: %+v", deposit)
	}
	if borrow.Kind != "debt" || borrow.Token.Symbol != "USDC" || borrow.AmountRaw != "55" {
		t.Fatalf("50 grown by 1.1: %+v", borrow)
	}
	if group.ValueUSD == nil || math.Abs(*group.ValueUSD-(150e-9*100-55e-6)) > 1e-12 || group.Receipts != nil {
		t.Fatalf("value %v, receipts %v", group.ValueUSD, group.Receipts)
	}
}

func TestSolanaKaminoRejectsAnotherOwnersObligation(t *testing.T) {
	obligations, _ := solanaKaminoObligations(testSolanaOwner)
	reader := &fakeSolanaReader{accounts: map[string]*SolanaAccount{}}
	for address := range obligations {
		reader.accounts[address] = testKaminoObligation(testJitoSOLPool, 1, 1)
		break
	}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{}).
		Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaKaminoProtocol: {}}})
	if len(failures(response)) != 1 || failures(response)[0].ProtocolID != solanaKaminoProtocol {
		t.Fatalf("errors %+v", failures(response))
	}
}

func TestSolanaKaminoAccruesAnIdleReserve(t *testing.T) {
	// A year of seconds at 10% on a reserve whose last update was a year ago.
	reserve := testKaminoReserve(testUSDCMint, "USDC", 6, 0, 100, 100, 1, 1000)
	reserve.Data[solanaKaminoInterestBasis] = 1
	now := time.Unix(1_800_000_000, 0)
	binary.LittleEndian.PutUint32(reserve.Data[solanaKaminoReserveTimestamp:], uint32(now.Unix()-solanaKaminoSecondsPerYear))
	parsed, err := solanaKaminoParseReserve(reserve, testKaminoMarket, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	growth, _ := new(big.Float).Quo(parsed.cumulative, new(big.Float).SetInt(scaled(1))).Float64()
	// Three terms of (1 + 0.1/n)^n: just under e^0.1.
	if math.Abs(growth-math.Exp(0.1)) > 1e-4 || growth > math.Exp(0.1) {
		t.Fatalf("growth %v", growth)
	}
	if rate := solanaKaminoCurveRate(reserve.Data[solanaKaminoBorrowCurve:], 0.5); rate != 0.1 {
		t.Fatalf("flat curve rate %v", rate)
	}
}

func TestSolanaJupiterLendValuesJLTokens(t *testing.T) {
	jlUSDC := solanaJupiterLendTokens["9BEcn9aPEmhSPbPQeFGjidRiEKki46fVQDyPpSQXPA2D"]
	data := make([]byte, solanaJupiterLendingSize)
	copy(data, solanaJupiterLendingTag)
	putKey(data, solanaJupiterLendingMint, jlUSDC.Mint)
	putKey(data, solanaJupiterLendingTokenMint, jlUSDC.JLMint)
	binary.LittleEndian.PutUint64(data[solanaJupiterLendingExchangePrice:], 1_250_000_000_000) // 1.25
	reader := &fakeSolanaReader{
		tokens:   map[string][]SolanaTokenAccount{solanaTokenProgram: {{Mint: jlUSDC.JLMint, Amount: 4_000_000}}},
		accounts: map[string]*SolanaAccount{jlUSDC.Lending: {Owner: solanaJupiterLendProgram, Data: data}},
	}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{testUSDCMint: 1}).
		Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaJupiterLendProtocol: {}}})
	snapshot := findSolanaSnapshot(response, solanaJupiterLendProtocol)
	if len(failures(response)) != 0 || snapshot == nil || snapshot.Groups[0].Components[0].AmountRaw != "5000000" ||
		snapshot.Groups[0].Receipts[0].Mint != jlUSDC.JLMint || *snapshot.ValueUSD != 5 {
		t.Fatalf("4 jlUSDC at 1.25: %+v %+v", snapshot, failures(response))
	}
	// A lending account of another mint must not value it.
	putKey(data, solanaJupiterLendingMint, testWSOLMint)
	response = newTestSolanaEngine(t, reader, fakeSolanaPrices{testUSDCMint: 1}).
		Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaJupiterLendProtocol: {}}})
	if len(failures(response)) != 1 || findSolanaSnapshot(response, solanaJupiterLendProtocol) != nil {
		t.Fatalf("errors %+v", failures(response))
	}
}

func TestSolanaReserveReadFailureCostsOnlyKamino(t *testing.T) {
	obligations, _ := solanaKaminoObligations(testSolanaOwner)
	var address string
	for candidate, market := range obligations {
		if market.Market == testKaminoMarket {
			address = candidate
		}
	}
	reader := &fakeSolanaReader{
		tokens: map[string][]SolanaTokenAccount{solanaTokenProgram: {{Mint: testJitoSOLMint, Amount: 1_000}}},
		accounts: map[string]*SolanaAccount{
			testJitoSOLPool: testStakePool(testJitoSOLMint, 1, 1),
			address:         testKaminoObligation(testSolanaOwner, 100, 50),
		},
		// The second round, the obligation's reserves, fails.
		failAccounts: testKaminoSOLReserve,
	}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{"": 1}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{})
	if len(failures(response)) != 1 || failures(response)[0].ProtocolID != solanaKaminoProtocol {
		t.Fatalf("errors %+v", failures(response))
	}
	if findSolanaSnapshot(response, "jito-liquid-staking") == nil {
		t.Fatal("JitoSOL, read in the first round, is still valued")
	}
}
