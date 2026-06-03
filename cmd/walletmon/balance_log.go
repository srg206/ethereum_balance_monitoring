package main

import (
	"context"
	"fmt"
	"os"
	"time"
)

// runBalanceLogger polls the wallet ETH balance every second and appends one
// line per tick to BalanceLogPath. Stops when ctx is cancelled.
func (m *Monitor) runBalanceLogger(ctx context.Context) {
	f, err := os.OpenFile(m.cfg.BalanceLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		m.log.Warn("balance log file unavailable", "path", m.cfg.BalanceLogPath, "err", err)
		return
	}
	defer f.Close()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			wei, err := ethBalanceAt(ctx, m.pool, m.cfg.Wallet, nil)
			ts := time.Now().Format(time.RFC3339)
			if err != nil {
				fmt.Fprintf(f, "%s wallet=%s err=%v\n", ts, m.cfg.Wallet.Hex(), err)
			} else {
				fmt.Fprintf(f, "%s wallet=%s balance_eth=%s balance_wei=%s\n",
					ts, m.cfg.Wallet.Hex(), formatUnits(wei, 18), wei.String())
			}
		}
	}
}
