package portfolio

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
)

var solanaSOL = SolanaToken{Symbol: "SOL", Decimals: 9}

// solanaProtocols is every protocol the engine reads, in response order.
var solanaProtocols = []SolanaProtocolInfo{
	{ID: "jito-liquid-staking", Name: "Jito Liquid Staking"},
	{ID: "binance-staked-sol", Name: "Binance Staked SOL"},
	{ID: "jupiter-staked-sol", Name: "Jupiter Staked SOL"},
	{ID: "sanctum-validator-lsts", Name: "Sanctum Validator LSTs"},
	{ID: "jupiter-perpetual-exchange", Name: "Jupiter Perpetual Exchange"},
	{ID: solanaKaminoProtocol, Name: "Kamino Lend"},
	{ID: solanaJupiterLendProtocol, Name: "Jupiter Lend"},
	{ID: solanaOrcaProtocol, Name: "Orca DEX"},
	{ID: solanaRaydiumProtocol, Name: "Raydium AMM"},
	{ID: solanaPumpSwapProtocol, Name: "PumpSwap"},
}

var solanaProtocolTable = func() []solanaProtocol {
	table := make([]solanaProtocol, 0, len(solanaProtocols))
	for _, info := range solanaProtocols {
		switch info.ID {
		case solanaJLPProtocol:
			table = append(table, solanaJLP(info))
		case solanaKaminoProtocol:
			table = append(table, solanaKamino(info))
		case solanaJupiterLendProtocol:
			table = append(table, solanaJupiterLend(info))
		case solanaOrcaProtocol:
			table = append(table, solanaOrca(info))
		case solanaRaydiumProtocol, solanaPumpSwapProtocol:
			table = append(table, solanaLPProtocol(info))
		default:
			table = append(table, solanaLSTProtocol(info))
		}
	}
	return table
}()

// solanaLST is one liquid staking token and the stake pool that redeems it.
type solanaLST struct {
	Protocol string `json:"protocol"`
	Mint     string `json:"mint"`
	Symbol   string `json:"symbol"`
	Pool     string `json:"pool"`
	// Program is the stake pool program that owns Pool: SPL's or one of Sanctum's deployments of
	// it, which share its account layout.
	Program string `json:"program"`
}

// solanaLSTs is checked in, from Sanctum's LST list with each pool's mint confirmed on chain. It
// goes stale as LSTs launch; an LST missing from it stays a wallet holding at its market price.
//
//go:embed solana-lsts.json
var solanaLSTsJSON []byte

var solanaLSTs = func() map[string]solanaLST {
	var list []solanaLST
	if err := json.Unmarshal(solanaLSTsJSON, &list); err != nil {
		panic(err)
	}
	byMint := make(map[string]solanaLST, len(list))
	for _, lst := range list {
		byMint[lst.Mint] = lst
	}
	return byMint
}()

// SPL stake pool account layout (StakePool, Borsh): account_type u8 = 1, then manager, staker,
// stake_deposit_authority (3 keys), stake_withdraw_bump_seed u8, validator_list, reserve_stake,
// pool_mint, manager_fee_account, token_program_id (5 keys), total_lamports u64,
// pool_token_supply u64.
const (
	solanaStakePoolType           = 1
	solanaStakePoolMintOffset     = 1 + 3*32 + 1 + 2*32
	solanaStakePoolLamportsOffset = solanaStakePoolMintOffset + 3*32
	solanaStakePoolMinSize        = solanaStakePoolLamportsOffset + 16
)

// solanaLSTProtocol values an LST at what its stake pool redeems it for: amount × total_lamports
// / pool_token_supply, in SOL. ponytail: the rate is the pool's as of its last epoch update, a
// fraction of an epoch's rewards behind until the pool is updated; read the epoch and accrue if
// that ever matters.
func solanaLSTProtocol(info SolanaProtocolInfo) solanaProtocol {
	held := func(holdings map[string]*big.Int) []solanaLST {
		var out []solanaLST
		for mint := range holdings {
			if lst, ok := solanaLSTs[mint]; ok && lst.Protocol == info.ID {
				out = append(out, lst)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Mint < out[j].Mint })
		return out
	}
	return solanaProtocol{
		info: info,
		accounts: func(in solanaInput) []string {
			var pools []string
			for _, lst := range held(in.holdings) {
				pools = append(pools, lst.Pool)
			}
			return pools
		},
		decode: func(in solanaInput) solanaPosition {
			var position solanaPosition
			for _, lst := range held(in.holdings) {
				lamports, err := solanaRedeem(lst, in.holdings[lst.Mint], in.accounts[lst.Pool])
				if err != nil {
					position.fail(fmt.Errorf("%s stake pool: %w", lst.Symbol, err))
					continue
				}
				amount := in.holdings[lst.Mint].String()
				position.groups = append(position.groups, SolanaGroup{
					ID:         "lst:" + lst.Mint,
					Label:      lst.Symbol,
					Components: []SolanaComponent{{Kind: "asset", Token: solanaSOL, AmountRaw: lamports.String()}},
					Metadata:   map[string]any{"receiptMint": lst.Mint, "receiptSymbol": lst.Symbol, "receiptAmountRaw": amount},
					Receipts:   []SolanaReceipt{{Mint: lst.Mint, AmountRaw: amount}},
				})
			}
			return position
		},
	}
}

// solanaRedeem is the lamports amount of lst redeems for, from its stake pool account.
func solanaRedeem(lst solanaLST, amount *big.Int, pool *SolanaAccount) (*big.Int, error) {
	if pool == nil {
		return nil, errors.New("account not found")
	}
	mint, err := solanaDecodeKey(lst.Mint)
	if err != nil {
		return nil, err
	}
	data := pool.Data
	if pool.Owner != lst.Program || len(data) < solanaStakePoolMinSize || data[0] != solanaStakePoolType ||
		!bytes.Equal(data[solanaStakePoolMintOffset:solanaStakePoolMintOffset+32], mint) {
		return nil, errors.New("not the pool of this mint")
	}
	lamports := new(big.Int).SetUint64(binary.LittleEndian.Uint64(data[solanaStakePoolLamportsOffset:]))
	supply := new(big.Int).SetUint64(binary.LittleEndian.Uint64(data[solanaStakePoolLamportsOffset+8:]))
	if supply.Sign() == 0 {
		return nil, errors.New("pool has no supply")
	}
	return lamports.Mul(lamports, amount).Quo(lamports, supply), nil
}

const (
	solanaJLPProtocol  = "jupiter-perpetual-exchange"
	solanaJLPMint      = "27G8MtK7VtTcCHkpASjSDdkWWYfoqT6ggEuKidVJidD4"
	solanaJLPPool      = "5BUwFW4nRbftYTDMbgxykoFWqWHPzahFSNAaaaJtVKsq"
	solanaPerpsProgram = "PERPHjGBqRHArX4DySjwM6UJHiR3sWAatqfdBS2qQJu"
	solanaJLPDecimals  = 6
	// solanaJLPMaxCustodies bounds the custody list a pool account may declare.
	solanaJLPMaxCustodies = 32
)

// solanaJLP values JLP at the pool's assets under management per JLP, as Jupiter prices it for
// minting and redeeming. It is one component of JLP at that price, not the custody tokens: the
// pool's split between them moves with traders' positions and is not the holder's to withdraw
// in kind.
func solanaJLP(info SolanaProtocolInfo) solanaProtocol {
	return solanaProtocol{
		info: info,
		accounts: func(in solanaInput) []string {
			if in.holdings[solanaJLPMint] == nil {
				return nil
			}
			return []string{solanaJLPPool, solanaJLPMint}
		},
		decode: func(in solanaInput) solanaPosition {
			amount := in.holdings[solanaJLPMint]
			if amount == nil {
				return solanaPosition{}
			}
			price, err := solanaJLPPrice(in.accounts[solanaJLPPool], in.accounts[solanaJLPMint])
			if err != nil {
				return solanaPosition{err: fmt.Errorf("JLP pool: %w", err)}
			}
			return solanaPosition{groups: []SolanaGroup{{
				ID:    "jlp",
				Label: "JLP",
				Components: []SolanaComponent{{
					Kind:      "asset",
					Token:     SolanaToken{Mint: solanaJLPMint, Symbol: "JLP", Decimals: solanaJLPDecimals},
					AmountRaw: amount.String(),
					PriceUSD:  &price,
				}},
				Receipts: []SolanaReceipt{{Mint: solanaJLPMint, AmountRaw: amount.String()}},
			}}}
		},
	}
}

// solanaJLPPrice is the pool's aum_usd over the JLP supply. The Pool account (Anchor) starts with
// an 8-byte discriminator, then name (a Borsh string), custodies (a vector of keys) and aum_usd
// (u128, 6 decimals).
func solanaJLPPrice(pool, mint *SolanaAccount) (float64, error) {
	if pool == nil || pool.Owner != solanaPerpsProgram {
		return 0, errors.New("not the JLP pool")
	}
	data, offset := pool.Data, 8
	for range 2 {
		if len(data) < offset+4 {
			return 0, errors.New("pool account too short")
		}
		length := int(binary.LittleEndian.Uint32(data[offset:]))
		if offset == 8 {
			offset += 4 + length // name
		} else {
			if length > solanaJLPMaxCustodies {
				return 0, errors.New("pool declares too many custodies")
			}
			offset += 4 + 32*length // custodies
		}
	}
	if len(data) < offset+16 {
		return 0, errors.New("pool account too short")
	}
	// aum_usd is little-endian; big.Int takes big-endian bytes.
	aum := make([]byte, 16)
	for i := range 16 {
		aum[15-i] = data[offset+i]
	}
	supply, decimals, err := solanaParseMint(mint)
	if err != nil {
		return 0, err
	}
	if decimals != solanaJLPDecimals || supply == 0 {
		return 0, errors.New("unexpected JLP mint")
	}
	// aum_usd and JLP both have 6 decimals, so the ratio of the raw values is the price.
	price, _ := new(big.Rat).SetFrac(new(big.Int).SetBytes(aum), new(big.Int).SetUint64(supply)).Float64()
	return price, nil
}
