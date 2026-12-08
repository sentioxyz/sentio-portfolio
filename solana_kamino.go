package portfolio

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

const (
	solanaKaminoProtocol = "kamino-lend"
	solanaKaminoProgram  = "KLend2g3cP87fffoy8q1mQqGKjrxjC8boSyAYavgmjD"

	// Obligation (zero-copy, after the 8-byte discriminator): tag u64, last_update (16),
	// lending_market, owner, deposits [ObligationCollateral; 8] of 136 bytes each, then two
	// words and borrows [ObligationLiquidity; 5] of 200 bytes each.
	solanaKaminoObligationSize     = 3344
	solanaKaminoObligationMarket   = 32
	solanaKaminoObligationOwner    = 64
	solanaKaminoDeposits           = 96
	solanaKaminoDepositSize        = 136
	solanaKaminoDepositCount       = 8
	solanaKaminoBorrows            = 1208
	solanaKaminoBorrowSize         = 200
	solanaKaminoBorrowCount        = 5
	solanaKaminoBorrowCumulative   = 32 // BigFractionBytes: [u64; 4] value, then padding
	solanaKaminoBorrowAmountScaled = 88 // borrowed_amount_sf, u128 with 60 fractional bits

	// Reserve: version, last_update (slot u64, …, timestamp u32 at 28), lending_market at 32,
	// liquidity at 128, collateral at 2560, config at 4856.
	solanaKaminoReserveMinSize    = 5064
	solanaKaminoReserveSlot       = 16
	solanaKaminoReserveTimestamp  = 28
	solanaKaminoReserveMarket     = 32
	solanaKaminoLiquidityMint     = 128
	solanaKaminoAvailable         = 224
	solanaKaminoBorrowedScaled    = 232
	solanaKaminoMintDecimals      = 272
	solanaKaminoReserveCumulative = 296
	solanaKaminoProtocolFees      = 344
	solanaKaminoReferrerFees      = 360
	solanaKaminoPendingFees       = 376
	solanaKaminoCollateralSupply  = 2592
	solanaKaminoHostFixedRate     = 4858 // u16 bps
	solanaKaminoInterestBasis     = 4865 // 0 slots, 1 seconds
	solanaKaminoProtocolTakeRate  = 4870 // u8 percent
	solanaKaminoBorrowCurve       = 4920 // 11 × (utilization bps u32, rate bps u32)
	solanaKaminoTokenName         = 5032 // [u8; 32]

	solanaKaminoScaleBits      = 60
	solanaKaminoSlotsPerYear   = 2 * 60 * 60 * 24 * 365
	solanaKaminoSecondsPerYear = 60 * 60 * 24 * 365
)

var (
	solanaKaminoObligationTag = solanaAnchorDiscriminator("Obligation")
	solanaKaminoReserveTag    = solanaAnchorDiscriminator("Reserve")
)

// solanaAnchorDiscriminator is the first 8 bytes Anchor writes to an account of the named type.
func solanaAnchorDiscriminator(name string) []byte {
	sum := sha256.Sum256([]byte("account:" + name))
	return sum[:8]
}

// solanaKaminoMarket is a Kamino lending market, from Kamino's market list with each confirmed on
// chain as a klend lending market. It goes stale as markets launch; a new market's positions are
// not read until it is added.
type solanaKaminoMarket struct {
	Market string `json:"market"`
	Name   string `json:"name"`
}

//go:embed solana-kamino-markets.json
var solanaKaminoMarketsJSON []byte

var solanaKaminoMarkets = func() []solanaKaminoMarket {
	var markets []solanaKaminoMarket
	if err := json.Unmarshal(solanaKaminoMarketsJSON, &markets); err != nil {
		panic(err)
	}
	return markets
}()

// solanaKaminoObligations is the plain obligation (tag 0, id 0, no seed accounts) owner has in each
// market, by address. That is the obligation Kamino's lending UI opens; multiply and leverage
// obligations are seeded by their token pair and are not discovered.
func solanaKaminoObligations(owner string) (map[string]solanaKaminoMarket, error) {
	ownerKey, err := solanaDecodeKey(owner)
	if err != nil {
		return nil, err
	}
	none := make([]byte, 32)
	out := make(map[string]solanaKaminoMarket, len(solanaKaminoMarkets))
	for _, market := range solanaKaminoMarkets {
		marketKey, err := solanaDecodeKey(market.Market)
		if err != nil {
			return nil, err
		}
		address, err := solanaFindProgramAddress([][]byte{{0}, {0}, ownerKey, marketKey, none, none}, solanaKaminoProgram)
		if err != nil {
			return nil, err
		}
		out[address] = market
	}
	return out, nil
}

type solanaKaminoEntry struct {
	reserve string
	// amount is collateral tokens for a deposit; for a borrow, the scaled debt and the cumulative
	// borrow rate it was last accrued at.
	amount     *big.Int
	cumulative *big.Int
}

// solanaKaminoParseObligation reads a plain obligation of owner in market.
func solanaKaminoParseObligation(account *SolanaAccount, owner, market string) (deposits, borrows []solanaKaminoEntry, err error) {
	data := account.Data
	if account.Owner != solanaKaminoProgram || len(data) < solanaKaminoObligationSize || !bytes.Equal(data[:8], solanaKaminoObligationTag) ||
		solanaEncodeKey(data[solanaKaminoObligationOwner:solanaKaminoObligationOwner+32]) != owner ||
		solanaEncodeKey(data[solanaKaminoObligationMarket:solanaKaminoObligationMarket+32]) != market {
		return nil, nil, errors.New("not this owner's obligation in this market")
	}
	empty := make([]byte, 32)
	for i := range solanaKaminoDepositCount {
		at := solanaKaminoDeposits + i*solanaKaminoDepositSize
		amount := binary.LittleEndian.Uint64(data[at+32:])
		if bytes.Equal(data[at:at+32], empty) || amount == 0 {
			continue
		}
		deposits = append(deposits, solanaKaminoEntry{reserve: solanaEncodeKey(data[at : at+32]), amount: new(big.Int).SetUint64(amount)})
	}
	for i := range solanaKaminoBorrowCount {
		at := solanaKaminoBorrows + i*solanaKaminoBorrowSize
		amount := solanaLittleInt(data[at+solanaKaminoBorrowAmountScaled : at+solanaKaminoBorrowAmountScaled+16])
		if bytes.Equal(data[at:at+32], empty) || amount.Sign() == 0 {
			continue
		}
		cumulative := solanaLittleInt(data[at+solanaKaminoBorrowCumulative : at+solanaKaminoBorrowCumulative+32])
		if cumulative.Sign() == 0 {
			return nil, nil, errors.New("borrow without a cumulative rate")
		}
		borrows = append(borrows, solanaKaminoEntry{reserve: solanaEncodeKey(data[at : at+32]), amount: amount, cumulative: cumulative})
	}
	return deposits, borrows, nil
}

// solanaLittleInt reads an unsigned little-endian integer.
func solanaLittleInt(le []byte) *big.Int {
	be := make([]byte, len(le))
	for i, b := range le {
		be[len(le)-1-i] = b
	}
	return new(big.Int).SetBytes(be)
}

// solanaKaminoReserve is a reserve with interest accrued from its last update to the read, as
// klend's refresh_reserve accrues it. ponytail: refresh_reserve then also distributes the
// reserve's reward budget into its available liquidity (distribute_rewards), which is not modelled,
// so on a reserve with funded rewards a deposit is valued below a refresh at the read by at most the
// rewards due since its last update. Model it from rewards_amount_available,
// rewards_amount_per_accrual_unit and the market's reserve_rewards_max_apr_bps if that matters.
type solanaKaminoReserve struct {
	token SolanaToken
	// supply is the liquidity the reserve's collateral redeems for, and collateralSupply the
	// collateral minted against it.
	supply           *big.Float
	collateralSupply *big.Float
	// cumulative is the reserve's cumulative borrow rate, accrued.
	cumulative *big.Float
}

func solanaKaminoParseReserve(account *SolanaAccount, market string, slot uint64, now time.Time) (*solanaKaminoReserve, error) {
	data := account.Data
	if account.Owner != solanaKaminoProgram || len(data) < solanaKaminoReserveMinSize || !bytes.Equal(data[:8], solanaKaminoReserveTag) ||
		solanaEncodeKey(data[solanaKaminoReserveMarket:solanaKaminoReserveMarket+32]) != market {
		return nil, errors.New("not a reserve of this market")
	}
	decimals := binary.LittleEndian.Uint64(data[solanaKaminoMintDecimals:])
	if decimals > 255 {
		return nil, errors.New("reserve declares invalid decimals")
	}
	scale := new(big.Float).SetInt(new(big.Int).Lsh(big.NewInt(1), solanaKaminoScaleBits))
	scaled := func(at int) *big.Float {
		return new(big.Float).Quo(new(big.Float).SetInt(solanaLittleInt(data[at:at+16])), scale)
	}
	available := new(big.Float).SetUint64(binary.LittleEndian.Uint64(data[solanaKaminoAvailable:]))
	borrowed := scaled(solanaKaminoBorrowedScaled)
	fees := new(big.Float).Add(scaled(solanaKaminoProtocolFees), scaled(solanaKaminoReferrerFees))
	fees.Add(fees, scaled(solanaKaminoPendingFees))
	supply := new(big.Float).Add(available, borrowed)
	supply.Sub(supply, fees)

	// Accrue as refresh_reserve would at the read: the borrow curve at the current utilization
	// plus the host's fixed rate, compounded over the slots or seconds since the last update.
	elapsed, perYear := uint64(0), uint64(solanaKaminoSlotsPerYear)
	if data[solanaKaminoInterestBasis] == 1 {
		perYear = solanaKaminoSecondsPerYear
		if last := int64(binary.LittleEndian.Uint32(data[solanaKaminoReserveTimestamp:])); last > 0 && now.Unix() > last {
			elapsed = uint64(now.Unix() - last)
		}
	} else if last := binary.LittleEndian.Uint64(data[solanaKaminoReserveSlot:]); slot > last {
		elapsed = slot - last
	}
	utilization := 0.0
	if supply.Sign() > 0 {
		utilization, _ = new(big.Float).Quo(borrowed, supply).Float64()
	}
	hostRate := float64(binary.LittleEndian.Uint16(data[solanaKaminoHostFixedRate:])) / 1e4
	rate := solanaKaminoCurveRate(data[solanaKaminoBorrowCurve:], utilization) + hostRate
	growth := solanaKaminoCompound(rate, elapsed, perYear)
	hostGrowth := solanaKaminoCompound(hostRate, elapsed, perYear)

	newDebt := new(big.Float).Mul(borrowed, big.NewFloat(growth))
	hostFee := new(big.Float).Mul(borrowed, big.NewFloat(hostGrowth-1))
	variable := new(big.Float).Sub(newDebt, borrowed)
	variable.Sub(variable, hostFee)
	protocolFee := new(big.Float).Mul(variable, big.NewFloat(float64(data[solanaKaminoProtocolTakeRate])/100))
	supply.Add(supply, variable)
	supply.Sub(supply, protocolFee)

	cumulative := new(big.Float).SetInt(solanaLittleInt(data[solanaKaminoReserveCumulative : solanaKaminoReserveCumulative+32]))
	cumulative.Mul(cumulative, big.NewFloat(growth))

	return &solanaKaminoReserve{
		token: SolanaToken{
			Mint:     solanaEncodeKey(data[solanaKaminoLiquidityMint : solanaKaminoLiquidityMint+32]),
			Symbol:   string(bytes.TrimRight(data[solanaKaminoTokenName:solanaKaminoTokenName+32], "\x00")),
			Decimals: uint8(decimals),
		},
		supply:           supply,
		collateralSupply: new(big.Float).SetUint64(binary.LittleEndian.Uint64(data[solanaKaminoCollateralSupply:])),
		cumulative:       cumulative,
	}, nil
}

// solanaKaminoCurveRate is the borrow curve's rate at utilization: linear between the points that
// bracket it, the last point's rate past the end.
func solanaKaminoCurveRate(curve []byte, utilization float64) float64 {
	point := func(i int) (float64, float64) {
		return float64(binary.LittleEndian.Uint32(curve[8*i:])) / 1e4, float64(binary.LittleEndian.Uint32(curve[8*i+4:])) / 1e4
	}
	for i := 1; i < 11; i++ {
		startU, startR := point(i - 1)
		endU, endR := point(i)
		if utilization <= endU && endU > startU {
			return startR + (utilization-startU)*(endR-startR)/(endU-startU)
		}
	}
	_, last := point(10)
	return last
}

// solanaKaminoCompound is klend's approximate_compounded_interest: (1 + rate/perYear)^elapsed to
// three terms of its binomial expansion.
func solanaKaminoCompound(rate float64, elapsed, perYear uint64) float64 {
	if elapsed == 0 {
		return 1
	}
	base, n := rate/float64(perYear), float64(elapsed)
	first := base * n
	second := first * base * (n - 1) / 2
	third := second * base * (n - 2) / 3
	return 1 + first + second + third
}

// solanaKamino reads each market's plain obligation of the owner, then the reserves it holds
// deposits and borrows in. Deposits are collateral tokens valued at the reserve's exchange rate;
// borrows are the scaled debt grown by the reserve's cumulative rate since the obligation last
// accrued, both accrued to the read.
func solanaKamino(info SolanaProtocolInfo) solanaProtocol {
	type obligationRead struct {
		market            solanaKaminoMarket
		deposits, borrows []solanaKaminoEntry
	}
	// obligations returns the obligations read, every address asked for, and why some could not be
	// parsed (they are left out, the others kept); err is a failure to derive the addresses at all.
	obligations := func(in solanaInput) (read map[string]obligationRead, addresses map[string]solanaKaminoMarket, skipped, err error) {
		addresses, err = solanaKaminoObligations(in.owner)
		if err != nil {
			return nil, nil, nil, err
		}
		read = map[string]obligationRead{}
		for address, market := range addresses {
			account, ok := in.accounts[address]
			if !ok || account == nil {
				continue
			}
			deposits, borrows, err := solanaKaminoParseObligation(account, in.owner, market.Market)
			if err != nil {
				skipped = errors.Join(skipped, fmt.Errorf("obligation %s: %w", address, err))
				continue
			}
			read[address] = obligationRead{market: market, deposits: deposits, borrows: borrows}
		}
		return read, addresses, skipped, nil
	}
	return solanaProtocol{
		info: info,
		accounts: func(in solanaInput) []string {
			read, addresses, _, err := obligations(in)
			if err != nil {
				return nil
			}
			var out []string
			for address := range addresses {
				out = append(out, address)
			}
			for _, obligation := range read {
				for _, entry := range append(append([]solanaKaminoEntry{}, obligation.deposits...), obligation.borrows...) {
					out = append(out, entry.reserve)
				}
			}
			return out
		},
		decode: func(in solanaInput) solanaPosition {
			read, _, skipped, err := obligations(in)
			if err != nil {
				return solanaPosition{err: err}
			}
			position := solanaPosition{err: skipped}
			// An obligation that fails is reported whole, never valued with a side missing; the
			// others are still read.
			value := func(address string, obligation obligationRead) (SolanaGroup, error) {
				group := SolanaGroup{
					ID:       "kamino:" + address,
					Label:    obligation.market.Name,
					Metadata: map[string]any{"obligation": address, "lendingMarket": obligation.market.Market},
				}
				reserves := map[string]*solanaKaminoReserve{}
				reserve := func(address string) (*solanaKaminoReserve, error) {
					if reserves[address] != nil {
						return reserves[address], nil
					}
					account := in.accounts[address]
					if account == nil {
						return nil, fmt.Errorf("reserve %s not found", address)
					}
					parsed, err := solanaKaminoParseReserve(account, obligation.market.Market, in.slot, in.now)
					if err != nil {
						return nil, fmt.Errorf("reserve %s: %w", address, err)
					}
					reserves[address] = parsed
					return parsed, nil
				}
				for _, deposit := range obligation.deposits {
					r, err := reserve(deposit.reserve)
					if err != nil {
						return SolanaGroup{}, err
					}
					if r.collateralSupply.Sign() == 0 {
						return SolanaGroup{}, fmt.Errorf("reserve %s has no collateral supply", deposit.reserve)
					}
					amount := new(big.Float).SetInt(deposit.amount)
					amount.Mul(amount, r.supply).Quo(amount, r.collateralSupply)
					group.Components = append(group.Components, SolanaComponent{Kind: "asset", Token: r.token, AmountRaw: solanaFloor(amount)})
				}
				for _, borrow := range obligation.borrows {
					r, err := reserve(borrow.reserve)
					if err != nil {
						return SolanaGroup{}, err
					}
					// The scaled debt has 60 fractional bits; the rates are in the same scale, so
					// their ratio carries none.
					amount := new(big.Float).SetInt(borrow.amount)
					amount.Mul(amount, r.cumulative).Quo(amount, new(big.Float).SetInt(borrow.cumulative))
					amount.Quo(amount, new(big.Float).SetInt(new(big.Int).Lsh(big.NewInt(1), solanaKaminoScaleBits)))
					group.Components = append(group.Components, SolanaComponent{Kind: "debt", Token: r.token, AmountRaw: solanaCeil(amount)})
				}
				return group, nil
			}
			for address, obligation := range read {
				group, err := value(address, obligation)
				if err != nil {
					position.fail(fmt.Errorf("obligation %s: %w", address, err))
					continue
				}
				if len(group.Components) > 0 {
					position.groups = append(position.groups, group)
				}
			}
			slices.SortFunc(position.groups, func(a, b SolanaGroup) int { return strings.Compare(a.ID, b.ID) })
			return position
		},
	}
}

// solanaFloor and solanaCeil round a non-negative amount to base units: an asset down and a debt up,
// as the program rounds them.
func solanaFloor(amount *big.Float) string {
	value, _ := amount.Int(nil)
	return value.String()
}

func solanaCeil(amount *big.Float) string {
	value, accuracy := amount.Int(nil)
	if accuracy == big.Below {
		value.Add(value, big.NewInt(1))
	}
	return value.String()
}
