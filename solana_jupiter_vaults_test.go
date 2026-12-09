package portfolio

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"
)

// Recorded from mainnet on 2026-12-09: a plain SOL/USDC position, and a wallet with two
// liquidated positions (SOL/USDC and JLP/USDS). The amounts were reconciled against Jupiter's own
// positions API within 1e-5.
//
//go:embed solana-jupiter-vaults-fixture.json
var jupiterVaultsFixtureJSON []byte

type jupiterVaultsFixture struct {
	Owner    string                          `json:"owner"`
	Now      int64                           `json:"now"`
	Tokens   map[string][]SolanaTokenAccount `json:"tokens"`
	Accounts map[string]*struct {
		Owner string `json:"owner"`
		Data  string `json:"data"`
	} `json:"accounts"`
}

func TestJupiterVaultPositionsFromRecordedAccounts(t *testing.T) {
	var fixtures []jupiterVaultsFixture
	if err := json.Unmarshal(jupiterVaultsFixtureJSON, &fixtures); err != nil {
		t.Fatal(err)
	}
	want := map[string][][3]string{
		"45Z7Scps5X5DeijaaXxhHDeHitgPspkuiCJkiWJamBme": {{"jupiter-lend:vault:1:11384", "1320005248", "40000180"}},
		"HKt15ppjESovrM2qdEzVktD6kBBkYscGqX5fbPu4XGp9": {
			{"jupiter-lend:vault:1:133", "207111535", "9205899"},
			{"jupiter-lend:vault:34:221", "13569656", "36255687"},
		},
	}
	positions := map[string][]jupiterVaultID{
		"45Z7Scps5X5DeijaaXxhHDeHitgPspkuiCJkiWJamBme": {{1, 11384}},
		"HKt15ppjESovrM2qdEzVktD6kBBkYscGqX5fbPu4XGp9": {{1, 133}, {34, 221}},
	}
	for _, fixture := range fixtures {
		reader := &fakeSolanaReader{tokens: fixture.Tokens, accounts: map[string]*SolanaAccount{}}
		for address, account := range fixture.Accounts {
			if account == nil {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(account.Data)
			if err != nil {
				t.Fatal(err)
			}
			reader.accounts[address] = &SolanaAccount{Owner: account.Owner, Data: data}
		}
		now := time.Unix(fixture.Now, 0)
		engine, err := NewSolanaEngine(SolanaConfig{Reader: reader, Prices: fakeSolanaPrices{}, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		// The index as a build would leave it, holding only these positions' vaults and mints.
		index := engine.jupiterVaults
		index.vaults, index.built, index.readAt = map[uint16]jupiterVault{}, true, now
		for _, id := range positions[fixture.Owner] {
			vault, err := jupiterParseVault(id.vault, reader.accounts[jupiterVaultPDA("vault_state", id.vault)], reader.accounts[jupiterVaultPDA("vault_config", id.vault)])
			if err != nil {
				t.Fatal(err)
			}
			index.vaults[id.vault] = vault
			index.mints[jupiterPositionPDA("position_mint", id.vault, id.position)] = id
		}
		response := engine.Scan(context.Background(), fixture.Owner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaJupiterLendProtocol: {}}})
		if hasProtocolError(response) {
			t.Fatalf("%s: %+v", fixture.Owner, response.Errors)
		}
		var got [][3]string
		for _, snapshot := range response.Snapshots {
			for _, group := range snapshot.Groups {
				if strings.HasPrefix(group.ID, "jupiter-lend:vault:") && len(group.Components) == 2 {
					got = append(got, [3]string{group.ID, group.Components[0].AmountRaw, group.Components[1].AmountRaw})
				}
			}
		}
		if len(got) != len(want[fixture.Owner]) {
			t.Fatalf("%s: got %v, want %v", fixture.Owner, got, want[fixture.Owner])
		}
		for i := range got {
			if got[i] != want[fixture.Owner][i] {
				t.Errorf("%s: got %v, want %v", fixture.Owner, got[i], want[fixture.Owner][i])
			}
		}

		// A failed read costs only the positions that needed it, and says how many.
		if fixture.Owner == "HKt15ppjESovrM2qdEzVktD6kBBkYscGqX5fbPu4XGp9" {
			reader.failAccounts = jupiterTickPDA(1, mustJupiterPositionTick(t, reader, 1, 133))
			response = engine.Scan(context.Background(), fixture.Owner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaJupiterLendProtocol: {}}})
			if !hasProtocolMessage(response, "borrow vault positions not read") {
				t.Fatalf("errors %+v", response.Errors)
			}
		}
	}
}

func mustJupiterPositionTick(t *testing.T, reader *fakeSolanaReader, vault uint16, position uint32) int32 {
	t.Helper()
	account := reader.accounts[jupiterPositionPDA("position", vault, position)]
	if account == nil {
		t.Fatal("position not recorded")
	}
	return int32(binary.LittleEndian.Uint32(account.Data[8+39:]))
}

func hasProtocolError(response *SolanaResponse) bool {
	for _, err := range response.Errors {
		if err.Scope == "protocol" {
			return true
		}
	}
	return false
}

func hasProtocolMessage(response *SolanaResponse, text string) bool {
	for _, err := range response.Errors {
		if err.Scope == "protocol" && strings.Contains(err.Message, text) {
			return true
		}
	}
	return false
}

// testJupiterVaultAccounts builds a vault's state and config accounts.
func testJupiterVaultAccounts(id uint16, vaultType uint8, supplyMint, borrowMint string, next uint32) (state, config *SolanaAccount) {
	le := binary.LittleEndian
	s := append(bytes.Clone(jupiterVaultStateTag), make([]byte, 119)...)
	le.PutUint16(s[8:], id)
	for _, offset := range []int{75, 83, 91, 99} {
		le.PutUint64(s[8+offset:], solanaJupiterExchangePrecision)
	}
	le.PutUint32(s[8+107:], next)
	c := append(bytes.Clone(jupiterVaultConfigTag), make([]byte, 211)...)
	le.PutUint16(c[8:], id)
	c[8+17] = vaultType
	for offset, mint := range map[int]string{146: supplyMint, 178: borrowMint} {
		key, err := solanaDecodeKey(mint)
		if err != nil {
			panic(err)
		}
		copy(c[8+offset:], key)
	}
	return &SolanaAccount{Owner: solanaJupiterVaultsProgram, Data: s}, &SolanaAccount{Owner: solanaJupiterVaultsProgram, Data: c}
}

func TestJupiterVaultIndexBuildsExtendsAndNotesSmartVaults(t *testing.T) {
	reader := &fakeSolanaReader{accounts: map[string]*SolanaAccount{}, tokens: map[string][]SolanaTokenAccount{}}
	put := func(id uint16, vaultType uint8, next uint32) {
		state, config := testJupiterVaultAccounts(id, vaultType, testWSOLMint, testUSDCMint, next)
		reader.accounts[jupiterVaultPDA("vault_state", id)], reader.accounts[jupiterVaultPDA("vault_config", id)] = state, config
	}
	put(1, 0, 3) // positions 1 and 2
	put(2, 2, 2) // a smart vault, position 1
	index := newSolanaJupiterVaultIndex()
	start := time.Unix(1_800_000_000, 0)
	if usable, err := index.ready(context.Background(), reader, start); !usable || err != nil {
		t.Fatal(usable, err)
	}
	if len(index.vaults) != 2 || len(index.mints) != 3 || index.mints[jupiterPositionPDA("position_mint", 1, 2)] != (jupiterVaultID{1, 2}) {
		t.Fatalf("vaults %d, mints %v", len(index.vaults), index.mints)
	}

	// Vault 1 opens two more positions; a refresh derives only those.
	put(1, 0, 5)
	if err := index.refresh(context.Background(), reader, start.Add(jupiterVaultRefresh)); err != nil {
		t.Fatal(err)
	}
	if len(index.mints) != 5 || index.derived[1] != 5 || index.derived[2] != 2 {
		t.Fatalf("mints %d, derived %v", len(index.mints), index.derived)
	}

	// A wallet holding a smart vault's position gets a coverage note naming the vault.
	reader.tokens[solanaTokenProgram] = []SolanaTokenAccount{{Mint: jupiterPositionPDA("position_mint", 2, 1), Amount: 1}}
	engine := newTestSolanaEngine(t, reader, fakeSolanaPrices{})
	engine.jupiterVaults = index
	response := engine.Scan(context.Background(), testSolanaOwner, SolanaScanOptions{ProtocolIDs: map[string]struct{}{solanaJupiterLendProtocol: {}}})
	noted := false
	for _, err := range response.Errors {
		noted = noted || (err.Scope == "coverage" && strings.Contains(err.Message, "vault #2 is a smart vault"))
	}
	if !noted || hasProtocolError(response) || len(response.Snapshots) != 0 {
		t.Fatalf("errors %+v, snapshots %+v", response.Errors, response.Snapshots)
	}
}

func TestJupiterVaultBranchWalk(t *testing.T) {
	if ratio, _ := jupiterRatioAtTick(0); ratio.Cmp(new(big.Int).Lsh(big.NewInt(1), 48)) != 0 {
		t.Fatalf("ratio at tick 0 = %s", ratio)
	}
	branch := func(id uint32, status uint8, factor uint64, connected uint32) *SolanaAccount {
		data := append(bytes.Clone(jupiterBranchTag), make([]byte, 39)...)
		le := binary.LittleEndian
		le.PutUint32(data[8+2:], id)
		data[8+6] = status
		le.PutUint32(data[8+7:], 0) // minima tick 0
		le.PutUint64(data[8+23:], factor)
		le.PutUint32(data[8+31:], connected)
		return &SolanaAccount{Owner: solanaJupiterVaultsProgram, Data: data}
	}
	// A debt factor: coefficient with its 35th bit set, exponent around 16384.
	factor := func(exponent uint64) uint64 { return (1<<34|12345)<<jupiterDebtFactorExpBits | exponent }
	start := new(big.Int).SetUint64(factor(16384))
	p := &jupiterVaultRead{id: jupiterVaultID{1, 1}, debt: big.NewInt(1_000_000_000), dust: new(big.Int), conn: new(big.Int).Set(start)}
	if err := jupiterStepBranch(p, branch(5, jupiterBranchMerged, factor(16380), 7)); err != nil {
		t.Fatal(err)
	}
	conn := jupiterMulBigNumber(start, new(big.Int).SetUint64(factor(16380)))
	if p.want != jupiterBranchPDA(1, 7) || p.conn.Cmp(conn) != 0 {
		t.Fatalf("after a merged branch: want %s, conn %s", p.want, p.conn)
	}
	// The final branch's debt factor shares the connection's exponent, so the debt is kept at
	// the coefficients' ratio (just under 1).
	final := new(big.Int).SetUint64(factor(new(big.Int).And(conn, jupiterDebtFactorExpMax).Uint64()) - 1<<jupiterDebtFactorExpBits)
	if err := jupiterStepBranch(p, branch(7, 1, final.Uint64(), 0)); err != nil {
		t.Fatal(err)
	}
	debt, _ := jupiterMulDivNormal(big.NewInt(1_000_000_000), final, conn)
	debt.Mul(debt, big.NewInt(9999)).Quo(debt, big.NewInt(10000))
	if p.want != "" || p.net.Cmp(debt) != 0 || p.col.Sign() <= 0 {
		t.Fatalf("final: want %q, net %v (want %v), col %v", p.want, p.net, debt, p.col)
	}

	// A chain merged past the bound leaves the position unread.
	p = &jupiterVaultRead{id: jupiterVaultID{1, 1}, debt: big.NewInt(1_000_000_000), dust: new(big.Int), conn: new(big.Int).Set(start)}
	var err error
	for hop := 0; err == nil && hop <= jupiterVaultMaxHops+1; hop++ {
		err = jupiterStepBranch(p, branch(uint32(hop), jupiterBranchMerged, factor(16384), uint32(hop+1)))
	}
	if err == nil || !strings.Contains(err.Error(), "merges") {
		t.Fatalf("err %v", err)
	}
}

func waitJupiterVaultRefresh(index *solanaJupiterVaultIndex) {
	index.mu.Lock()
	running := index.running
	index.mu.Unlock()
	if running != nil {
		<-running
	}
}

func TestJupiterVaultIndexReportsAFailedOrOldRefresh(t *testing.T) {
	reader := &fakeSolanaReader{accounts: map[string]*SolanaAccount{}, tokens: map[string][]SolanaTokenAccount{}}
	state, config := testJupiterVaultAccounts(1, 0, testWSOLMint, testUSDCMint, 3)
	reader.accounts[jupiterVaultPDA("vault_state", 1)], reader.accounts[jupiterVaultPDA("vault_config", 1)] = state, config
	index := newSolanaJupiterVaultIndex()
	start := time.Unix(1_800_000_000, 0)
	ctx := context.Background()
	if usable, err := index.ready(ctx, reader, start); !usable || err != nil {
		t.Fatal(usable, err)
	}

	// A refresh that fails leaves the index usable, but each scan says positions may be missing
	// until a refresh succeeds.
	reader.failAccounts = jupiterVaultPDA("vault_state", 1)
	later := start.Add(2 * jupiterVaultRefresh)
	index.ready(ctx, reader, later)
	waitJupiterVaultRefresh(index)
	if usable, err := index.ready(ctx, reader, later); !usable || err == nil || !strings.Contains(err.Error(), "refresh failed") {
		t.Fatal(usable, err)
	}
	waitJupiterVaultRefresh(index)
	reader.failAccounts = ""
	index.ready(ctx, reader, later)
	waitJupiterVaultRefresh(index)
	if usable, err := index.ready(ctx, reader, later); !usable || err != nil {
		t.Fatal(usable, err)
	}

	// An index older than the bound is reported too, while its refresh runs.
	if usable, err := index.ready(ctx, reader, later.Add(jupiterVaultMaxAge+time.Second)); !usable || err == nil || !strings.Contains(err.Error(), "not refreshed") {
		t.Fatal(usable, err)
	}
	waitJupiterVaultRefresh(index)
}
