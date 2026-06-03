package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// State is the trusted baseline persisted between runs. Only CONFIRMED
// (finalized) numbers are stored: they can never be reorged away, so on restart
// they form a safe starting point for change detection.
//
// Balances are kept as base-10 strings to preserve full uint256 precision
// through JSON (which has no native big-integer type).
type State struct {
	Wallet              string            `json:"wallet"`
	FinalizedBlock      uint64            `json:"finalized_block"`
	FinalizedBalanceWei string            `json:"finalized_balance_wei"`
	FinalizedTokenRaw   map[string]string `json:"finalized_token_raw"` // token address -> raw balance
}

// loadState reads the state file. A missing file is not an error: it returns
// (nil, nil) so the caller starts from a clean baseline.
func loadState(path string) (*State, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("corrupt state file %s: %w", path, err)
	}
	return &st, nil
}

// saveState writes state atomically: it writes to a temp file in the same
// directory, fsyncs it, then renames over the target. A crash can therefore
// never leave a half-written state file — readers see either the old or the new
// version, never a torn one.
func saveState(path string, st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".walletmon-state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
