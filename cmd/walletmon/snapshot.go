package main

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

// Token is an ERC-20 the monitor tracks alongside native ETH.
type Token struct {
	Address  common.Address
	Symbol   string
	Decimals int // resolved at startup via decimals(); defaults to 18
}

// Snapshot is a consistent view of the wallet's holdings at one specific block.
// Pinning every reading to the same block number is what guarantees the ETH and
// token amounts in a single report can't drift relative to each other.
type Snapshot struct {
	BlockNumber uint64
	BlockTime   uint64 // unix seconds, from the block header
	WeiBalance  *big.Int
	Tokens      map[common.Address]*big.Int // by token contract address
}

// readSnapshot resolves blockArg to a concrete block, then reads the native and
// token balances all pinned to that exact block.
//
// blockArg may be nil (latest) or a tag sentinel (e.g. finalized); we resolve it
// to a real header first so that every subsequent balance call references the
// same immutable block number, immune to the head moving mid-read.
func readSnapshot(ctx context.Context, pool *Pool, wallet common.Address, tokens []Token, blockArg *big.Int) (*Snapshot, error) {
	header, err := pool.HeaderByNumber(ctx, blockArg)
	if err != nil {
		return nil, fmt.Errorf("resolve block header: %w", err)
	}
	pinned := header.Number // concrete block number for all reads below

	wei, err := pool.BalanceAt(ctx, wallet, pinned)
	if err != nil {
		return nil, fmt.Errorf("read ETH balance: %w", err)
	}

	snap := &Snapshot{
		BlockNumber: header.Number.Uint64(),
		BlockTime:   header.Time,
		WeiBalance:  wei,
		Tokens:      make(map[common.Address]*big.Int, len(tokens)),
	}

	for _, t := range tokens {
		bal, err := erc20BalanceOf(ctx, pool, t.Address, wallet, pinned)
		if err != nil {
			return nil, fmt.Errorf("read %s balance: %w", t.Symbol, err)
		}
		snap.Tokens[t.Address] = bal
	}

	return snap, nil
}

// ethBalanceAt returns the wallet's native ETH balance in wei at blockArg
// (nil = latest). Uses readSnapshot so block pinning matches the rest of the monitor.
func ethBalanceAt(ctx context.Context, pool *Pool, wallet common.Address, blockArg *big.Int) (*big.Int, error) {
	snap, err := readSnapshot(ctx, pool, wallet, nil, blockArg)
	if err != nil {
		return nil, err
	}
	return snap.WeiBalance, nil
}
