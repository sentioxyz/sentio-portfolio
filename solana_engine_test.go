package portfolio

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
)

const (
	testSolanaOwner   = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	testJitoSOLMint   = "J1toso1uCk3RLmjorhTtrVwY9HJ7X8V9yYac6Y7kGCPn"
	testJitoSOLPool   = "Jito4APyf642JPZPx3hGc6WWJ8zPKtRbRs4P815Awbb"
	testSPLStakePools = "SPoo1Ku8WFXoNDMHPsrGSTSG1Y47rzgn41SLUNakuHy"
)

type fakeSolanaReader struct {
	tokens   map[string][]SolanaTokenAccount
	accounts map[string]*SolanaAccount
	err      error
	reads    [][]string
	// failAccounts fails a MultipleAccounts read that includes this address.
	failAccounts string
}

func (r *fakeSolanaReader) TokenAccountsByOwner(_ context.Context, _ string, program string) ([]SolanaTokenAccount, uint64, error) {
	if r.err != nil {
		return nil, 0, r.err
	}
	return r.tokens[program], 100, nil
}

func (r *fakeSolanaReader) MultipleAccounts(_ context.Context, addresses []string) ([]*SolanaAccount, uint64, error) {
	r.reads = append(r.reads, addresses)
	if r.failAccounts != "" && slices.Contains(addresses, r.failAccounts) {
		return nil, 0, errors.New("read timed out")
	}
	out := make([]*SolanaAccount, len(addresses))
	for i, address := range addresses {
		out[i] = r.accounts[address]
	}
	return out, 101, nil
}

type fakeSolanaPrices map[string]float64

func (p fakeSolanaPrices) SolanaUSDPrices(_ context.Context, mints []string) (map[string]float64, []SolanaPriceFailure) {
	out := map[string]float64{}
	var failures []SolanaPriceFailure
	for _, mint := range mints {
		if price, ok := p[mint]; ok {
			out[mint] = price
		} else {
			failures = append(failures, SolanaPriceFailure{Mint: mint, Message: "no price for " + mint})
		}
	}
	return out, failures
}

func testStakePool(mint string, lamports, supply uint64) *SolanaAccount {
	data := make([]byte, 611)
	data[0] = solanaStakePoolType
	key, err := solanaDecodeKey(mint)
	if err != nil {
		panic(err)
	}
	copy(data[solanaStakePoolMintOffset:], key)
	binary.LittleEndian.PutUint64(data[solanaStakePoolLamportsOffset:], lamports)
	binary.LittleEndian.PutUint64(data[solanaStakePoolLamportsOffset+8:], supply)
	return &SolanaAccount{Owner: testSPLStakePools, Data: data}
}

func testJLPAccounts(aum uint64, supply uint64) (pool, mint *SolanaAccount) {
	data := make([]byte, 8, 2000)
	data = binary.LittleEndian.AppendUint32(data, 4)
	data = append(data, "Pool"...)
	data = binary.LittleEndian.AppendUint32(data, 2)
	data = append(data, make([]byte, 64)...)
	data = binary.LittleEndian.AppendUint64(data, aum)
	data = append(data, make([]byte, 8)...) // aum_usd's high half
	mintData := make([]byte, solanaMintSize)
	binary.LittleEndian.PutUint64(mintData[36:], supply)
	mintData[44] = solanaJLPDecimals
	return &SolanaAccount{Owner: solanaPerpsProgram, Data: data}, &SolanaAccount{Owner: solanaTokenProgram, Data: mintData}
}

func newTestSolanaEngine(t *testing.T, reader SolanaReader, prices SolanaPrices) *SolanaEngine {
	t.Helper()
	engine, err := NewSolanaEngine(SolanaConfig{Reader: reader, Prices: prices})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func findSolanaSnapshot(response *SolanaResponse, protocolID string) *SolanaSnapshot {
	for i := range response.Snapshots {
		if response.Snapshots[i].ProtocolID == protocolID {
			return &response.Snapshots[i]
		}
	}
	return nil
}

func TestSolanaEngineValuesLSTAndJLP(t *testing.T) {
	pool, mint := testJLPAccounts(3_000_000_000, 1_000_000_000) // AUM $3000 over 1000 JLP: $3
	reader := &fakeSolanaReader{
		tokens: map[string][]SolanaTokenAccount{
			// One mint across two token accounts sums; a zero balance and an unknown mint are ignored.
			solanaTokenProgram: {
				{Mint: testJitoSOLMint, Amount: 1_000_000_000},
				{Mint: testJitoSOLMint, Amount: 1_000_000_000},
				{Mint: "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", Amount: 5},
				{Mint: solanaJLPMint, Amount: 0},
			},
			solanaToken2022Program: {{Mint: solanaJLPMint, Amount: 2_000_000}},
		},
		accounts: map[string]*SolanaAccount{
			testJitoSOLPool: testStakePool(testJitoSOLMint, 1_300, 1_000), // 1.3 SOL per JitoSOL
			solanaJLPPool:   pool,
			solanaJLPMint:   mint,
		},
	}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{"": 100}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{})
	if len(failures(response)) != 0 {
		t.Fatalf("errors: %+v", failures(response))
	}
	if response.Slot != 101 || len(response.SupportedProtocols) != len(solanaProtocols) {
		t.Fatalf("slot %d, %d protocols", response.Slot, len(response.SupportedProtocols))
	}

	jito := findSolanaSnapshot(response, "jito-liquid-staking")
	if jito == nil || len(jito.Groups) != 1 {
		t.Fatalf("jito snapshot: %+v", jito)
	}
	group := jito.Groups[0]
	if got := group.Components[0].AmountRaw; got != "2600000000" {
		t.Fatalf("2 JitoSOL at 1.3 redeems %s lamports", got)
	}
	if group.ValueUSD == nil || math.Abs(*group.ValueUSD-260) > 1e-9 {
		t.Fatalf("value %v", group.ValueUSD)
	}
	if len(group.Receipts) != 1 || group.Receipts[0] != (SolanaReceipt{Mint: testJitoSOLMint, AmountRaw: "2000000000"}) {
		t.Fatalf("receipts %+v", group.Receipts)
	}

	jlp := findSolanaSnapshot(response, solanaJLPProtocol)
	if jlp == nil || jlp.ValueUSD == nil || math.Abs(*jlp.ValueUSD-6) > 1e-9 {
		t.Fatalf("2 JLP at $3: %+v", jlp)
	}
	if response.Prices[""] != 100 || response.Prices[solanaJLPMint] != 3 {
		t.Fatalf("prices %v", response.Prices)
	}
	if findSolanaSnapshot(response, "binance-staked-sol") != nil {
		t.Fatal("a protocol holding nothing has no snapshot")
	}
}

func TestSolanaEngineKeepsReceiptsOfUnpricedGroupsOut(t *testing.T) {
	reader := &fakeSolanaReader{
		tokens:   map[string][]SolanaTokenAccount{solanaTokenProgram: {{Mint: testJitoSOLMint, Amount: 1_000}}},
		accounts: map[string]*SolanaAccount{testJitoSOLPool: testStakePool(testJitoSOLMint, 1, 1)},
	}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{})
	jito := findSolanaSnapshot(response, "jito-liquid-staking")
	if jito == nil || jito.ValueUSD != nil || jito.Groups[0].ValueUSD != nil || jito.Groups[0].Receipts != nil {
		t.Fatalf("an unpriced group keeps no value and no receipts: %+v", jito)
	}
	if len(failures(response)) != 1 || failures(response)[0].Scope != "pricing" {
		t.Fatalf("errors %+v", failures(response))
	}
}

type unavailableSolanaPrices struct{}

func (unavailableSolanaPrices) SolanaUSDPrices(_ context.Context, mints []string) (map[string]float64, []SolanaPriceFailure) {
	return nil, []SolanaPriceFailure{{Message: "price service down", Unavailable: true}}
}

func TestSolanaEngineReportsPricesItDidNotFetchAsIncomplete(t *testing.T) {
	reader := &fakeSolanaReader{
		tokens:   map[string][]SolanaTokenAccount{solanaTokenProgram: {{Mint: testJitoSOLMint, Amount: 1_000}}},
		accounts: map[string]*SolanaAccount{testJitoSOLPool: testStakePool(testJitoSOLMint, 1, 1)},
	}
	response := newTestSolanaEngine(t, reader, unavailableSolanaPrices{}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{})
	scopes := []string{}
	for _, scanError := range failures(response) {
		scopes = append(scopes, scanError.Scope)
	}
	if strings.Join(scopes, ",") != "pricing,incomplete" {
		t.Fatalf("errors %+v", failures(response))
	}
	// A missing quote alone is an ordinary pricing error, not an incomplete response.
	response = newTestSolanaEngine(t, reader, fakeSolanaPrices{}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{})
	if len(failures(response)) != 1 || failures(response)[0].Scope != "pricing" {
		t.Fatalf("errors %+v", failures(response))
	}
}

func TestSolanaEngineFailsOnlyTheProtocolWhoseAccountIsWrong(t *testing.T) {
	pool, mint := testJLPAccounts(1, 1)
	reader := &fakeSolanaReader{
		tokens: map[string][]SolanaTokenAccount{solanaTokenProgram: {
			{Mint: testJitoSOLMint, Amount: 1},
			{Mint: solanaJLPMint, Amount: 1},
		}},
		accounts: map[string]*SolanaAccount{
			// The pool of another mint must not value JitoSOL.
			testJitoSOLPool: testStakePool("BNso1VUJnh4zcfpZa6986Ea66P6TCp59hvtNJ8b1X85", 1, 1),
			solanaJLPPool:   pool,
			solanaJLPMint:   mint,
		},
	}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{"": 1}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{})
	if len(failures(response)) != 1 || failures(response)[0].ProtocolID != "jito-liquid-staking" || failures(response)[0].Scope != "protocol" {
		t.Fatalf("errors %+v", failures(response))
	}
	if findSolanaSnapshot(response, "jito-liquid-staking") != nil || findSolanaSnapshot(response, solanaJLPProtocol) == nil {
		t.Fatal("JLP is read even though JitoSOL failed")
	}
}

func TestSolanaEngineReportsEveryProtocolWhenTheScanFails(t *testing.T) {
	reader := &fakeSolanaReader{err: errors.New("dial https://rpc.example/key-123: refused")}
	options := SolanaScanOptions{ProtocolIDs: map[string]struct{}{"jito-liquid-staking": {}, solanaJLPProtocol: {}}}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{}).Scan(context.Background(), testSolanaOwner, options)
	if len(response.SupportedProtocols) != 2 || len(failures(response)) != 2 {
		t.Fatalf("protocols %+v, errors %+v", response.SupportedProtocols, failures(response))
	}
	for _, scanError := range failures(response) {
		if strings.Contains(scanError.Message, "key-123") {
			t.Fatalf("an endpoint leaked: %s", scanError.Message)
		}
	}
}

func TestSolanaEngineReadsOnlyObligationsForAnEmptyWallet(t *testing.T) {
	reader := &fakeSolanaReader{}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{})
	// Only Kamino's obligation addresses are read: they are derived from the owner, not its holdings.
	if len(failures(response)) != 0 || len(response.Snapshots) != 0 || len(reader.reads) != 1 || len(reader.reads[0]) != len(solanaKaminoMarkets) {
		t.Fatalf("errors %+v, snapshots %+v, reads %v", failures(response), response.Snapshots, reader.reads)
	}
}

func TestSolanaKeysRoundTrip(t *testing.T) {
	for _, address := range []string{testSolanaOwner, "11111111111111111111111111111111", solanaJLPMint} {
		key, err := solanaDecodeKey(address)
		if err != nil || len(key) != 32 || solanaEncodeKey(key) != address {
			t.Fatalf("%s: %x %v", address, key, err)
		}
	}
	for _, bad := range []string{"", "0OIl", strings.Repeat("z", 44), "2"} {
		if _, err := solanaDecodeKey(bad); err == nil {
			t.Fatalf("%q decoded", bad)
		}
	}
}

func TestSolanaLSTTableIsConsistent(t *testing.T) {
	protocols := map[string]bool{}
	for _, info := range solanaProtocols {
		protocols[info.ID] = true
	}
	for mint, lst := range solanaLSTs {
		if !protocols[lst.Protocol] || lst.Protocol == solanaJLPProtocol || lst.Symbol == "" {
			t.Fatalf("%s: %+v", mint, lst)
		}
		for _, key := range []string{lst.Mint, lst.Pool, lst.Program} {
			if _, err := solanaDecodeKey(key); err != nil {
				t.Fatalf("%s: invalid key %s", mint, key)
			}
		}
	}
	if solanaLSTs[testJitoSOLMint].Pool != testJitoSOLPool {
		t.Fatal("JitoSOL's pool")
	}
}

func TestSolanaFindProgramAddress(t *testing.T) {
	// The associated token account of a wallet's JitoSOL, read from mainnet.
	owner, _ := solanaDecodeKey("9DrvZvyWh1HuAoZxvYWMvkf2XCzryCpGgHqrMjyDWpmo")
	program, _ := solanaDecodeKey(solanaTokenProgram)
	mint, _ := solanaDecodeKey(testJitoSOLMint)
	got, err := solanaFindProgramAddress([][]byte{owner, program, mint}, "ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL")
	if err != nil || got != "EJC7dnqb4PUFoXEn7BCah3di91qYCVo7CVmgQ5md7StH" {
		t.Fatalf("got %s, %v", got, err)
	}
	if key, _ := solanaDecodeKey(testSolanaOwner); !solanaOnCurve(key) {
		t.Fatal("a wallet is on the curve")
	}
}

// failures is what a scan reports besides its coverage notes, which every scan of Kamino Lend and
// Jupiter Lend carries.
func failures(response *SolanaResponse) []ScanError {
	var out []ScanError
	for _, err := range response.Errors {
		if err.Scope != "coverage" {
			out = append(out, err)
		}
	}
	return out
}

func TestSolanaEngineStatesWhatKaminoAndJupiterLendLeaveOut(t *testing.T) {
	// An account whose only positions are ones the engine does not read gets no snapshot, and the
	// notes say what was not read.
	reader := &fakeSolanaReader{tokens: map[string][]SolanaTokenAccount{}, accounts: map[string]*SolanaAccount{}}
	response := newTestSolanaEngine(t, reader, fakeSolanaPrices{}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{})
	notes := map[string]string{}
	for _, err := range response.Errors {
		if err.Scope != "coverage" {
			t.Fatalf("errors %+v", response.Errors)
		}
		notes[err.ProtocolID] = err.Message
	}
	if len(response.Snapshots) != 0 || !strings.Contains(notes[solanaKaminoProtocol], "multiply and leverage obligations are not read") ||
		!strings.Contains(notes[solanaJupiterLendProtocol], "borrow vault positions are not read") || len(notes) != 2 {
		t.Fatalf("notes %v, snapshots %+v", notes, response.Snapshots)
	}
	// Only the protocols asked for carry one.
	response = newTestSolanaEngine(t, reader, fakeSolanaPrices{}).Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaJLPProtocol: {}}})
	if len(response.Errors) != 0 {
		t.Fatalf("errors %+v", response.Errors)
	}
}
