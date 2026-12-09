package portfolio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"runtime"
	"slices"
	"sync"
	"time"
)

// Jupiter Lend borrow vaults (the main market). A position is an NFT whose mint is a PDA of
// (vault id, position id), so the engine keeps an index of every position mint and finds the
// wallet's positions among its amount-1 holdings. The math follows the vaults program and the
// Read SDK's getCurrentPositionState.
const (
	solanaJupiterVaultsProgram    = "jupr81YtYssSyPt8jbnGuiWon5f6x9TcDEFxYe3Bdzi"
	solanaJupiterLiquidityProgram = "jupeiUmn818Jg1ekPURTpr4mFo29p46vygyykFJ3wZC"

	jupiterVaultMinTick  = -16383
	jupiterVaultMaxTick  = 16383
	jupiterVaultInitTick = math.MinInt32
	// jupiterVaultMaxPositions bounds the positions one scan reads; the rest are reported unread.
	// Closed positions whose NFT is still held count too, but cost only the first round.
	jupiterVaultMaxPositions = 200
	// jupiterVaultMaxHops bounds the merged branches walked from a liquidated position.
	jupiterVaultMaxHops = 8
	// jupiterVaultRefresh is how old the vault states may get before a scan re-reads them in the
	// background (new position ids, exchange prices).
	jupiterVaultRefresh = time.Minute
	// jupiterVaultMaxAge is how old the index may be before a scan reports that positions opened
	// since may be missing.
	jupiterVaultMaxAge = 5 * time.Minute
	// jupiterVaultBuildTimeout bounds one index build, which outlives the scan that started it.
	jupiterVaultBuildTimeout = 3 * time.Minute

	// Account layouts: packed, after the 8-byte Anchor discriminator.
	jupiterVaultStateSize    = 8 + 119
	jupiterVaultConfigSize   = 8 + 211
	jupiterPositionSize      = 8 + 63
	jupiterTickSize          = 8 + 32
	jupiterTickIDSize        = 8 + 49
	jupiterBranchSize        = 8 + 39
	jupiterTokenReserveSize  = 8 + 94
	jupiterBranchMerged      = 2
	jupiterBranchClosed      = 3
	jupiterExchangeScale     = 1_000_000_000_000_000_000 // 1e18
	jupiterSecondsPerYear    = 31_536_000
	jupiterDebtFactorExpBits = 15
	jupiterDebtFactorCoBits  = 35
	jupiterDebtFactorDecimal = 16384
)

var (
	jupiterVaultStateTag    = solanaAnchorDiscriminator("VaultState")
	jupiterVaultConfigTag   = solanaAnchorDiscriminator("VaultConfig")
	jupiterPositionTag      = solanaAnchorDiscriminator("Position")
	jupiterTickTag          = solanaAnchorDiscriminator("Tick")
	jupiterTickIDTag        = solanaAnchorDiscriminator("TickIdLiquidation")
	jupiterBranchTag        = solanaAnchorDiscriminator("Branch")
	jupiterTokenReserveTag  = solanaAnchorDiscriminator("TokenReserve")
	jupiterDebtFactorExpMax = big.NewInt(1<<jupiterDebtFactorExpBits - 1)
	jupiterDebtFactorMax    = new(big.Int).SetUint64(1<<(jupiterDebtFactorCoBits+jupiterDebtFactorExpBits) - 1)
)

type jupiterVaultID struct {
	vault    uint16
	position uint32
}

// jupiterVault is a vault's config and state as of the index's last read.
type jupiterVault struct {
	id                                   uint16
	vaultType                            uint8
	supplyMagnifier, borrowMagnifier     int16
	supplyMint, borrowMint               string
	liquiditySupplyEx, liquidityBorrowEx uint64
	vaultSupplyEx, vaultBorrowEx         uint64
	nextPosition                         uint32
	lastUpdate                           uint64
}

// smart reports a T2–T4 vault: a leg is a DEX share, not a token, and is not read.
func (v jupiterVault) smart() bool { return v.vaultType >= 2 }

// solanaJupiterVaultIndex maps every position mint to its vault and position id. Ids never change
// vault or mint, so it only grows: the first build derives every id (about 63 µs each, tens of
// thousands of them), later refreshes only the ids created since.
type solanaJupiterVaultIndex struct {
	mu      sync.Mutex
	vaults  map[uint16]jupiterVault
	mints   map[string]jupiterVaultID
	readAt  time.Time
	built   bool
	running chan struct{}
	err     error
	// derived is, per vault, the next position id not yet in mints. Only the refresh in flight
	// touches it.
	derived map[uint16]uint32
}

func newSolanaJupiterVaultIndex() *solanaJupiterVaultIndex {
	return &solanaJupiterVaultIndex{mints: map[string]jupiterVaultID{}, derived: map[uint16]uint32{}}
}

// ready starts a refresh when the index is stale and none is running. Once built, a scan reads
// the index it has while the refresh runs; before that it waits for the build until ctx ends.
// usable says whether the index can be read at all; with usable, err says it may miss positions
// opened since its last refresh (that refresh failed, or it is older than jupiterVaultMaxAge).
func (x *solanaJupiterVaultIndex) ready(ctx context.Context, reader SolanaReader, now time.Time) (usable bool, err error) {
	x.mu.Lock()
	if x.running == nil && (!x.built || now.Sub(x.readAt) >= jupiterVaultRefresh) {
		done := make(chan struct{})
		x.running = done
		go func() {
			build, cancel := context.WithTimeout(context.WithoutCancel(ctx), jupiterVaultBuildTimeout)
			err := x.refresh(build, reader, now)
			cancel()
			x.mu.Lock()
			x.err, x.running = err, nil
			x.mu.Unlock()
			close(done)
		}()
	}
	built, running, readAt, lastErr := x.built, x.running, x.readAt, x.err
	x.mu.Unlock()
	if built {
		switch {
		case lastErr != nil:
			return true, fmt.Errorf("borrow vault positions opened since %s may be missing: the vault index refresh failed: %w", readAt.UTC().Format(time.RFC3339), lastErr)
		case now.Sub(readAt) > jupiterVaultMaxAge:
			return true, fmt.Errorf("borrow vault positions opened since %s may be missing: the vault index is not refreshed", readAt.UTC().Format(time.RFC3339))
		}
		return true, nil
	}
	select {
	case <-running:
	case <-ctx.Done():
		return false, errors.New("borrow vault positions not read yet: the vault index is still being built")
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.built {
		return false, fmt.Errorf("borrow vault positions not read yet: %w", x.err)
	}
	return true, nil
}

// refresh re-reads every vault (ids from 1 to the first absent one) and indexes the position
// mints created since the last refresh.
func (x *solanaJupiterVaultIndex) refresh(ctx context.Context, reader SolanaReader, now time.Time) error {
	vaults := map[uint16]jupiterVault{}
	const perCall = solanaMaxMultipleAccounts / 2
	for first := 1; first <= math.MaxUint16; first += perCall {
		addresses := make([]string, 0, solanaMaxMultipleAccounts)
		for id := first; id < first+perCall && id <= math.MaxUint16; id++ {
			addresses = append(addresses, jupiterVaultPDA("vault_state", uint16(id)), jupiterVaultPDA("vault_config", uint16(id)))
		}
		accounts, _, err := reader.MultipleAccounts(ctx, addresses)
		if err != nil {
			return err
		}
		absent := false
		for i := 0; i+1 < len(accounts); i += 2 {
			id := uint16(first + i/2)
			if accounts[i] == nil || accounts[i+1] == nil {
				absent = true
				break
			}
			vault, err := jupiterParseVault(id, accounts[i], accounts[i+1])
			if err != nil {
				return fmt.Errorf("vault %d: %w", id, err)
			}
			vaults[id] = vault
		}
		if absent {
			break
		}
	}

	// Derive the new ids, vaults in parallel; a vault finished is kept even if ctx ends first.
	type derived struct {
		vault uint16
		next  uint32
		mints map[string]jupiterVaultID
	}
	results := make(chan derived, len(vaults))
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	var group sync.WaitGroup
	for id, vault := range vaults {
		from := max(x.derived[id], 1)
		if from >= vault.nextPosition {
			continue
		}
		group.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			mints := make(map[string]jupiterVaultID, vault.nextPosition-from)
			for position := from; position < vault.nextPosition; position++ {
				if position%256 == 0 && ctx.Err() != nil {
					return
				}
				mints[jupiterPositionPDA("position_mint", id, position)] = jupiterVaultID{id, position}
			}
			results <- derived{id, vault.nextPosition, mints}
		})
	}
	group.Wait()
	close(results)

	x.mu.Lock()
	defer x.mu.Unlock()
	for result := range results {
		for mint, id := range result.mints {
			x.mints[mint] = id
		}
		x.derived[result.vault] = result.next
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	x.vaults, x.readAt, x.built = vaults, now, true
	return nil
}

// held is the wallet's indexed positions, sorted, with their vaults.
func (x *solanaJupiterVaultIndex) held(holdings map[string]*big.Int) ([]jupiterVaultID, map[uint16]jupiterVault) {
	x.mu.Lock()
	defer x.mu.Unlock()
	var ids []jupiterVaultID
	for mint, amount := range holdings {
		if id, ok := x.mints[mint]; ok && amount.IsInt64() && amount.Int64() == 1 {
			if _, ok := x.vaults[id.vault]; ok {
				ids = append(ids, id)
			}
		}
	}
	slices.SortFunc(ids, func(a, b jupiterVaultID) int {
		if a.vault != b.vault {
			return int(a.vault) - int(b.vault)
		}
		return int(int64(a.position) - int64(b.position))
	})
	return ids, x.vaults
}

func jupiterSeedU16(v uint16) []byte { return binary.LittleEndian.AppendUint16(nil, v) }
func jupiterSeedU32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

func jupiterPDA(program string, seeds ...[]byte) string {
	address, err := solanaFindProgramAddress(seeds, program)
	if err != nil {
		panic(err) // the program ids are constants
	}
	return address
}

func jupiterVaultPDA(seed string, vault uint16) string {
	return jupiterPDA(solanaJupiterVaultsProgram, []byte(seed), jupiterSeedU16(vault))
}

func jupiterPositionPDA(seed string, vault uint16, position uint32) string {
	return jupiterPDA(solanaJupiterVaultsProgram, []byte(seed), jupiterSeedU16(vault), jupiterSeedU32(position))
}

func jupiterTickPDA(vault uint16, tick int32) string {
	return jupiterPDA(solanaJupiterVaultsProgram, []byte("tick"), jupiterSeedU16(vault), jupiterSeedU32(uint32(tick+jupiterVaultMaxTick)))
}

func jupiterTickIDPDA(vault uint16, tick int32, tickID uint32) string {
	return jupiterPDA(solanaJupiterVaultsProgram, []byte("tick_id_liquidation"), jupiterSeedU16(vault),
		jupiterSeedU32(uint32(tick+jupiterVaultMaxTick)), jupiterSeedU32((tickID+2)/3))
}

func jupiterBranchPDA(vault uint16, branch uint32) string {
	return jupiterPDA(solanaJupiterVaultsProgram, []byte("branch"), jupiterSeedU16(vault), jupiterSeedU32(branch))
}

func jupiterReservePDA(mint string) string {
	key, err := solanaDecodeKey(mint)
	if err != nil {
		panic(err) // mints come from decoded vault configs
	}
	return jupiterPDA(solanaJupiterLiquidityProgram, []byte("reserve"), key)
}

// jupiterAccount checks an account's owner, size and discriminator and returns its body.
func jupiterAccount(account *SolanaAccount, owner string, tag []byte, size int) ([]byte, error) {
	if account == nil {
		return nil, errors.New("account not found")
	}
	if account.Owner != owner || len(account.Data) < size || !bytes.Equal(account.Data[:8], tag) {
		return nil, errors.New("unexpected account")
	}
	return account.Data[8:], nil
}

func jupiterParseVault(id uint16, stateAccount, configAccount *SolanaAccount) (jupiterVault, error) {
	state, err := jupiterAccount(stateAccount, solanaJupiterVaultsProgram, jupiterVaultStateTag, jupiterVaultStateSize)
	if err != nil {
		return jupiterVault{}, fmt.Errorf("state: %w", err)
	}
	config, err := jupiterAccount(configAccount, solanaJupiterVaultsProgram, jupiterVaultConfigTag, jupiterVaultConfigSize)
	if err != nil {
		return jupiterVault{}, fmt.Errorf("config: %w", err)
	}
	le := binary.LittleEndian
	if le.Uint16(state) != id || le.Uint16(config) != id {
		return jupiterVault{}, errors.New("vault id mismatch")
	}
	return jupiterVault{
		id:                id,
		vaultType:         config[17], // deployed layout: borrow_fee u8 at 16, vault_type u8 at 17
		supplyMagnifier:   int16(le.Uint16(config[2:])),
		borrowMagnifier:   int16(le.Uint16(config[4:])),
		supplyMint:        solanaEncodeKey(config[146:178]),
		borrowMint:        solanaEncodeKey(config[178:210]),
		liquiditySupplyEx: le.Uint64(state[75:]),
		liquidityBorrowEx: le.Uint64(state[83:]),
		vaultSupplyEx:     le.Uint64(state[91:]),
		vaultBorrowEx:     le.Uint64(state[99:]),
		nextPosition:      le.Uint32(state[107:]),
		lastUpdate:        le.Uint64(state[111:]),
	}, nil
}

// solanaJupiterVaultReader reads one scan's borrow positions.
type solanaJupiterVaultReader struct {
	ctx    context.Context
	reader SolanaReader
	index  *solanaJupiterVaultIndex
	now    time.Time
}

// fetch reads addresses, deduplicated, solanaMaxMultipleAccounts a call, the calls in parallel.
// A failed call fails only its own addresses.
func (r *solanaJupiterVaultReader) fetch(addresses []string) (map[string]*SolanaAccount, map[string]error) {
	slices.Sort(addresses)
	addresses = slices.Compact(addresses)
	chunks := slices.Collect(slices.Chunk(addresses, solanaMaxMultipleAccounts))
	accounts := make([][]*SolanaAccount, len(chunks))
	errs := make([]error, len(chunks))
	var group sync.WaitGroup
	for i, chunk := range chunks {
		group.Go(func() { accounts[i], _, errs[i] = r.reader.MultipleAccounts(r.ctx, chunk) })
	}
	group.Wait()
	read, failed := map[string]*SolanaAccount{}, map[string]error{}
	for i, chunk := range chunks {
		for j, address := range chunk {
			if errs[i] != nil {
				failed[address] = errs[i]
			} else {
				read[address] = accounts[i][j]
			}
		}
	}
	return read, failed
}

// jupiterVaultRead is one position being read: want is the account its next step needs.
type jupiterVaultRead struct {
	id     jupiterVaultID
	vault  jupiterVault
	want   string
	step   func(p *jupiterVaultRead, account *SolanaAccount) error
	err    error
	tick   int32
	tickID uint32
	// supply and dust are the position's raw amounts; debt its raw debt before liquidation.
	supply, dust, debt *big.Int
	// col and net are the final raw collateral and net debt, set once done.
	col, net *big.Int
	conn     *big.Int
	hops     int
}

func (p *jupiterVaultRead) finish(col, debt *big.Int) {
	net := new(big.Int)
	if debt.Cmp(p.dust) > 0 {
		net.Sub(debt, p.dust)
	}
	p.col, p.net, p.want = col, net, ""
}

// read values the wallet's T1 borrow positions. Smart vault positions get a coverage note.
func (r *solanaJupiterVaultReader) read(holdings map[string]*big.Int) solanaPosition {
	var position solanaPosition
	one := false
	for _, amount := range holdings {
		one = one || (amount.IsInt64() && amount.Int64() == 1)
	}
	if !one || r.index == nil {
		return position
	}
	usable, err := r.index.ready(r.ctx, r.reader, r.now)
	if err != nil {
		position.fail(err)
	}
	if !usable {
		return position
	}
	ids, vaults := r.index.held(holdings)
	var reads []*jupiterVaultRead
	smart := map[uint16]bool{}
	for _, id := range ids {
		vault := vaults[id.vault]
		if vault.smart() {
			smart[id.vault] = true
			continue
		}
		reads = append(reads, &jupiterVaultRead{id: id, vault: vault, want: jupiterPositionPDA("position", id.vault, id.position), step: jupiterStepPosition})
	}
	for _, vault := range slices.Sorted(func(yield func(uint16) bool) {
		for id := range smart {
			if !yield(id) {
				return
			}
		}
	}) {
		position.notes = append(position.notes, fmt.Sprintf("vault #%d is a smart vault; its positions are not read", vault))
	}
	if len(reads) > jupiterVaultMaxPositions {
		position.fail(fmt.Errorf("%d borrow vault positions not read: at most %d are read", len(reads)-jupiterVaultMaxPositions, jupiterVaultMaxPositions))
		reads = reads[:jupiterVaultMaxPositions]
	}
	if len(reads) == 0 {
		return position
	}

	// The first round also reads every vault's mints and liquidity reserves.
	shared := map[string]*SolanaAccount{}
	sharedFailed := map[string]error{}
	var extra []string
	for _, p := range reads {
		for _, mint := range []string{p.vault.supplyMint, p.vault.borrowMint} {
			extra = append(extra, mint, jupiterReservePDA(mint))
		}
	}
	for round := 0; ; round++ {
		var addresses []string
		for _, p := range reads {
			if p.want != "" && p.err == nil {
				addresses = append(addresses, p.want)
			}
		}
		if round == 0 {
			addresses = append(addresses, extra...)
		}
		if len(addresses) == 0 {
			break
		}
		if err := r.ctx.Err(); err != nil {
			for _, p := range reads {
				if p.want != "" && p.err == nil {
					p.err = err
				}
			}
			break
		}
		accounts, failed := r.fetch(addresses)
		if round == 0 {
			for _, address := range extra {
				shared[address], sharedFailed[address] = accounts[address], failed[address]
			}
		}
		for _, p := range reads {
			if p.want == "" || p.err != nil {
				continue
			}
			if err := failed[p.want]; err != nil {
				p.err = err
				continue
			}
			p.err = p.step(p, accounts[p.want])
		}
	}

	unread := 0
	var why error
	for _, p := range reads {
		group, err := jupiterVaultGroup(p, shared, sharedFailed, r.now)
		if err != nil {
			unread++
			why = errors.Join(why, fmt.Errorf("vault #%d position %d: %w", p.id.vault, p.id.position, err))
			continue
		}
		if group != nil {
			position.groups = append(position.groups, *group)
		}
	}
	if unread > 0 {
		position.fail(fmt.Errorf("%d borrow vault positions not read: %w", unread, why))
	}
	return position
}

func jupiterStepPosition(p *jupiterVaultRead, account *SolanaAccount) error {
	data, err := jupiterAccount(account, solanaJupiterVaultsProgram, jupiterPositionTag, jupiterPositionSize)
	if err != nil {
		return fmt.Errorf("position: %w", err)
	}
	le := binary.LittleEndian
	if le.Uint16(data) != p.id.vault || le.Uint32(data[2:]) != p.id.position {
		return errors.New("position: id mismatch")
	}
	p.supply = new(big.Int).SetUint64(le.Uint64(data[47:]))
	p.dust = new(big.Int).SetUint64(le.Uint64(data[55:]))
	p.tick, p.tickID = int32(le.Uint32(data[39:])), le.Uint32(data[43:])
	if data[38] == 1 { // supply-only
		p.dust = new(big.Int)
		p.finish(p.supply, new(big.Int))
		return nil
	}
	if p.tick == jupiterVaultInitTick {
		p.tick = jupiterVaultMinTick
	}
	if p.tick <= jupiterVaultMinTick {
		p.finish(p.supply, new(big.Int))
		return nil
	}
	ratio, err := jupiterRatioAtTick(p.tick)
	if err != nil {
		return err
	}
	p.debt = ratio.Mul(ratio, new(big.Int).Add(p.supply, big.NewInt(1)))
	p.debt.Rsh(p.debt, 48).Add(p.debt, big.NewInt(1))
	p.want, p.step = jupiterTickPDA(p.id.vault, p.tick), jupiterStepTick
	return nil
}

func jupiterStepTick(p *jupiterVaultRead, account *SolanaAccount) error {
	data, err := jupiterAccount(account, solanaJupiterVaultsProgram, jupiterTickTag, jupiterTickSize)
	if err != nil {
		return fmt.Errorf("tick: %w", err)
	}
	le := binary.LittleEndian
	if int32(le.Uint32(data[2:])) != p.tick {
		return errors.New("tick: mismatch")
	}
	liquidated, totalIDs := data[6] == 1, le.Uint32(data[7:])
	switch {
	case !liquidated && totalIDs <= p.tickID:
		p.finish(p.supply, p.debt)
		return nil
	case totalIDs == p.tickID:
		return p.liquidated(data[19] == 1, le.Uint32(data[20:]), le.Uint64(data[24:]))
	}
	p.want, p.step = jupiterTickIDPDA(p.id.vault, p.tick, p.tickID), jupiterStepTickID
	return nil
}

func jupiterStepTickID(p *jupiterVaultRead, account *SolanaAccount) error {
	if account == nil { // as the SDK: no record reads as not fully liquidated on branch 0
		return p.liquidated(false, 0, 0)
	}
	data, err := jupiterAccount(account, solanaJupiterVaultsProgram, jupiterTickIDTag, jupiterTickIDSize)
	if err != nil {
		return fmt.Errorf("tick id liquidation: %w", err)
	}
	set := data[10+13*((p.tickID+2)%3):]
	le := binary.LittleEndian
	return p.liquidated(set[0] == 1, le.Uint32(set[1:]), le.Uint64(set[5:]))
}

func (p *jupiterVaultRead) liquidated(fully bool, branch uint32, factor uint64) error {
	if fully {
		p.finish(new(big.Int), new(big.Int))
		return nil
	}
	p.conn = new(big.Int).SetUint64(factor)
	p.want, p.step = jupiterBranchPDA(p.id.vault, branch), jupiterStepBranch
	return nil
}

// jupiterStepBranch walks merged branches to the one the position's debt now sits in, as the
// SDK's processLiquidatedPosition.
func jupiterStepBranch(p *jupiterVaultRead, account *SolanaAccount) error {
	data, err := jupiterAccount(account, solanaJupiterVaultsProgram, jupiterBranchTag, jupiterBranchSize)
	if err != nil {
		return fmt.Errorf("branch: %w", err)
	}
	le := binary.LittleEndian
	status, factor := data[6], new(big.Int).SetUint64(le.Uint64(data[23:]))
	if status == jupiterBranchMerged {
		p.conn = jupiterMulBigNumber(p.conn, factor)
		if p.conn.Cmp(jupiterDebtFactorMax) != 0 {
			if p.hops++; p.hops > jupiterVaultMaxHops {
				return fmt.Errorf("branch chain longer than %d merges", jupiterVaultMaxHops)
			}
			p.want = jupiterBranchPDA(p.id.vault, le.Uint32(data[31:]))
			return nil
		}
	}
	if status == jupiterBranchClosed || p.conn.Cmp(jupiterDebtFactorMax) == 0 {
		p.finish(new(big.Int), new(big.Int))
		return nil
	}
	debt, err := jupiterMulDivNormal(p.debt, factor, p.conn)
	if err != nil {
		return err
	}
	if debt.Cmp(new(big.Int).Quo(p.debt, big.NewInt(100))) <= 0 {
		p.finish(new(big.Int), new(big.Int))
		return nil
	}
	debt.Mul(debt, big.NewInt(9999)).Quo(debt, big.NewInt(10000))
	minima, partials := int32(le.Uint32(data[7:])), le.Uint32(data[11:])
	ratio, err := jupiterRatioAtTick(minima)
	if err != nil {
		return err
	}
	oneLess := new(big.Int).Mul(ratio, big.NewInt(10000))
	oneLess.Quo(oneLess, big.NewInt(10015))
	length := new(big.Int).Sub(ratio, oneLess)
	length.Mul(length, new(big.Int).SetUint64(uint64(partials))).Quo(length, big.NewInt(1<<30-1))
	final := oneLess.Add(oneLess, length)
	col := new(big.Int).Lsh(debt, 48)
	p.finish(col.Quo(col, final), debt)
	return nil
}

// jupiterVaultGroup values a read position; nil when it holds nothing.
func jupiterVaultGroup(p *jupiterVaultRead, shared map[string]*SolanaAccount, failed map[string]error, now time.Time) (*SolanaGroup, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.col == nil {
		return nil, errors.New("not read")
	}
	if p.col.Sign() == 0 && p.net.Sign() == 0 {
		return nil, nil
	}
	tokens := make([]SolanaToken, 2)
	liquidity := make([][2]uint64, 2)
	for i, mint := range []string{p.vault.supplyMint, p.vault.borrowMint} {
		reserve := jupiterReservePDA(mint)
		if err := errors.Join(failed[mint], failed[reserve]); err != nil {
			return nil, err
		}
		_, decimals, err := solanaParseMint(shared[mint])
		if err != nil {
			return nil, fmt.Errorf("mint %s: %w", mint, err)
		}
		tokens[i] = SolanaToken{Mint: mint, Symbol: solanaJupiterSymbols[mint], Decimals: decimals}
		data, err := jupiterAccount(shared[reserve], solanaJupiterLiquidityProgram, jupiterTokenReserveTag, jupiterTokenReserveSize)
		if err != nil || solanaEncodeKey(data[:32]) != mint {
			return nil, fmt.Errorf("liquidity reserve of %s: %w", mint, errors.Join(err, errors.New("unexpected reserve")))
		}
		liquidity[i] = [2]uint64{binary.LittleEndian.Uint64(data[78:]), binary.LittleEndian.Uint64(data[86:])}
	}
	supplyEx, borrowEx, err := jupiterVaultExchangePrices(p.vault, liquidity[0][0], liquidity[1][1], now)
	if err != nil {
		return nil, err
	}
	// The vault keeps amounts at 9 decimals whatever the token's (scale_amounts in the program).
	native := func(raw, price *big.Int, decimals uint8) *big.Int {
		out := new(big.Int).Mul(raw, price)
		out.Quo(out, big.NewInt(solanaJupiterExchangePrecision))
		if decimals < 9 {
			out.Quo(out, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(9-decimals)), nil))
		}
		return out
	}
	col := native(p.col, supplyEx, tokens[0].Decimals)
	debt := native(p.net, borrowEx, tokens[1].Decimals)
	label := fmt.Sprintf("vault #%d", p.id.vault)
	if tokens[0].Symbol != "" && tokens[1].Symbol != "" {
		label = tokens[0].Symbol + "/" + tokens[1].Symbol + " " + label
	}
	group := &SolanaGroup{
		ID:    fmt.Sprintf("jupiter-lend:vault:%d:%d", p.id.vault, p.id.position),
		Label: label,
		Components: []SolanaComponent{
			{Kind: "asset", Token: tokens[0], AmountRaw: col.String()},
		},
		Metadata: map[string]any{"vaultId": p.id.vault, "positionId": p.id.position, "positionMint": jupiterPositionPDA("position_mint", p.id.vault, p.id.position)},
	}
	if debt.Sign() > 0 {
		group.Components = append(group.Components, SolanaComponent{Kind: "debt", Token: tokens[1], AmountRaw: debt.String()})
	}
	return group, nil
}

// jupiterVaultExchangePrices moves the vault's stored exchange prices forward to the liquidity
// layer's, as the SDK's updateExchangePrices. ponytail: the liquidity prices are taken as stored
// (the token's last interaction), not accrued to the second, as Earn does; minutes of interest on
// an active token. Accrue from the reserve's borrow rate if an idle one ever matters.
func jupiterVaultExchangePrices(v jupiterVault, liquiditySupply, liquidityBorrow uint64, now time.Time) (supply, borrow *big.Int, err error) {
	if v.liquiditySupplyEx == 0 || v.liquidityBorrowEx == 0 || liquiditySupply < v.liquiditySupplyEx || liquidityBorrow < v.liquidityBorrowEx {
		return nil, nil, errors.New("unexpected liquidity exchange price")
	}
	scale := new(big.Int).SetUint64(jupiterExchangeScale)
	elapsed := max(now.Unix()-int64(v.lastUpdate), 0)
	move := func(vaultEx, stored, current uint64, magnifier int16, ceil bool) *big.Int {
		increase := new(big.Int).Mul(new(big.Int).SetUint64(current), scale)
		increase.Quo(increase, new(big.Int).SetUint64(stored))
		price := increase.Mul(increase, new(big.Int).SetUint64(vaultEx))
		if ceil {
			price.Add(price, new(big.Int).Sub(scale, big.NewInt(1)))
		}
		price.Quo(price, scale)
		if magnifier != 0 {
			change := new(big.Int).SetUint64(vaultEx)
			change.Mul(change, big.NewInt(elapsed)).Mul(change, big.NewInt(int64(math.Abs(float64(magnifier)))))
			change.Quo(change, big.NewInt(10000)).Quo(change, big.NewInt(jupiterSecondsPerYear))
			if magnifier > 0 {
				price.Add(price, change)
			} else {
				price.Sub(price, change)
			}
		}
		return price
	}
	return move(v.vaultSupplyEx, v.liquiditySupplyEx, liquiditySupply, v.supplyMagnifier, false),
		move(v.vaultBorrowEx, v.liquidityBorrowEx, liquidityBorrow, v.borrowMagnifier, true), nil
}

// solanaJupiterSymbols names the underlying tokens of the listed jlTokens, for group labels.
var solanaJupiterSymbols = func() map[string]string {
	out := map[string]string{}
	for _, token := range solanaJupiterLendTokens {
		out[token.Mint] = token.Underlying
	}
	return out
}()

var jupiterTickFactors = func() []*big.Int {
	var out []*big.Int
	for _, s := range []string{"18446744073709551616", "18419115400608638658", "18391528108445969703", "18336477419114433396",
		"18226869890870665593", "18009616477100071088", "17582847377087825313", "16759408633341240198",
		"15226414841393184936", "12568272644527235157", "8563108841104354677", "3975055583337633975",
		"856577552520149366", "39775317560084773", "85764505686420", "398745188"} {
		n, _ := new(big.Int).SetString(s, 10)
		out = append(out, n)
	}
	return out
}()

// jupiterRatioAtTick is the debt/collateral ratio of tick, scaled by 2^48, as the vaults
// program's TickMath.
func jupiterRatioAtTick(tick int32) (*big.Int, error) {
	if tick < jupiterVaultMinTick || tick > jupiterVaultMaxTick {
		return nil, fmt.Errorf("tick %d out of range", tick)
	}
	abs := tick
	if abs < 0 {
		abs = -abs
	}
	factor := new(big.Int).Set(jupiterTickFactors[0])
	if abs&1 != 0 {
		factor.Set(jupiterTickFactors[1])
	}
	for bit := 1; bit < 15; bit++ {
		if abs&(1<<bit) != 0 {
			factor.Mul(factor, jupiterTickFactors[bit+1]).Rsh(factor, 64)
		}
	}
	precision := int64(0)
	if tick > 0 {
		max128 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
		factor.Quo(max128, factor)
		if new(big.Int).Mod(factor, big.NewInt(65536)).Sign() != 0 {
			precision = 1
		}
	}
	return factor.Rsh(factor, 16).Add(factor, big.NewInt(precision)), nil
}

func jupiterBigNumberParts(n *big.Int) (coefficient, exponent *big.Int) {
	return new(big.Int).Rsh(n, jupiterDebtFactorExpBits), new(big.Int).And(n, jupiterDebtFactorExpMax)
}

// jupiterMulBigNumber multiplies two debt factors (35-bit coefficient, 15-bit exponent).
func jupiterMulBigNumber(a, b *big.Int) *big.Int {
	ca, ea := jupiterBigNumberParts(a)
	cb, eb := jupiterBigNumberParts(b)
	coefficient := ca.Mul(ca, cb)
	shift := uint(jupiterDebtFactorCoBits - 1)
	if coefficient.Cmp(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 69), big.NewInt(1))) > 0 {
		shift = jupiterDebtFactorCoBits
	}
	coefficient.Rsh(coefficient, shift)
	exponent := ea.Add(ea, eb).Add(ea, big.NewInt(int64(shift))).Sub(ea, big.NewInt(jupiterDebtFactorDecimal))
	if exponent.Sign() < 0 {
		return new(big.Int) // underflow: the SDK throws; no debt factor reaches it
	}
	if exponent.Cmp(jupiterDebtFactorExpMax) > 0 {
		return new(big.Int).Set(jupiterDebtFactorMax)
	}
	return coefficient.Lsh(coefficient, jupiterDebtFactorExpBits).Or(coefficient, exponent)
}

// jupiterMulDivNormal is normal × a / b for debt factors a ≤ b.
func jupiterMulDivNormal(normal, a, b *big.Int) (*big.Int, error) {
	if a.Sign() == 0 || b.Sign() == 0 {
		return new(big.Int), nil
	}
	ca, ea := jupiterBigNumberParts(a)
	cb, eb := jupiterBigNumberParts(b)
	if eb.Cmp(ea) < 0 {
		return nil, errors.New("debt factor exponent out of order")
	}
	net := eb.Sub(eb, ea)
	if net.Cmp(big.NewInt(129)) >= 0 {
		return new(big.Int), nil
	}
	numerator := new(big.Int).Mul(normal, ca)
	return numerator.Quo(numerator, cb.Lsh(cb, uint(net.Int64()))), nil
}
