package portfolio

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sync/atomic"
)

const (
	solanaTokenProgram     = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	solanaToken2022Program = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
	// solanaTokenAccountSize is an SPL token account's base layout; a Token-2022 account carries
	// its extensions after it.
	solanaTokenAccountSize = 165
	// solanaMintSize is an SPL mint's base layout.
	solanaMintSize = 82
	// solanaMaxMultipleAccounts is the most accounts one getMultipleAccounts call takes.
	solanaMaxMultipleAccounts = 100
	// solanaMaxRPCResponse bounds one JSON-RPC response body.
	solanaMaxRPCResponse = 64 << 20
)

// SolanaReader reads Solana account state at the chain head. Every method reports the slot its
// answer was read at.
type SolanaReader interface {
	// TokenAccountsByOwner lists owner's token accounts under one token program, with raw amounts.
	TokenAccountsByOwner(ctx context.Context, owner, program string) ([]SolanaTokenAccount, uint64, error)
	// MultipleAccounts reads at most solanaMaxMultipleAccounts accounts in one response; an
	// account that does not exist is nil.
	MultipleAccounts(ctx context.Context, addresses []string) ([]*SolanaAccount, uint64, error)
}

// SolanaTokenAccount is one token account: which mint it holds and how much, in base units.
type SolanaTokenAccount struct {
	Address string
	Mint    string
	Amount  uint64
}

// SolanaAccount is an account's owning program and raw data.
type SolanaAccount struct {
	Owner string
	Data  []byte
}

// SolanaCall sends one JSON-RPC call and decodes its result into result. A host that already has a
// Solana client (key rotation, quota, retries) passes its own to NewSolanaRPCCaller.
type SolanaCall func(ctx context.Context, method string, params []any, result any) error

// SolanaRPC is a SolanaReader over JSON-RPC.
type SolanaRPC struct {
	call SolanaCall
}

// NewSolanaRPC reads through endpoint with client, http.DefaultClient when nil. The endpoint
// usually embeds a key, so no error it returns names it.
func NewSolanaRPC(endpoint string, client *http.Client) *SolanaRPC {
	if client == nil {
		client = http.DefaultClient
	}
	var id atomic.Uint64
	return NewSolanaRPCCaller(func(ctx context.Context, method string, params []any, result any) error {
		return solanaHTTPCall(ctx, client, endpoint, id.Add(1), method, params, result)
	})
}

// NewSolanaRPCCaller reads through call.
func NewSolanaRPCCaller(call SolanaCall) *SolanaRPC { return &SolanaRPC{call: call} }

type solanaRPCContext struct {
	Context struct {
		Slot uint64 `json:"slot"`
	} `json:"context"`
}

type solanaRPCAccount struct {
	Owner string    `json:"owner"`
	Data  [2]string `json:"data"`
}

func solanaHTTPCall(ctx context.Context, client *http.Client, endpoint string, id uint64, method string, params []any, result any) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return redactEndpoints(err)
	}
	request.Header.Set("content-type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return redactEndpoints(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Solana RPC %s: HTTP %d", method, response.StatusCode)
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, solanaMaxRPCResponse)).Decode(&envelope); err != nil {
		return fmt.Errorf("Solana RPC %s: invalid response", method)
	}
	if envelope.Error != nil {
		return fmt.Errorf("Solana RPC %s: error %d", method, envelope.Error.Code)
	}
	if err := json.Unmarshal(envelope.Result, result); err != nil {
		return fmt.Errorf("Solana RPC %s: invalid result", method)
	}
	return nil
}

func (r *SolanaRPC) TokenAccountsByOwner(ctx context.Context, owner, program string) ([]SolanaTokenAccount, uint64, error) {
	var result struct {
		solanaRPCContext
		Value []struct {
			Pubkey  string           `json:"pubkey"`
			Account solanaRPCAccount `json:"account"`
		} `json:"value"`
	}
	params := []any{owner, map[string]string{"programId": program}, map[string]string{"encoding": "base64", "commitment": "confirmed"}}
	if err := r.call(ctx, "getTokenAccountsByOwner", params, &result); err != nil {
		return nil, 0, err
	}
	ownerKey, err := solanaDecodeKey(owner)
	if err != nil {
		return nil, 0, err
	}
	accounts := make([]SolanaTokenAccount, 0, len(result.Value))
	for _, item := range result.Value {
		data, err := solanaAccountData(item.Account)
		if err != nil {
			return nil, 0, err
		}
		account, err := solanaParseTokenAccount(data, ownerKey)
		if err != nil || item.Account.Owner != program {
			return nil, 0, errors.New("Solana RPC returned an invalid token account")
		}
		account.Address = item.Pubkey
		accounts = append(accounts, account)
	}
	return accounts, result.Context.Slot, nil
}

func (r *SolanaRPC) MultipleAccounts(ctx context.Context, addresses []string) ([]*SolanaAccount, uint64, error) {
	if len(addresses) > solanaMaxMultipleAccounts {
		return nil, 0, errors.New("too many accounts for one Solana read")
	}
	var result struct {
		solanaRPCContext
		Value []*solanaRPCAccount `json:"value"`
	}
	params := []any{addresses, map[string]string{"encoding": "base64", "commitment": "confirmed"}}
	if err := r.call(ctx, "getMultipleAccounts", params, &result); err != nil {
		return nil, 0, err
	}
	if len(result.Value) != len(addresses) {
		return nil, 0, errors.New("Solana RPC answered for a different number of accounts")
	}
	accounts := make([]*SolanaAccount, len(addresses))
	for i, item := range result.Value {
		if item == nil {
			continue
		}
		data, err := solanaAccountData(*item)
		if err != nil {
			return nil, 0, err
		}
		accounts[i] = &SolanaAccount{Owner: item.Owner, Data: data}
	}
	return accounts, result.Context.Slot, nil
}

func solanaAccountData(account solanaRPCAccount) ([]byte, error) {
	if account.Data[1] != "base64" {
		return nil, errors.New("Solana RPC returned account data in another encoding")
	}
	data, err := base64.StdEncoding.DecodeString(account.Data[0])
	if err != nil {
		return nil, errors.New("Solana RPC returned invalid account data")
	}
	return data, nil
}

// solanaParseTokenAccount reads the base layout shared by both token programs: mint, owner,
// amount. The owner must be the one asked about.
func solanaParseTokenAccount(data, owner []byte) (SolanaTokenAccount, error) {
	if len(data) < solanaTokenAccountSize || !bytes.Equal(data[32:64], owner) {
		return SolanaTokenAccount{}, errors.New("invalid token account")
	}
	return SolanaTokenAccount{Mint: solanaEncodeKey(data[0:32]), Amount: binary.LittleEndian.Uint64(data[64:72])}, nil
}

// solanaParseMint reads a mint's supply and decimals.
func solanaParseMint(account *SolanaAccount) (supply uint64, decimals uint8, err error) {
	if account == nil || (account.Owner != solanaTokenProgram && account.Owner != solanaToken2022Program) ||
		len(account.Data) < solanaMintSize {
		return 0, 0, errors.New("invalid mint account")
	}
	return binary.LittleEndian.Uint64(account.Data[36:44]), account.Data[44], nil
}

const solanaBase58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// solanaEncodeKey is key in base58, the way Solana writes addresses. ponytail: big.Int base
// conversion, quadratic but only ever run on 32 bytes.
func solanaEncodeKey(key []byte) string {
	n := new(big.Int).SetBytes(key)
	base, mod := big.NewInt(58), new(big.Int)
	var out []byte
	for n.Sign() > 0 {
		n.DivMod(n, base, mod)
		out = append(out, solanaBase58Alphabet[mod.Int64()])
	}
	for _, b := range key {
		if b != 0 {
			break
		}
		out = append(out, '1')
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

// solanaDecodeKey parses a base58 address of exactly 32 bytes.
func solanaDecodeKey(value string) ([]byte, error) {
	if len(value) < 32 || len(value) > 44 {
		return nil, errors.New("invalid Solana address")
	}
	n, base := new(big.Int), big.NewInt(58)
	zeros := 0
	for i, c := range []byte(value) {
		digit := bytes.IndexByte([]byte(solanaBase58Alphabet), c)
		if digit < 0 {
			return nil, errors.New("invalid Solana address")
		}
		if digit == 0 && i == zeros {
			zeros++
		}
		n.Mul(n, base).Add(n, big.NewInt(int64(digit)))
	}
	body := n.Bytes()
	if zeros+len(body) != 32 {
		return nil, errors.New("invalid Solana address")
	}
	return append(make([]byte, zeros), body...), nil
}
