package portfolio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

const (
	solanaOrcaProtocol = "orca-dex"
	solanaOrcaProgram  = "whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc"

	// Position (Anchor, 216 bytes): whirlpool at 8, position_mint at 40, liquidity u128 at 72,
	// tick_lower_index and tick_upper_index i32 at 88 and 92.
	solanaOrcaPositionSize      = 216
	solanaOrcaPositionWhirlpool = 8
	solanaOrcaPositionMint      = 40
	solanaOrcaPositionLiquidity = 72
	solanaOrcaPositionLower     = 88
	solanaOrcaPositionUpper     = 92

	// Whirlpool (653 bytes): sqrt_price u128 (Q64.64) at 65, token_mint_a at 101, token_mint_b at
	// 181.
	solanaOrcaWhirlpoolSize  = 653
	solanaOrcaWhirlpoolPrice = 65
	solanaOrcaWhirlpoolMintA = 101
	solanaOrcaWhirlpoolMintB = 181

	// PositionBundle (72 bytes): position_bundle_mint at 8, a 256-bit bitmap of bundle indexes in
	// use at 40, least significant bit first.
	solanaOrcaBundleSize   = 72
	solanaOrcaBundleMint   = 8
	solanaOrcaBundleBitmap = 40

	// solanaOrcaMaxCandidates bounds the single-unit holdings checked as position or bundle NFTs. A
	// wallet holding more reports Orca as not read rather than reading a part of it.
	solanaOrcaMaxCandidates = 200
)

var (
	solanaOrcaPositionTag  = solanaAnchorDiscriminator("Position")
	solanaOrcaWhirlpoolTag = solanaAnchorDiscriminator("Whirlpool")
	solanaOrcaBundleTag    = solanaAnchorDiscriminator("PositionBundle")
)

// solanaOrcaPosition is one Whirlpool position: its own NFT, or an index of a bundle the wallet holds.
type solanaOrcaPosition struct {
	address   string
	nft       string // the position NFT, or the bundle NFT for a bundled position
	whirlpool string
	liquidity *big.Int
	lower     int32
	upper     int32
}

// solanaOrcaCandidates are the held mints that may be position or bundle NFTs: a balance of one.
func solanaOrcaCandidates(holdings map[string]*big.Int) []string {
	var out []string
	for mint, amount := range holdings {
		if amount.IsInt64() && amount.Int64() == 1 {
			out = append(out, mint)
		}
	}
	slices.Sort(out)
	return out
}

// solanaOrcaAddress derives a program address of the Whirlpool program, one seed per argument.
func solanaOrcaAddress(seeds ...[]byte) (string, error) {
	return solanaFindProgramAddress(seeds, solanaOrcaProgram)
}

// solanaOrcaDiscovery maps each candidate NFT to its position and bundle addresses.
type solanaOrcaDiscovery struct {
	positions map[string]string // position address → NFT
	bundles   map[string]string // bundle address → bundle NFT
}

func solanaOrcaDiscover(holdings map[string]*big.Int) (solanaOrcaDiscovery, error) {
	candidates := solanaOrcaCandidates(holdings)
	if len(candidates) > solanaOrcaMaxCandidates {
		return solanaOrcaDiscovery{}, fmt.Errorf("the account holds %d single-unit tokens, more than the %d checked for Orca positions", len(candidates), solanaOrcaMaxCandidates)
	}
	found := solanaOrcaDiscovery{positions: map[string]string{}, bundles: map[string]string{}}
	for _, mint := range candidates {
		key, err := solanaDecodeKey(mint)
		if err != nil {
			return found, err
		}
		position, err := solanaOrcaAddress([]byte("position"), key)
		if err != nil {
			return found, err
		}
		bundle, err := solanaOrcaAddress([]byte("position_bundle"), key)
		if err != nil {
			return found, err
		}
		found.positions[position] = mint
		found.bundles[bundle] = mint
	}
	return found, nil
}

// solanaOrcaBundled lists the bundled position addresses a bundle account says are in use.
func solanaOrcaBundled(account *SolanaAccount, nft string) ([]string, error) {
	data := account.Data
	if account.Owner != solanaOrcaProgram || len(data) < solanaOrcaBundleSize || !bytes.Equal(data[:8], solanaOrcaBundleTag) ||
		solanaEncodeKey(data[solanaOrcaBundleMint:solanaOrcaBundleMint+32]) != nft {
		return nil, errors.New("not the bundle of this NFT")
	}
	key, err := solanaDecodeKey(nft)
	if err != nil {
		return nil, err
	}
	var out []string
	for index := range 256 {
		if data[solanaOrcaBundleBitmap+index/8]&(1<<(index%8)) == 0 {
			continue
		}
		address, err := solanaOrcaAddress([]byte("bundled_position"), key, []byte(strconv.Itoa(index)))
		if err != nil {
			return nil, err
		}
		out = append(out, address)
	}
	return out, nil
}

func solanaOrcaParsePosition(account *SolanaAccount, address, nft string, bundled bool) (*solanaOrcaPosition, error) {
	data := account.Data
	if account.Owner != solanaOrcaProgram || len(data) < solanaOrcaPositionSize || !bytes.Equal(data[:8], solanaOrcaPositionTag) {
		return nil, errors.New("not a Whirlpool position")
	}
	// A position's own NFT is its position_mint; a bundled one records the bundle's NFT.
	if !bundled && solanaEncodeKey(data[solanaOrcaPositionMint:solanaOrcaPositionMint+32]) != nft {
		return nil, errors.New("not the position of this NFT")
	}
	lower := int32(binary.LittleEndian.Uint32(data[solanaOrcaPositionLower:]))
	upper := int32(binary.LittleEndian.Uint32(data[solanaOrcaPositionUpper:]))
	if lower >= upper {
		return nil, errors.New("position has an empty tick range")
	}
	return &solanaOrcaPosition{
		address:   address,
		nft:       nft,
		whirlpool: solanaEncodeKey(data[solanaOrcaPositionWhirlpool : solanaOrcaPositionWhirlpool+32]),
		liquidity: solanaLittleInt(data[solanaOrcaPositionLiquidity : solanaOrcaPositionLiquidity+16]),
		lower:     lower,
		upper:     upper,
	}, nil
}

type solanaOrcaWhirlpool struct {
	price        *big.Int // Q64.64
	mintA, mintB string
}

func solanaOrcaParseWhirlpool(account *SolanaAccount) (*solanaOrcaWhirlpool, error) {
	data := account.Data
	if account.Owner != solanaOrcaProgram || len(data) < solanaOrcaWhirlpoolSize || !bytes.Equal(data[:8], solanaOrcaWhirlpoolTag) {
		return nil, errors.New("not a whirlpool")
	}
	return &solanaOrcaWhirlpool{
		price: solanaLittleInt(data[solanaOrcaWhirlpoolPrice : solanaOrcaWhirlpoolPrice+16]),
		mintA: solanaEncodeKey(data[solanaOrcaWhirlpoolMintA : solanaOrcaWhirlpoolMintA+32]),
		mintB: solanaEncodeKey(data[solanaOrcaWhirlpoolMintB : solanaOrcaWhirlpoolMintB+32]),
	}, nil
}

// solanaOrcaSqrtPrice is a tick's square-root price in Q64.64. ponytail: Uniswap's Q64.96 tick math
// shifted down 32 bits, so a bound can differ from Orca's own by a unit in Q64.64 (about 1e-19 of
// the price); port Orca's sqrt_price_from_tick_index if a withdrawal quote must match to the unit.
func solanaOrcaSqrtPrice(tick int32) (*big.Int, error) {
	ratio, err := uniswapSqrtRatioAtTick(tick)
	if err != nil {
		return nil, err
	}
	return ratio.Rsh(ratio, 32), nil
}

// solanaOrca reads Whirlpool positions held as NFTs, directly or in a position bundle, and values
// their liquidity at the whirlpool's current price. Fees and rewards owed are not counted.
func solanaOrca(info SolanaProtocolInfo) solanaProtocol {
	// positions lists every position read so far, and what is still to be read.
	type read struct {
		positions []*solanaOrcaPosition
		want      []string
		err       error
	}
	walk := func(in solanaInput) read {
		found, err := solanaOrcaDiscover(in.holdings)
		if err != nil {
			return read{err: err}
		}
		var out read
		for address := range found.positions {
			out.want = append(out.want, address)
		}
		for address := range found.bundles {
			out.want = append(out.want, address)
		}
		add := func(address, nft string, bundled bool) {
			account, ok := in.accounts[address]
			if !ok {
				out.want = append(out.want, address)
				return
			}
			if account == nil {
				if bundled {
					out.err = errors.Join(out.err, fmt.Errorf("bundled position %s not found", address))
				}
				return
			}
			position, err := solanaOrcaParsePosition(account, address, nft, bundled)
			if err != nil {
				out.err = errors.Join(out.err, fmt.Errorf("position %s: %w", address, err))
				return
			}
			out.positions = append(out.positions, position)
		}
		for address, nft := range found.positions {
			if account, ok := in.accounts[address]; ok && account != nil {
				add(address, nft, false)
			}
		}
		for address, nft := range found.bundles {
			account, ok := in.accounts[address]
			if !ok || account == nil {
				continue
			}
			bundled, err := solanaOrcaBundled(account, nft)
			if err != nil {
				out.err = errors.Join(out.err, fmt.Errorf("bundle %s: %w", address, err))
				continue
			}
			for _, position := range bundled {
				add(position, nft, true)
			}
		}
		for _, position := range out.positions {
			out.want = append(out.want, position.whirlpool)
			if account := in.accounts[position.whirlpool]; account != nil {
				if pool, err := solanaOrcaParseWhirlpool(account); err == nil {
					out.want = append(out.want, pool.mintA, pool.mintB)
				}
			}
		}
		return out
	}
	return solanaProtocol{
		info: info,
		accounts: func(in solanaInput) []string {
			return walk(in).want
		},
		decode: func(in solanaInput) solanaPosition {
			read := walk(in)
			// A position that fails is reported; the others are still read.
			position := solanaPosition{err: read.err}
			for _, held := range read.positions {
				if held.liquidity.Sign() == 0 {
					continue
				}
				group, err := solanaOrcaGroup(in, held)
				if err != nil {
					position.fail(fmt.Errorf("position %s: %w", held.address, err))
					continue
				}
				position.groups = append(position.groups, group)
			}
			slices.SortFunc(position.groups, func(a, b SolanaGroup) int { return strings.Compare(a.ID, b.ID) })
			return position
		},
	}
}

// solanaOrcaGroup values one Orca position from its whirlpool and the whirlpool's mints.
func solanaOrcaGroup(in solanaInput, held *solanaOrcaPosition) (SolanaGroup, error) {
	account := in.accounts[held.whirlpool]
	if account == nil {
		return SolanaGroup{}, fmt.Errorf("whirlpool %s not found", held.whirlpool)
	}
	pool, err := solanaOrcaParseWhirlpool(account)
	if err != nil {
		return SolanaGroup{}, fmt.Errorf("whirlpool %s: %w", held.whirlpool, err)
	}
	tokens := make([]SolanaToken, 2)
	for i, mint := range []string{pool.mintA, pool.mintB} {
		_, decimals, err := solanaParseMint(in.accounts[mint])
		if err != nil {
			return SolanaGroup{}, fmt.Errorf("mint %s: %w", mint, err)
		}
		tokens[i] = SolanaToken{Mint: mint, Decimals: decimals}
	}
	lower, err := solanaOrcaSqrtPrice(held.lower)
	if err != nil {
		return SolanaGroup{}, err
	}
	upper, err := solanaOrcaSqrtPrice(held.upper)
	if err != nil {
		return SolanaGroup{}, err
	}
	a, b := suiCLMMAmounts(held.liquidity, pool.price, lower, upper)
	return SolanaGroup{
		ID: "orca:" + held.address,
		Components: []SolanaComponent{
			{Kind: "asset", Token: tokens[0], AmountRaw: a.String()},
			{Kind: "asset", Token: tokens[1], AmountRaw: b.String()},
		},
		Metadata: map[string]any{
			"position": held.address, "positionNft": held.nft, "whirlpool": held.whirlpool,
			"tickLower": held.lower, "tickUpper": held.upper, "liquidity": held.liquidity.String(),
		},
	}, nil
}
