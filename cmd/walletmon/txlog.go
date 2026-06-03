package main

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// logBlockTransactions prints every transaction in the given block.
func (m *Monitor) logBlockTransactions(ctx context.Context, blockNum uint64) {
	block, err := m.pool.BlockByNumber(ctx, new(big.Int).SetUint64(blockNum))
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			m.log.Warn("read block for tx log failed", "block", blockNum, "err", err)
		}
		return
	}

	txs := block.Transactions()
	if len(txs) == 0 {
		m.log.Info("block has no transactions", "block", blockNum, "hash", block.Hash().Hex())
		return
	}

	signer := types.LatestSignerForChainID(m.chainID)
	for i, tx := range txs {
		from, err := types.Sender(signer, tx)
		if err != nil {
			from = common.Address{}
		}
		to := ""
		if dest := tx.To(); dest != nil {
			to = dest.Hex()
		} else {
			to = "(contract creation)"
		}
		m.log.Info("network tx",
			"block", blockNum,
			"index", i,
			"hash", tx.Hash().Hex(),
			"from", from.Hex(),
			"to", to,
			"value_eth", formatUnits(tx.Value(), 18),
			"value_wei", tx.Value().String(),
			"gas", tx.Gas(),
			"nonce", tx.Nonce(),
			"type", tx.Type(),
		)
	}
}
