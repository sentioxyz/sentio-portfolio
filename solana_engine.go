package portfolio

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"
	"sync"
	"time"
)

// SolanaPrices quotes Solana tokens in USD at the present.
type SolanaPrices interface {
	// SolanaUSDPrices quotes each mint, the empty mint being SOL itself. A mint absent from the
	// result is unpriced; the failures say why, and carry no credential.
	SolanaUSDPrices(ctx context.Context, mints []string) (map[string]float64, []SolanaPriceFailure)
}

// SolanaPriceFailure is why a mint, or every mint when Mint is empty and Message says so, was not
// priced.
type SolanaPriceFailure struct {
	Mint    string
	Message string
	// Unavailable marks a failure of the price service itself — an outage or a timeout rather than
	// an answer such as a missing quote — so asking again later may price the mint.
	Unavailable bool
}

// SolanaConfig builds a SolanaEngine.
type SolanaConfig struct {
	Reader SolanaReader
	Prices SolanaPrices
	// Pools finds Raydium pools by LP mint, which the chain cannot answer; nil leaves Raydium
	// positions unread, reported as such.
	Pools SolanaPoolResolver
	Now   func() time.Time
}

// SolanaPoolResolver finds the Raydium pool (AMM v4 or CPMM) of each LP mint. A mint it does not
// know is absent from the result; with an error, the result still holds what was found. The engine
// checks every answer against the pool account before using it, so a resolver need only find
// addresses.
type SolanaPoolResolver interface {
	RaydiumPools(ctx context.Context, lpMints []string) (map[string]string, error)
	// RaydiumPoolsChecked reports, after a scan, the (LP mint → pool) pairs the chain confirmed and
	// those it refused (the pool is not that program's pool of that mint), so a resolver caches only
	// confirmed pairs and looks a refused one up elsewhere. Pairs left unread are in neither.
	RaydiumPoolsChecked(confirmed, rejected map[string]string)
}

// SolanaEngine reads a Solana account's DeFi positions at the chain head. It reads the account's
// token accounts itself, with raw amounts, and never takes holdings from a wallet provider: a
// position's receipt must be counted from the chain, not from a display quantity.
//
// It does not report the wallet. A group that stands for wallet tokens names them in Receipts,
// so the caller that reports the wallet can drop them instead of counting them twice.
type SolanaEngine struct {
	reader SolanaReader
	prices SolanaPrices
	pools  SolanaPoolResolver
	now    func() time.Time
	// jupiterVaults indexes Jupiter Lend's position mints across scans.
	jupiterVaults *solanaJupiterVaultIndex
}

func NewSolanaEngine(config SolanaConfig) (*SolanaEngine, error) {
	if config.Reader == nil || config.Prices == nil {
		return nil, errors.New("a Solana engine needs a reader and prices")
	}
	e := &SolanaEngine{reader: config.Reader, prices: config.Prices, pools: config.Pools, now: config.Now, jupiterVaults: newSolanaJupiterVaultIndex()}
	if e.now == nil {
		e.now = time.Now
	}
	return e, nil
}

// SolanaProtocolInfo names a protocol the engine reads.
type SolanaProtocolInfo struct {
	ID   string
	Name string
}

// SolanaProtocols lists every protocol a SolanaEngine reads, in response order, so a host can
// recognize them even where it has no engine configured.
func SolanaProtocols() []SolanaProtocolInfo { return slices.Clone(solanaProtocols) }

// Protocols lists every protocol the engine reads, in response order.
func (e *SolanaEngine) Protocols() []SolanaProtocolInfo { return SolanaProtocols() }

// SolanaToken is a mint; the empty mint is SOL itself.
type SolanaToken struct {
	Mint     string
	Symbol   string
	Decimals uint8
}

type SolanaComponent struct {
	Kind      string
	Token     SolanaToken
	AmountRaw string
	PriceUSD  *float64
	ValueUSD  *float64
}

// SolanaReceipt is a wallet token, in base units, that a group stands for.
type SolanaReceipt struct {
	Mint      string
	AmountRaw string
}

type SolanaGroup struct {
	ID         string
	Label      string
	Components []SolanaComponent
	// ValueUSD is set only when every component was priced.
	ValueUSD *float64
	Metadata map[string]any
	// Receipts are the wallet tokens the group stands for. They are set only on a group valued in
	// full: a group left unpriced does not replace the wallet's own valuation of its receipt.
	Receipts []SolanaReceipt
}

// SolanaSnapshot is one protocol's positions, read at Slot.
type SolanaSnapshot struct {
	ProtocolID   string
	ProtocolName string
	Account      string
	Slot         uint64
	Groups       []SolanaGroup
	ValueUSD     *float64
}

// SolanaScanOptions selects protocols; none selects every one.
type SolanaScanOptions struct {
	ProtocolIDs map[string]struct{}
}

// SolanaResponse is a Solana scan's answer, shaped as SuiResponse is. Every selected protocol is
// either read, with a snapshot when it holds anything, or has a "protocol" error saying why not.
type SolanaResponse struct {
	Address            string
	SupportedProtocols []SolanaProtocolInfo
	Snapshots          []SolanaSnapshot
	ProtocolSummaries  []ProtocolSummary
	// Errors carry ChainID zero and scope "protocol" or "pricing".
	Errors []ScanError
	// Slot is the newest slot any read answered at.
	Slot uint64
	// Prices holds each quote a component was valued at, keyed by mint ("" for SOL).
	Prices      map[string]float64
	CompletedAt time.Time
}

// solanaPosition is what a decoder made of one protocol: the unpriced groups it read, and why the
// rest could not be. Both may be set: a position that fails costs only itself.
type solanaPosition struct {
	groups []SolanaGroup
	err    error
	// notes are coverage notes about this account's positions, such as ones of a kind not read.
	notes []string
}

func (p *solanaPosition) fail(err error) { p.err = errors.Join(p.err, err) }

// solanaInput is what a protocol reads from: the owner, its holdings by mint, the accounts read so
// far, and the slot and time they were read at.
type solanaInput struct {
	owner    string
	holdings map[string]*big.Int
	accounts map[string]*SolanaAccount
	slot     uint64
	now      time.Time
	// raydium resolves Raydium LP mints to pools, once per scan.
	raydium *solanaRaydiumLookup
	// jupiterVaults reads Jupiter Lend borrow positions, which take rounds of their own.
	jupiterVaults *solanaJupiterVaultReader
}

// solanaMaxReadRounds bounds how many times a protocol may ask for accounts that depend on the
// accounts it already read. The deepest chain is an Orca bundle: the bundle, its positions, their
// whirlpools, then the whirlpools' mints.
const solanaMaxReadRounds = 4

// solanaProtocol decodes one protocol from the account's holdings and the accounts it asked for.
type solanaProtocol struct {
	info SolanaProtocolInfo
	// accounts lists what decode needs read, given what is read so far. It is asked again after
	// each round until it names nothing new.
	accounts func(in solanaInput) []string
	decode   func(in solanaInput) solanaPosition
}

// Scan reads the selected protocols of owner at the head and values them.
func (e *SolanaEngine) Scan(ctx context.Context, owner string, options SolanaScanOptions) *SolanaResponse {
	selected := make([]solanaProtocol, 0, len(solanaProtocolTable))
	response := &SolanaResponse{Address: owner, Snapshots: []SolanaSnapshot{}, ProtocolSummaries: []ProtocolSummary{}, Errors: []ScanError{}, Prices: map[string]float64{}}
	for _, protocol := range solanaProtocolTable {
		if _, ok := options.ProtocolIDs[protocol.info.ID]; len(options.ProtocolIDs) == 0 || ok {
			selected = append(selected, protocol)
			response.SupportedProtocols = append(response.SupportedProtocols, protocol.info)
		}
	}
	defer func() { response.CompletedAt = e.now() }()
	failAll := func(protocols []solanaProtocol, message string) {
		for _, protocol := range protocols {
			response.Errors = append(response.Errors, ScanError{Scope: "protocol", ProtocolID: protocol.info.ID, ProtocolName: protocol.info.Name, Message: message})
		}
	}

	for _, protocol := range selected {
		if note := solanaCoverage(protocol.info.ID); note != "" {
			response.Errors = append(response.Errors, ScanError{Scope: "coverage", ProtocolID: protocol.info.ID, ProtocolName: protocol.info.Name, Message: note})
		}
	}

	holdings, slot, err := e.holdings(ctx, owner)
	if err != nil {
		failAll(selected, "failed to read the account's token accounts: "+PublicError(err))
		return response
	}
	response.Slot = slot

	in := solanaInput{owner: owner, holdings: holdings, accounts: map[string]*SolanaAccount{}, slot: slot, now: e.now(),
		raydium:       &solanaRaydiumLookup{ctx: ctx, resolver: e.pools},
		jupiterVaults: &solanaJupiterVaultReader{ctx: ctx, reader: e.reader, index: e.jupiterVaults, now: e.now()}}
	// A read that fails costs only the protocols that asked for it: they are reported unread and
	// ask for nothing more, while the others go on to be decoded.
	readFailed := make([]error, len(selected))
	for range solanaMaxReadRounds {
		wanted := map[string]bool{}
		askedBy := map[string][]int{}
		for i, protocol := range selected {
			if readFailed[i] != nil {
				continue
			}
			for _, address := range protocol.accounts(in) {
				if _, read := in.accounts[address]; !read {
					wanted[address] = true
					askedBy[address] = append(askedBy[address], i)
				}
			}
		}
		if len(wanted) == 0 {
			break
		}
		accounts, slot, err := e.accounts(ctx, wanted)
		if err != nil {
			for address := range wanted {
				for _, i := range askedBy[address] {
					readFailed[i] = err
				}
			}
			continue
		}
		maps.Copy(in.accounts, accounts)
		in.slot = max(in.slot, slot)
	}
	response.Slot = in.slot

	positions := make([]solanaPosition, len(selected))
	mints := map[string]bool{}
	for i, protocol := range selected {
		if readFailed[i] != nil {
			positions[i] = solanaPosition{err: fmt.Errorf("failed to read protocol accounts: %w", readFailed[i])}
			continue
		}
		positions[i] = protocol.decode(in)
		for _, group := range positions[i].groups {
			for _, component := range group.Components {
				if component.PriceUSD == nil {
					mints[component.Token.Mint] = true
				}
			}
		}
	}
	var prices map[string]float64
	if len(mints) > 0 {
		var failures []SolanaPriceFailure
		prices, failures = e.prices.SolanaUSDPrices(ctx, slices.Sorted(func(yield func(string) bool) {
			for mint := range mints {
				if !yield(mint) {
					return
				}
			}
		}))
		unavailable := ctx.Err() != nil
		for _, failure := range failures {
			response.Errors = append(response.Errors, ScanError{Scope: "pricing", Message: PublicError(errors.New(failure.Message))})
			unavailable = unavailable || failure.Unavailable
		}
		if unavailable {
			// As an EVM scan reports prices it did not finish fetching: the response is incomplete,
			// and a position left unvalued by it is not one that cannot be quoted.
			response.Errors = append(response.Errors, ScanError{Scope: "incomplete", Message: "prices not all fetched: the price source did not answer"})
		}
	}

	for i, protocol := range selected {
		position := positions[i]
		for _, note := range position.notes {
			response.Errors = append(response.Errors, ScanError{Scope: "coverage", ProtocolID: protocol.info.ID, ProtocolName: protocol.info.Name, Message: note})
		}
		if position.err != nil {
			// With groups, the protocol was read in part: the error names what is missing.
			failAll([]solanaProtocol{protocol}, PublicError(position.err))
		}
		if len(position.groups) == 0 {
			continue
		}
		snapshot, summary := solanaValue(owner, response.Slot, protocol.info, position.groups, prices)
		response.Snapshots = append(response.Snapshots, snapshot)
		response.ProtocolSummaries = append(response.ProtocolSummaries, summary)
		for _, group := range snapshot.Groups {
			for _, component := range group.Components {
				if component.PriceUSD != nil {
					if _, ok := response.Prices[component.Token.Mint]; !ok {
						response.Prices[component.Token.Mint] = *component.PriceUSD
					}
				}
			}
		}
	}
	return response
}

// holdings sums owner's raw balance per mint across both token programs.
func (e *SolanaEngine) holdings(ctx context.Context, owner string) (map[string]*big.Int, uint64, error) {
	if _, err := solanaDecodeKey(owner); err != nil {
		return nil, 0, err
	}
	programs := []string{solanaTokenProgram, solanaToken2022Program}
	results := make([][]SolanaTokenAccount, len(programs))
	slots := make([]uint64, len(programs))
	errs := make([]error, len(programs))
	var group sync.WaitGroup
	for i, program := range programs {
		group.Go(func() { results[i], slots[i], errs[i] = e.reader.TokenAccountsByOwner(ctx, owner, program) })
	}
	group.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, 0, err
	}
	holdings := map[string]*big.Int{}
	for _, accounts := range results {
		for _, account := range accounts {
			if account.Amount == 0 {
				continue
			}
			if holdings[account.Mint] == nil {
				holdings[account.Mint] = new(big.Int)
			}
			holdings[account.Mint].Add(holdings[account.Mint], new(big.Int).SetUint64(account.Amount))
		}
	}
	return holdings, max(slots[0], slots[1]), nil
}

// accounts reads every wanted account, solanaMaxMultipleAccounts at a time. Each position's
// accounts are few and are decoded together from whatever call read them; the head moves between
// calls, which a latest read accepts.
func (e *SolanaEngine) accounts(ctx context.Context, wanted map[string]bool) (map[string]*SolanaAccount, uint64, error) {
	addresses := make([]string, 0, len(wanted))
	for address := range wanted {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	out := make(map[string]*SolanaAccount, len(addresses))
	var slot uint64
	for chunk := range slices.Chunk(addresses, solanaMaxMultipleAccounts) {
		accounts, at, err := e.reader.MultipleAccounts(ctx, chunk)
		if err != nil {
			return nil, 0, err
		}
		for i, address := range chunk {
			out[address] = accounts[i]
		}
		slot = max(slot, at)
	}
	return out, slot, nil
}

// solanaValue prices a protocol's groups. A group is valued only when all its components are, and
// only a valued group keeps its receipts.
func solanaValue(owner string, slot uint64, info SolanaProtocolInfo, groups []SolanaGroup, prices map[string]float64) (SolanaSnapshot, ProtocolSummary) {
	snapshot := SolanaSnapshot{ProtocolID: info.ID, ProtocolName: info.Name, Account: owner, Slot: slot}
	summary := ProtocolSummary{ProtocolID: info.ID, ProtocolName: info.Name}
	valued := false
	for _, group := range groups {
		var asset, debt float64
		priced := true
		for i := range group.Components {
			component := &group.Components[i]
			summary.ComponentCount++
			price := component.PriceUSD
			if price == nil {
				if quote, ok := prices[component.Token.Mint]; ok {
					price = &quote
				}
			}
			if price == nil {
				priced = false
				continue
			}
			amount, _ := new(big.Int).SetString(component.AmountRaw, 10)
			value := suiComponentValue(amount, component.Token.Decimals, *price)
			component.PriceUSD, component.ValueUSD = price, &value
			summary.PricedComponents++
			if component.Kind == "debt" {
				debt += value
			} else {
				asset += value
			}
		}
		if priced {
			// A group's totals count only when the whole group is valued, so a summary never
			// mixes half a position into its assets.
			total := asset - debt
			group.ValueUSD = &total
			valued = true
			summary.AssetUSD += asset
			summary.DebtUSD += debt
			summary.TotalUSD += total
		} else {
			group.Receipts = nil
		}
		snapshot.Groups = append(snapshot.Groups, group)
	}
	if valued {
		total := summary.TotalUSD
		snapshot.ValueUSD = &total
	}
	return snapshot, summary
}

// solanaCoverage states what a protocol's reads leave out. The engine cannot tell whether an
// account holds such a position (that would need a program scan), so the note goes with every
// scan of the protocol: it qualifies the groups read and stops nothing.
func solanaCoverage(protocolID string) string {
	switch protocolID {
	case solanaKaminoProtocol:
		return fmt.Sprintf("plain obligations in the %d listed markets only; multiply and leverage obligations are not read", len(solanaKaminoMarkets))
	case solanaJupiterLendProtocol:
		return fmt.Sprintf("Earn positions in the %d listed jlTokens and plain (T1) borrow vaults of the main market only; smart vault positions are not read", len(solanaJupiterLendTokens))
	}
	return ""
}
