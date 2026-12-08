package portfolio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
)

const (
	solanaRaydiumProtocol  = "raydium-amm"
	solanaPumpSwapProtocol = "pumpswap"

	solanaRaydiumAMMProgram  = "675kPX9MHTjS2zt1qfr1NYHuzeLXfQM9H24wFSUt1Mp8"
	solanaRaydiumCPMMProgram = "CPMMoo8L3F4NbTegBCKVNunggL7H1ZpdTHKxQB5qKP1C"
	solanaPumpSwapProgram    = "pAMMBay6oceH9fJKBRHGP5D4bD4sWpmSwMn52FMfXEA"
	// The programs' global LP mint authorities: AMM v4's ["amm authority"] and CPMM's
	// ["vault_and_lp_mint_auth_seed"]. A PumpSwap LP mint's authority is its pool.
	solanaRaydiumAMMAuthority  = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1"
	solanaRaydiumCPMMAuthority = "GpMZbSM2GgvTKHJirzeGfMFoaZ8UR2X7F4v8vHTvxFbL"

	// solanaLPMaxMints bounds the held mints whose mint accounts are read to find LP tokens. A
	// wallet holding more reports Raydium and PumpSwap as not read.
	solanaLPMaxMints = 500

	// AMM v4 AmmInfo (752 bytes, no discriminator).
	solanaAMMSize         = 752
	solanaAMMCoinDecimals = 32
	solanaAMMPCDecimals   = 40
	solanaAMMNeedTakeCoin = 192
	solanaAMMNeedTakePC   = 200
	solanaAMMCoinVault    = 336
	solanaAMMPCVault      = 368
	solanaAMMCoinMint     = 400
	solanaAMMPCMint       = 432
	solanaAMMLPMint       = 464
	solanaAMMLPAmount     = 720
	solanaAMMStatus       = 0
	solanaAMMSysDecimals  = 120
	solanaAMMPnLNumerator = 160
	solanaAMMPnLDenom     = 168
	solanaAMMTargetOrders = 592
	// AmmStatus WithdrawOnly: a withdrawal settles no PnL.
	solanaAMMWithdrawOnly = 3
	// TargetOrders (no discriminator): owner, 50 buy orders of 16 bytes, padding, then eight
	// u128 targets and plans before calc_pnl_x and calc_pnl_y.
	solanaTargetOrdersMinSize = 1056
	solanaTargetCalcPnLX      = 1024
	solanaTargetCalcPnLY      = 1040
	solanaCPMMSize            = 637
	solanaCPMMVault0          = 72
	solanaCPMMVault1          = 104
	solanaCPMMLPMint          = 136
	solanaCPMMMint0           = 168
	solanaCPMMMint1           = 200
	solanaCPMMMint0Dec        = 331
	solanaCPMMMint1Dec        = 332
	solanaCPMMLPSupply        = 333
	solanaCPMMProtocolFee0    = 341
	solanaCPMMProtocolFee1    = 349
	solanaCPMMFundFee0        = 357
	solanaCPMMFundFee1        = 365
	solanaCPMMCreatorFee0     = 397
	solanaCPMMCreatorFee1     = 405

	// PumpSwap Pool (Anchor; older pools are shorter, their missing trailing fields zero).
	solanaPumpBaseMint     = 43
	solanaPumpQuoteMint    = 75
	solanaPumpLPMint       = 107
	solanaPumpBaseVault    = 139
	solanaPumpQuoteVault   = 171
	solanaPumpLPSupply     = 203
	solanaPumpProtocolFees = 271
	solanaPumpCreatorFees  = 279
	solanaPumpMinSize      = 211
)

var (
	solanaCPMMTag     = solanaAnchorDiscriminator("PoolState")
	solanaPumpPoolTag = solanaAnchorDiscriminator("Pool")
)

// solanaRaydiumLookup asks the resolver for Raydium pools once per scan and remembers the answer.
type solanaRaydiumLookup struct {
	ctx      context.Context
	resolver SolanaPoolResolver
	asked    bool
	pools    map[string]string
	err      error
}

func (l *solanaRaydiumLookup) resolve(mints []string) (map[string]string, error) {
	if l.asked {
		return l.pools, l.err
	}
	l.asked = true
	if len(mints) == 0 {
		return nil, nil
	}
	if l.resolver == nil {
		l.err = errors.New("Raydium pool lookup is not configured")
		return nil, l.err
	}
	l.pools, l.err = l.resolver.RaydiumPools(l.ctx, mints)
	return l.pools, l.err
}

// checked tells the resolver which of its pairs the chain confirmed and which it refused.
func (l *solanaRaydiumLookup) checked(confirmed, rejected map[string]string) {
	if l.resolver != nil && len(confirmed)+len(rejected) > 0 {
		l.resolver.RaydiumPoolsChecked(confirmed, rejected)
	}
}

// solanaLPMints lists the held mints whose mint account may say they are LP tokens: every held
// mint but the receipts other protocols already claim and single units (NFT candidates).
func solanaLPMints(holdings map[string]*big.Int) ([]string, error) {
	var out []string
	for mint, amount := range holdings {
		if _, ok := solanaLSTs[mint]; ok {
			continue
		}
		if _, ok := solanaJupiterLendTokens[mint]; ok || mint == solanaJLPMint || (amount.IsInt64() && amount.Int64() == 1) {
			continue
		}
		out = append(out, mint)
	}
	if len(out) > solanaLPMaxMints {
		return nil, fmt.Errorf("the account holds %d tokens, more than the %d checked for LP tokens", len(out), solanaLPMaxMints)
	}
	slices.Sort(out)
	return out, nil
}

// solanaMintAuthority is a mint's authority, empty when it has none or the account is no mint.
func solanaMintAuthority(account *SolanaAccount) (authority, program string) {
	if account == nil || (account.Owner != solanaTokenProgram && account.Owner != solanaToken2022Program) || len(account.Data) < solanaMintSize {
		return "", ""
	}
	if binary.LittleEndian.Uint32(account.Data) != 1 {
		return "", account.Owner
	}
	return solanaEncodeKey(account.Data[4:36]), account.Owner
}

// solanaTokenBalance is a token account's raw amount.
func solanaTokenBalance(account *SolanaAccount) (*big.Int, error) {
	if account == nil || (account.Owner != solanaTokenProgram && account.Owner != solanaToken2022Program) || len(account.Data) < solanaTokenAccountSize {
		return nil, errors.New("not a token account")
	}
	return new(big.Int).SetUint64(binary.LittleEndian.Uint64(account.Data[64:72])), nil
}

func solanaU64(data []byte, at int) *big.Int {
	if len(data) < at+8 {
		return new(big.Int)
	}
	return new(big.Int).SetUint64(binary.LittleEndian.Uint64(data[at:]))
}

func solanaKey(data []byte, at int) string { return solanaEncodeKey(data[at : at+32]) }

// solanaLPPool is what a pool account says an LP token redeems from: each side's vault, the
// amount owed out of it (fees, PnL), its mint and decimals (zero when read from the mint).
type solanaLPPool struct {
	vaults   [2]string
	owed     [2]*big.Int
	mints    [2]string
	decimals [2]int // -1 when the pool does not say
	supply   *big.Int
	// amm is an AMM v4 pool's state for the PnL a withdrawal settles first; nil for others.
	amm *solanaAMMPnL
}

// solanaAMMPnL is what Raydium AMM v4's calc_take_pnl reads besides the vaults.
type solanaAMMPnL struct {
	data         []byte // the AmmInfo account
	targetOrders string
}

func solanaParseRaydiumPool(account *SolanaAccount, lpMint, authority string) (*solanaLPPool, error) {
	if account == nil {
		return nil, errors.New("pool not found")
	}
	data := account.Data
	switch authority {
	case solanaRaydiumAMMAuthority:
		if account.Owner != solanaRaydiumAMMProgram || len(data) != solanaAMMSize || solanaKey(data, solanaAMMLPMint) != lpMint {
			return nil, errors.New("not the AMM v4 pool of this LP mint")
		}
		return &solanaLPPool{
			vaults:   [2]string{solanaKey(data, solanaAMMCoinVault), solanaKey(data, solanaAMMPCVault)},
			owed:     [2]*big.Int{solanaU64(data, solanaAMMNeedTakeCoin), solanaU64(data, solanaAMMNeedTakePC)},
			mints:    [2]string{solanaKey(data, solanaAMMCoinMint), solanaKey(data, solanaAMMPCMint)},
			decimals: [2]int{int(data[solanaAMMCoinDecimals]), int(data[solanaAMMPCDecimals])},
			supply:   solanaU64(data, solanaAMMLPAmount),
			amm:      &solanaAMMPnL{data: data, targetOrders: solanaKey(data, solanaAMMTargetOrders)},
		}, nil
	case solanaRaydiumCPMMAuthority:
		if account.Owner != solanaRaydiumCPMMProgram || len(data) < solanaCPMMSize || !bytes.Equal(data[:8], solanaCPMMTag) || solanaKey(data, solanaCPMMLPMint) != lpMint {
			return nil, errors.New("not the CPMM pool of this LP mint")
		}
		owed := func(fees ...int) *big.Int {
			total := new(big.Int)
			for _, at := range fees {
				total.Add(total, solanaU64(data, at))
			}
			return total
		}
		return &solanaLPPool{
			vaults:   [2]string{solanaKey(data, solanaCPMMVault0), solanaKey(data, solanaCPMMVault1)},
			owed:     [2]*big.Int{owed(solanaCPMMProtocolFee0, solanaCPMMFundFee0, solanaCPMMCreatorFee0), owed(solanaCPMMProtocolFee1, solanaCPMMFundFee1, solanaCPMMCreatorFee1)},
			mints:    [2]string{solanaKey(data, solanaCPMMMint0), solanaKey(data, solanaCPMMMint1)},
			decimals: [2]int{int(data[solanaCPMMMint0Dec]), int(data[solanaCPMMMint1Dec])},
			supply:   solanaU64(data, solanaCPMMLPSupply),
		}, nil
	}
	return nil, errors.New("not a Raydium LP mint")
}

func solanaParsePumpPool(account *SolanaAccount, lpMint string) (*solanaLPPool, error) {
	if account == nil {
		return nil, errors.New("pool not found")
	}
	data := account.Data
	if account.Owner != solanaPumpSwapProgram || len(data) < solanaPumpMinSize || !bytes.Equal(data[:8], solanaPumpPoolTag) || solanaKey(data, solanaPumpLPMint) != lpMint {
		return nil, errors.New("not the PumpSwap pool of this LP mint")
	}
	owed := new(big.Int).Add(solanaU64(data, solanaPumpProtocolFees), solanaU64(data, solanaPumpCreatorFees))
	return &solanaLPPool{
		vaults:   [2]string{solanaKey(data, solanaPumpBaseVault), solanaKey(data, solanaPumpQuoteVault)},
		owed:     [2]*big.Int{new(big.Int), owed},
		mints:    [2]string{solanaKey(data, solanaPumpBaseMint), solanaKey(data, solanaPumpQuoteMint)},
		decimals: [2]int{-1, -1},
		supply:   solanaU64(data, solanaPumpLPSupply),
	}, nil
}

// solanaLPHeld is one LP token the wallet holds and the pool it was matched to.
type solanaLPHeld struct {
	mint, pool, authority string
}

// solanaLPProtocol reads LP tokens of one family: share = held / the pool's own LP supply, out of
// each vault net of what the pool owes out of it, as a withdrawal pays.
func solanaLPProtocol(info SolanaProtocolInfo) solanaProtocol {
	pump := info.ID == solanaPumpSwapProtocol
	type walked struct {
		held []solanaLPHeld
		want []string
		err  error
	}
	walk := func(in solanaInput) walked {
		mints, err := solanaLPMints(in.holdings)
		if err != nil {
			return walked{err: err}
		}
		var out walked
		var raydium []string
		authorities := map[string]string{}
		for _, mint := range mints {
			account, read := in.accounts[mint]
			if !read {
				out.want = append(out.want, mint)
				continue
			}
			authority, program := solanaMintAuthority(account)
			switch {
			case pump && program == solanaToken2022Program && authority != "":
				// A PumpSwap LP mint's authority is its pool; any other mint's is not, and its
				// account is read only to be rejected.
				out.held = append(out.held, solanaLPHeld{mint: mint, pool: authority, authority: authority})
			case !pump && (authority == solanaRaydiumAMMAuthority || authority == solanaRaydiumCPMMAuthority):
				raydium = append(raydium, mint)
				authorities[mint] = authority
			}
		}
		if len(out.want) > 0 {
			return out
		}
		if !pump && len(raydium) > 0 {
			// A partial answer is used as is: a mint left unresolved is reported, the others read.
			pools, err := in.raydium.resolve(raydium)
			for _, mint := range raydium {
				pool, ok := pools[mint]
				if !ok {
					if err != nil {
						out.err = errors.Join(out.err, fmt.Errorf("LP mint %s: Raydium pool lookup: %w", mint, err))
					} else {
						out.err = errors.Join(out.err, fmt.Errorf("no Raydium pool found for LP mint %s", mint))
					}
					continue
				}
				out.held = append(out.held, solanaLPHeld{mint: mint, pool: pool, authority: authorities[mint]})
			}
		}
		for _, held := range out.held {
			out.want = append(out.want, held.pool)
			if pool, err := solanaLPParse(pump, in, held); err == nil {
				out.want = append(out.want, pool.vaults[0], pool.vaults[1])
				if pool.amm != nil {
					out.want = append(out.want, pool.amm.targetOrders)
				}
				for i, mint := range pool.mints {
					if pool.decimals[i] < 0 {
						out.want = append(out.want, mint)
					}
				}
			}
		}
		return out
	}
	return solanaProtocol{
		info:     info,
		accounts: func(in solanaInput) []string { return walk(in).want },
		decode: func(in solanaInput) solanaPosition {
			read := walk(in)
			position := solanaPosition{err: read.err}
			// What the chain made of each resolved Raydium pair goes back to the resolver, so it
			// keeps only pairs the chain confirmed.
			confirmed, rejected := map[string]string{}, map[string]string{}
			defer func() { in.raydium.checked(confirmed, rejected) }()
			for _, held := range read.held {
				pool, err := solanaLPParse(pump, in, held)
				if err != nil {
					// A Token-2022 mint whose authority is not a PumpSwap pool is simply not an LP.
					if pump {
						continue
					}
					if _, wasRead := in.accounts[held.pool]; wasRead {
						rejected[held.mint] = held.pool
					}
					position.fail(fmt.Errorf("LP mint %s: %w", held.mint, err))
					continue
				}
				if !pump {
					confirmed[held.mint] = held.pool
				}
				group, err := solanaLPGroup(info, in, held, pool)
				if err != nil {
					position.fail(fmt.Errorf("LP mint %s: %w", held.mint, err))
					continue
				}
				position.groups = append(position.groups, group)
			}
			slices.SortFunc(position.groups, func(a, b SolanaGroup) int { return strings.Compare(a.ID, b.ID) })
			return position
		},
	}
}

func solanaLPParse(pump bool, in solanaInput, held solanaLPHeld) (*solanaLPPool, error) {
	account, read := in.accounts[held.pool]
	if !read {
		return nil, errors.New("pool not read")
	}
	if pump {
		return solanaParsePumpPool(account, held.mint)
	}
	return solanaParseRaydiumPool(account, held.mint, held.authority)
}

func solanaLPGroup(info SolanaProtocolInfo, in solanaInput, held solanaLPHeld, pool *solanaLPPool) (SolanaGroup, error) {
	if pool.supply.Sign() == 0 {
		return SolanaGroup{}, errors.New("pool has no LP supply")
	}
	amount := in.holdings[held.mint]
	group := SolanaGroup{
		ID:       info.ID + ":" + held.pool,
		Metadata: map[string]any{"pool": held.pool, "lpMint": held.mint, "lpAmountRaw": amount.String()},
		Receipts: []SolanaReceipt{{Mint: held.mint, AmountRaw: amount.String()}},
	}
	reserves := make([]*big.Int, 2)
	for i := range 2 {
		balance, err := solanaTokenBalance(in.accounts[pool.vaults[i]])
		if err != nil {
			return SolanaGroup{}, fmt.Errorf("vault %s: %w", pool.vaults[i], err)
		}
		reserves[i] = new(big.Int).Sub(balance, pool.owed[i])
		if reserves[i].Sign() < 0 {
			reserves[i].SetInt64(0)
		}
	}
	if pool.amm != nil {
		if err := solanaAMMTakePnL(pool.amm, in.accounts[pool.amm.targetOrders], reserves); err != nil {
			return SolanaGroup{}, err
		}
	}
	for i := range 2 {
		reserve := new(big.Int).Set(reserves[i])
		out := reserve.Mul(reserve, amount)
		out.Quo(out, pool.supply)
		decimals := pool.decimals[i]
		if decimals < 0 {
			_, mintDecimals, err := solanaParseMint(in.accounts[pool.mints[i]])
			if err != nil {
				return SolanaGroup{}, fmt.Errorf("mint %s: %w", pool.mints[i], err)
			}
			decimals = int(mintDecimals)
		}
		group.Components = append(group.Components, SolanaComponent{
			Kind: "asset", Token: SolanaToken{Mint: pool.mints[i], Decimals: uint8(decimals)}, AmountRaw: out.String(),
		})
	}
	return group, nil
}

// solanaAMMTakePnL settles the PnL Raydium AMM v4 takes out of the reserves before a withdrawal,
// as its calc_take_pnl does: unless the pool is WithdrawOnly, the growth of the constant product
// since target_orders' calc_pnl_x/y is split off in the pool's PnL fraction. reserves is coin,
// pc, already net of the stored need_take_pnl, and is reduced in place.
//
// When the reserves fall below the last PnL point the program refuses the withdrawal; the value
// held is then left as the reserves say rather than reported as nothing.
func solanaAMMTakePnL(amm *solanaAMMPnL, target *SolanaAccount, reserves []*big.Int) error {
	data := amm.data
	if binary.LittleEndian.Uint64(data[solanaAMMStatus:]) == solanaAMMWithdrawOnly {
		return nil
	}
	if target == nil || target.Owner != solanaRaydiumAMMProgram || len(target.Data) < solanaTargetOrdersMinSize {
		return fmt.Errorf("target orders %s not read", amm.targetOrders)
	}
	sys := solanaU64(data, solanaAMMSysDecimals)
	numerator, denominator := solanaU64(data, solanaAMMPnLNumerator), solanaU64(data, solanaAMMPnLDenom)
	if sys.Sign() == 0 || denominator.Sign() == 0 {
		return errors.New("pool has no decimal or PnL scale")
	}
	pow := func(decimals byte) *big.Int {
		return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	}
	coinScale, pcScale := pow(data[solanaAMMCoinDecimals]), pow(data[solanaAMMPCDecimals])
	coin, pc := reserves[0], reserves[1]
	calcX := solanaLittleInt(target.Data[solanaTargetCalcPnLX : solanaTargetCalcPnLX+16])
	calcY := solanaLittleInt(target.Data[solanaTargetCalcPnLY : solanaTargetCalcPnLY+16])

	// x is pc and y is coin, both in the pool's system decimals.
	x1 := new(big.Int).Quo(new(big.Int).Mul(pc, sys), pcScale)
	y1 := new(big.Int).Quo(new(big.Int).Mul(coin, sys), coinScale)
	calcPC := new(big.Int).Quo(new(big.Int).Mul(calcX, pcScale), sys)
	calcCoin := new(big.Int).Quo(new(big.Int).Mul(calcY, coinScale), sys)
	if x1.Sign() == 0 || y1.Sign() == 0 || new(big.Int).Mul(pc, coin).Cmp(new(big.Int).Mul(calcPC, calcCoin)) < 0 {
		return nil
	}
	x2 := new(big.Int).Mul(calcX, calcY)
	x2.Mul(x2, x1).Quo(x2, y1)
	x2.Sqrt(x2)
	y2 := new(big.Int).Mul(x2, y1)
	y2.Quo(y2, x1)
	diffX, diffY := new(big.Int).Sub(x1, x2), new(big.Int).Sub(y1, y2)
	if diffX.Sign() < 0 || diffY.Sign() < 0 {
		return nil
	}
	share := func(diff, scale *big.Int) *big.Int {
		amount := new(big.Int).Quo(new(big.Int).Mul(diff, scale), sys)
		return amount.Mul(amount, numerator).Quo(amount, denominator)
	}
	pcPnL, coinPnL := share(diffX, pcScale), share(diffY, coinScale)
	if pcPnL.Sign() == 0 || coinPnL.Sign() == 0 {
		return nil
	}
	pc.Sub(pc, pcPnL)
	coin.Sub(coin, coinPnL)
	return nil
}
