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

const (
	solanaJupiterLendProtocol = "jupiter-lend"
	solanaJupiterLendProgram  = "jup3YeL8QhtSx1e253b2FDvsMNC87fDrgQZivbrndc9"

	// Lending (Anchor, 196 bytes): mint at 8, f_token_mint at 40, token_exchange_price u64 at 115
	// with 12 decimals of precision.
	solanaJupiterLendingSize          = 196
	solanaJupiterLendingMint          = 8
	solanaJupiterLendingTokenMint     = 40
	solanaJupiterLendingExchangePrice = 115
	solanaJupiterExchangePrecision    = 1_000_000_000_000
)

var solanaJupiterLendingTag = solanaAnchorDiscriminator("Lending")

// solanaJupiterLendToken is one jlToken of Jupiter Lend's Earn: the receipt for a supply of mint,
// redeemed through its Lending account. Checked in from the program's Lending accounts, each
// confirmed on chain.
type solanaJupiterLendToken struct {
	JLMint     string `json:"jlMint"`
	Symbol     string `json:"symbol"`
	Mint       string `json:"mint"`
	Underlying string `json:"underlying"`
	Decimals   uint8  `json:"decimals"`
	Lending    string `json:"lending"`
}

//go:embed solana-jupiter-lend.json
var solanaJupiterLendJSON []byte

var solanaJupiterLendTokens = func() map[string]solanaJupiterLendToken {
	var list []solanaJupiterLendToken
	if err := json.Unmarshal(solanaJupiterLendJSON, &list); err != nil {
		panic(err)
	}
	byMint := make(map[string]solanaJupiterLendToken, len(list))
	for _, token := range list {
		byMint[token.JLMint] = token
	}
	return byMint
}()

// solanaJupiterLend values each jlToken held at its Lending account's token exchange price, and
// the borrow vault positions held (solana_jupiter_vaults.go).
//
// ponytail: the stored price is the one of the jlToken's last Earn instruction, so it trails by
// the interest since then — minutes on an active jlToken, a fraction of a basis point a day at
// these rates. Accrue it from the liquidity reserve's rate if an idle jlToken ever matters.
func solanaJupiterLend(info SolanaProtocolInfo) solanaProtocol {
	held := func(holdings map[string]*big.Int) []solanaJupiterLendToken {
		var out []solanaJupiterLendToken
		for mint := range holdings {
			if token, ok := solanaJupiterLendTokens[mint]; ok {
				out = append(out, token)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].JLMint < out[j].JLMint })
		return out
	}
	return solanaProtocol{
		info: info,
		accounts: func(in solanaInput) []string {
			var out []string
			for _, token := range held(in.holdings) {
				out = append(out, token.Lending)
			}
			return out
		},
		decode: func(in solanaInput) solanaPosition {
			var position solanaPosition
			if in.jupiterVaults != nil {
				position = in.jupiterVaults.read(in.holdings)
			}
			for _, token := range held(in.holdings) {
				price, err := solanaJupiterExchangePrice(token, in.accounts[token.Lending])
				if err != nil {
					position.fail(fmt.Errorf("%s lending account: %w", token.Symbol, err))
					continue
				}
				shares := in.holdings[token.JLMint]
				amount := new(big.Int).Mul(shares, price)
				amount.Quo(amount, big.NewInt(solanaJupiterExchangePrecision))
				position.groups = append(position.groups, SolanaGroup{
					ID:    "jupiter-lend:" + token.JLMint,
					Label: token.Symbol,
					Components: []SolanaComponent{{
						Kind:      "asset",
						Token:     SolanaToken{Mint: token.Mint, Symbol: token.Underlying, Decimals: token.Decimals},
						AmountRaw: amount.String(),
					}},
					Metadata: map[string]any{"receiptMint": token.JLMint, "receiptSymbol": token.Symbol, "receiptAmountRaw": shares.String()},
					Receipts: []SolanaReceipt{{Mint: token.JLMint, AmountRaw: shares.String()}},
				})
			}
			return position
		},
	}
}

func solanaJupiterExchangePrice(token solanaJupiterLendToken, account *SolanaAccount) (*big.Int, error) {
	if account == nil {
		return nil, errors.New("account not found")
	}
	data := account.Data
	if account.Owner != solanaJupiterLendProgram || len(data) < solanaJupiterLendingSize || !bytes.Equal(data[:8], solanaJupiterLendingTag) ||
		solanaEncodeKey(data[solanaJupiterLendingMint:solanaJupiterLendingMint+32]) != token.Mint ||
		solanaEncodeKey(data[solanaJupiterLendingTokenMint:solanaJupiterLendingTokenMint+32]) != token.JLMint {
		return nil, errors.New("not the lending account of this jlToken")
	}
	price := binary.LittleEndian.Uint64(data[solanaJupiterLendingExchangePrice:])
	if price == 0 {
		return nil, errors.New("no exchange price")
	}
	return new(big.Int).SetUint64(price), nil
}
