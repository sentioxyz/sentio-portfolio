package portfolio

import (
	"context"
	"encoding/binary"
	"math"
	"math/big"
	"strconv"
	"testing"
)

const testOrcaWhirlpool = "Czfq3xZZDmsdGdUyrNLtRhGc47cXcZtLG4crryfu44zE"

func testOrcaPositionAccount(nft string, liquidity int64, lower, upper int32) *SolanaAccount {
	data := make([]byte, solanaOrcaPositionSize)
	copy(data, solanaOrcaPositionTag)
	putKey(data, solanaOrcaPositionWhirlpool, testOrcaWhirlpool)
	putKey(data, solanaOrcaPositionMint, nft)
	putLittle(data, solanaOrcaPositionLiquidity, big.NewInt(liquidity), 16)
	binary.LittleEndian.PutUint32(data[solanaOrcaPositionLower:], uint32(lower))
	binary.LittleEndian.PutUint32(data[solanaOrcaPositionUpper:], uint32(upper))
	return &SolanaAccount{Owner: solanaOrcaProgram, Data: data}
}

// testOrcaAccounts is a SOL/USDC whirlpool at tick 0 (price 1 in raw units) and the two mints.
func testOrcaAccounts() map[string]*SolanaAccount {
	pool := make([]byte, solanaOrcaWhirlpoolSize)
	copy(pool, solanaOrcaWhirlpoolTag)
	putLittle(pool, solanaOrcaWhirlpoolPrice, new(big.Int).Lsh(big.NewInt(1), 64), 16)
	putKey(pool, solanaOrcaWhirlpoolMintA, testWSOLMint)
	putKey(pool, solanaOrcaWhirlpoolMintB, testUSDCMint)
	mint := func(decimals byte) *SolanaAccount {
		data := make([]byte, solanaMintSize)
		data[44] = decimals
		return &SolanaAccount{Owner: solanaTokenProgram, Data: data}
	}
	return map[string]*SolanaAccount{testOrcaWhirlpool: {Owner: solanaOrcaProgram, Data: pool}, testWSOLMint: mint(9), testUSDCMint: mint(6)}
}

func TestSolanaOrcaValuesAPositionAndABundle(t *testing.T) {
	positionNFT, bundleNFT := testJitoSOLPool, testKaminoSOLReserve // any two keys
	reader := &fakeSolanaReader{
		tokens:   map[string][]SolanaTokenAccount{solanaToken2022Program: {{Mint: positionNFT, Amount: 1}, {Mint: bundleNFT, Amount: 1}}},
		accounts: testOrcaAccounts(),
	}
	nftKey, _ := solanaDecodeKey(positionNFT)
	address, _ := solanaOrcaAddress([]byte("position"), nftKey)
	// In range around price 1: both tokens.
	reader.accounts[address] = testOrcaPositionAccount(positionNFT, 1_000_000_000, -100, 100)

	bundleKey, _ := solanaDecodeKey(bundleNFT)
	bundle, _ := solanaOrcaAddress([]byte("position_bundle"), bundleKey)
	data := make([]byte, solanaOrcaBundleSize)
	copy(data, solanaOrcaBundleTag)
	putKey(data, solanaOrcaBundleMint, bundleNFT)
	data[solanaOrcaBundleBitmap+1] = 1 << 2 // index 10
	reader.accounts[bundle] = &SolanaAccount{Owner: solanaOrcaProgram, Data: data}
	bundled, _ := solanaOrcaAddress([]byte("bundled_position"), bundleKey, []byte(strconv.Itoa(10)))
	// Above the price: token A only.
	reader.accounts[bundled] = testOrcaPositionAccount(bundleNFT, 1_000_000_000, 100, 200)

	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{testWSOLMint: 1, testUSDCMint: 1}).
		Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaOrcaProtocol: {}}})
	snapshot := findSolanaSnapshot(response, solanaOrcaProtocol)
	if len(failures(response)) != 0 || snapshot == nil || len(snapshot.Groups) != 2 {
		t.Fatalf("errors %+v, snapshot %+v", failures(response), snapshot)
	}
	amounts := map[string][2]float64{}
	for _, group := range snapshot.Groups {
		a, _ := strconv.ParseFloat(group.Components[0].AmountRaw, 64)
		b, _ := strconv.ParseFloat(group.Components[1].AmountRaw, 64)
		amounts[group.Metadata["position"].(string)] = [2]float64{a, b}
	}
	// L·(1/√pa − 1/√pb) and L·(√pb − √pa) with √p = 1.0001^(tick/2).
	sqrt := func(tick float64) float64 { return math.Pow(1.0001, tick/2) }
	inRange := [2]float64{1e9 * (1 - 1/sqrt(100)), 1e9 * (1 - sqrt(-100))}
	above := [2]float64{1e9 * (1/sqrt(100) - 1/sqrt(200)), 0}
	for name, want := range map[string][2]float64{address: inRange, bundled: above} {
		got := amounts[name]
		for i := range 2 {
			if math.Abs(got[i]-want[i]) > 2 {
				t.Fatalf("%s token %d: got %v, want %v", name, i, got[i], want[i])
			}
		}
	}
}

func TestSolanaOrcaRefusesTooManyCandidates(t *testing.T) {
	var accounts []SolanaTokenAccount
	for i := range solanaOrcaMaxCandidates + 1 {
		key := make([]byte, 32)
		binary.BigEndian.PutUint32(key[28:], uint32(i+1))
		accounts = append(accounts, SolanaTokenAccount{Mint: solanaEncodeKey(key), Amount: 1})
	}
	reader := &fakeSolanaReader{tokens: map[string][]SolanaTokenAccount{solanaTokenProgram: accounts}}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{}).
		Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaOrcaProtocol: {}}})
	if len(failures(response)) != 1 || failures(response)[0].ProtocolID != solanaOrcaProtocol {
		t.Fatalf("errors %+v", failures(response))
	}
}
