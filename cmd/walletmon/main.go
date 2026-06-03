// Command walletmon is a production-grade wallet balance monitor.
//
// It tracks an address's ETH (and optional ERC-20) balances and prints every
// change at two confidence levels:
//
//	LIVE      = balance at the latest block. Fast, but can change on a reorg.
//	CONFIRMED = balance at the finalized block. Slower (~13 min behind tip on
//	            mainnet) but mathematically final — it can never be reorged.
//
// Only the CONFIRMED numbers are persisted to disk. On restart they form a
// trusted baseline, so the monitor reports exactly what changed while it was
// down, with no double counting and no phantom (reorged-away) entries.
//
// Best practices baked in:
//   - Multi-endpoint RPC with failover, retry and exponential backoff.
//   - WebSocket new-head subscription with auto-reconnect, plus a catch-up
//     poller as a safety net (never rely on push alone).
//   - All balances in a report are pinned to one block (no cross-call skew).
//   - finalized/safe tag auto-detection, with confirmation-depth fallback for
//     nodes that don't support it (e.g. anvil).
//   - Crash-safe atomic state persistence.
//   - Graceful shutdown on SIGINT/SIGTERM.
//   - Integer-only Wei->decimal formatting (no float precision loss).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

type Config struct {
	RPCURLs        []string
	Wallet         common.Address
	Tokens         []Token
	StatePath      string
	BalanceLogPath string        // append-only ETH balance samples (1 Hz)
	ConfirmDepth   uint64        // fallback "finalized" depth when the tag is unsupported
	PollInterval   time.Duration // catch-up poll cadence (also primary driver without WS)
	StaleAfter     time.Duration // warn if the chain head is older than this
	WatchAllTx     bool          // log every transaction in each new block

	useFinalizedTag bool // set by runtime probe, not by the user
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		flag.Usage()
		os.Exit(2)
	}

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Graceful shutdown: cancel the root context on Ctrl+C / SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := NewPool(ctx, log, cfg.RPCURLs)
	if err != nil {
		log.Error("startup failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	chainID, err := pool.ChainID(ctx)
	if err != nil {
		log.Error("could not read chain id", "err", err)
		os.Exit(1)
	}

	m := &Monitor{cfg: cfg, pool: pool, log: log, chainID: chainID}
	m.probeFinalized(ctx)
	m.resolveTokenDecimals(ctx)
	m.loadBaseline()

	log.Info("monitoring started",
		"chain_id", chainID,
		"wallet", cfg.Wallet.Hex(),
		"tokens", len(cfg.Tokens),
		"state_file", cfg.StatePath,
		"balance_log", cfg.BalanceLogPath,
		"watch_all_tx", cfg.WatchAllTx)

	go m.runBalanceLogger(ctx)

	if err := m.run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("monitor stopped with error", "err", err)
		os.Exit(1)
	}
	log.Info("shutdown complete")
}

// Monitor holds the running comparison state. It is driven by a single
// goroutine (the run loop), so its fields need no locking.
type Monitor struct {
	cfg     Config
	pool    *Pool
	log     *slog.Logger
	chainID *big.Int

	// Last seen LIVE (latest) balances, for change detection.
	liveWei    *big.Int
	liveTokens map[common.Address]*big.Int

	// Last CONFIRMED (finalized) balances — the trusted, persisted numbers.
	finalWei    *big.Int
	finalTokens map[common.Address]*big.Int
	finalBlock  uint64

	lastHeadProcessed uint64
}

// probeFinalized checks whether the node understands the "finalized" tag.
// anvil and some L2s/devnets don't, so we transparently fall back to a
// confirmation-depth (latest - N) definition of "confirmed".
func (m *Monitor) probeFinalized(ctx context.Context) {
	_, err := m.pool.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil {
		m.cfg.useFinalizedTag = false
		m.log.Warn("node has no 'finalized' tag; using confirmation depth",
			"confirmations", m.cfg.ConfirmDepth, "err", err)
		return
	}
	m.cfg.useFinalizedTag = true
	m.log.Info("using 'finalized' block tag for confirmed balances")
}

func (m *Monitor) resolveTokenDecimals(ctx context.Context) {
	for i := range m.cfg.Tokens {
		d, err := erc20Decimals(ctx, m.pool, m.cfg.Tokens[i].Address)
		if err != nil {
			m.log.Warn("decimals lookup failed, defaulting to 18",
				"token", m.cfg.Tokens[i].Symbol, "err", err)
			d = 18
		}
		m.cfg.Tokens[i].Decimals = d
		m.log.Info("monitoring token",
			"symbol", m.cfg.Tokens[i].Symbol,
			"address", m.cfg.Tokens[i].Address.Hex(),
			"decimals", d)
	}
}

func (m *Monitor) loadBaseline() {
	st, err := loadState(m.cfg.StatePath)
	if err != nil {
		m.log.Warn("could not load state, starting fresh", "err", err)
		return
	}
	if st == nil || !strings.EqualFold(st.Wallet, m.cfg.Wallet.Hex()) {
		return
	}
	m.finalBlock = st.FinalizedBlock
	if v, ok := new(big.Int).SetString(st.FinalizedBalanceWei, 10); ok {
		m.finalWei = v
	}
	m.finalTokens = make(map[common.Address]*big.Int)
	for a, raw := range st.FinalizedTokenRaw {
		if v, ok := new(big.Int).SetString(raw, 10); ok {
			m.finalTokens[common.HexToAddress(a)] = v
		}
	}
	m.log.Info("restored trusted baseline from disk",
		"finalized_block", m.finalBlock,
		"eth", formatUnits(m.finalWei, 18))
}

func (m *Monitor) run(ctx context.Context) error {
	heads := make(chan *types.Header, 16)

	sub, hasWS, err := m.pool.SubscribeNewHead(ctx, heads)
	if hasWS && err != nil {
		m.log.Warn("ws subscribe failed, falling back to polling", "err", err)
		hasWS = false
	}

	// The catch-up poller runs in BOTH modes:
	//   - WS mode:   a slow safety net in case we miss a pushed head.
	//   - poll mode: the primary driver.
	pollEvery := m.cfg.PollInterval
	if hasWS {
		m.log.Info("subscribed to new heads over websocket")
		pollEvery = 30 * time.Second
	} else {
		m.log.Info("polling for new heads", "interval", pollEvery)
	}
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()

	// Establish an initial reading immediately.
	m.tick(ctx)

	var subErr <-chan error
	if sub != nil {
		subErr = sub.Err()
	}

	for {
		select {
		case <-ctx.Done():
			m.persist() // best-effort final save
			if sub != nil {
				sub.Unsubscribe()
			}
			return ctx.Err()

		case h := <-heads:
			m.onHead(ctx, h.Number.Uint64())

		case <-ticker.C:
			m.tick(ctx)

		case e := <-subErr:
			m.log.Warn("ws subscription dropped, reconnecting", "err", e)
			sub, subErr = m.resubscribe(ctx, heads)
		}
	}
}

// resubscribe re-establishes the WS subscription with backoff and catches up
// on anything missed while disconnected.
func (m *Monitor) resubscribe(ctx context.Context, heads chan *types.Header) (ethereum.Subscription, <-chan error) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return nil, nil
		}
		sub, hasWS, err := m.pool.SubscribeNewHead(ctx, heads)
		if hasWS && err == nil {
			m.log.Info("ws resubscribed")
			m.tick(ctx) // catch up immediately
			return sub, sub.Err()
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// tick polls the latest head number and processes it if it advanced.
func (m *Monitor) tick(ctx context.Context) {
	h, err := m.pool.HeaderByNumber(ctx, nil) // latest
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			m.log.Warn("poll latest header failed", "err", err)
		}
		return
	}
	m.onHead(ctx, h.Number.Uint64())
}

// onHead reacts to a new chain head: refresh the live view, then reconcile the
// confirmed (finalized) view and persist if it advanced.
func (m *Monitor) onHead(ctx context.Context, headNum uint64) {
	if headNum <= m.lastHeadProcessed {
		return // already handled this block (dedup across WS + poller)
	}
	m.lastHeadProcessed = headNum

	if m.cfg.WatchAllTx {
		m.logBlockTransactions(ctx, headNum)
	}

	// 1) LIVE view — optimistic, pinned to latest.
	live, err := readSnapshot(ctx, m.pool, m.cfg.Wallet, m.cfg.Tokens, nil)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			m.log.Warn("read live snapshot failed", "err", err)
		}
		return
	}
	m.reportLive(live)

	// Health: warn if the head is suspiciously old (node stuck / not syncing).
	if age := time.Since(time.Unix(int64(live.BlockTime), 0)); age > m.cfg.StaleAfter {
		m.log.Warn("chain head looks stale",
			"head", live.BlockNumber, "age", age.Round(time.Second))
	}

	// 2) CONFIRMED view — the number we trust and persist.
	fin, err := readSnapshot(ctx, m.pool, m.cfg.Wallet, m.cfg.Tokens, m.finalizedArg(live.BlockNumber))
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			m.log.Warn("read finalized snapshot failed", "err", err)
		}
		return
	}
	if fin.BlockNumber > m.finalBlock || m.finalWei == nil {
		m.reportFinal(fin)
		m.finalBlock = fin.BlockNumber
		m.finalWei = fin.WeiBalance
		m.finalTokens = fin.Tokens
		m.persist()
	}
}

// finalizedArg returns the block argument for the confirmed view: either the
// "finalized" tag, or latest-minus-confirmations as a fallback.
func (m *Monitor) finalizedArg(headNum uint64) *big.Int {
	if m.cfg.useFinalizedTag {
		return big.NewInt(int64(rpc.FinalizedBlockNumber))
	}
	if headNum <= m.cfg.ConfirmDepth {
		return big.NewInt(0) // very short chain (e.g. fresh anvil)
	}
	return new(big.Int).SetUint64(headNum - m.cfg.ConfirmDepth)
}

func (m *Monitor) reportLive(s *Snapshot) {
	if m.liveWei == nil || m.liveWei.Cmp(s.WeiBalance) != 0 {
		if m.liveWei == nil {
			m.log.Info("LIVE balance", "asset", "ETH", "block", s.BlockNumber,
				"balance", formatUnits(s.WeiBalance, 18), "status", "initial")
		} else {
			m.log.Info("LIVE balance changed", "asset", "ETH", "block", s.BlockNumber,
				"balance", formatUnits(s.WeiBalance, 18),
				"delta", signedDelta(m.liveWei, s.WeiBalance, 18), "status", "unconfirmed")
		}
		m.liveWei = s.WeiBalance
	}
	for _, t := range m.cfg.Tokens {
		nb := s.Tokens[t.Address]
		ob := m.liveTokens[t.Address]
		if ob != nil && ob.Cmp(nb) == 0 {
			continue
		}
		if ob == nil {
			m.log.Info("LIVE balance", "asset", t.Symbol, "block", s.BlockNumber,
				"balance", formatUnits(nb, t.Decimals), "status", "initial")
		} else {
			m.log.Info("LIVE balance changed", "asset", t.Symbol, "block", s.BlockNumber,
				"balance", formatUnits(nb, t.Decimals),
				"delta", signedDelta(ob, nb, t.Decimals), "status", "unconfirmed")
		}
		if m.liveTokens == nil {
			m.liveTokens = make(map[common.Address]*big.Int)
		}
		m.liveTokens[t.Address] = nb
	}
}

func (m *Monitor) reportFinal(s *Snapshot) {
	if m.finalWei == nil || m.finalWei.Cmp(s.WeiBalance) != 0 {
		if m.finalWei == nil {
			m.log.Info("CONFIRMED balance baseline", "asset", "ETH",
				"finalized_block", s.BlockNumber,
				"balance", formatUnits(s.WeiBalance, 18), "status", "finalized")
		} else {
			m.log.Info("CONFIRMED balance changed", "asset", "ETH",
				"finalized_block", s.BlockNumber,
				"balance", formatUnits(s.WeiBalance, 18),
				"delta", signedDelta(m.finalWei, s.WeiBalance, 18), "status", "finalized")
		}
	}
	for _, t := range m.cfg.Tokens {
		nb := s.Tokens[t.Address]
		ob := m.finalTokens[t.Address]
		if ob != nil && ob.Cmp(nb) == 0 {
			continue
		}
		if ob == nil {
			m.log.Info("CONFIRMED balance baseline", "asset", t.Symbol,
				"finalized_block", s.BlockNumber,
				"balance", formatUnits(nb, t.Decimals), "status", "finalized")
		} else {
			m.log.Info("CONFIRMED balance changed", "asset", t.Symbol,
				"finalized_block", s.BlockNumber,
				"balance", formatUnits(nb, t.Decimals),
				"delta", signedDelta(ob, nb, t.Decimals), "status", "finalized")
		}
	}
}

func (m *Monitor) persist() {
	st := &State{
		Wallet:              m.cfg.Wallet.Hex(),
		FinalizedBlock:      m.finalBlock,
		FinalizedBalanceWei: "0",
		FinalizedTokenRaw:   make(map[string]string),
	}
	if m.finalWei != nil {
		st.FinalizedBalanceWei = m.finalWei.String()
	}
	for a, v := range m.finalTokens {
		st.FinalizedTokenRaw[a.Hex()] = v.String()
	}
	if err := saveState(m.cfg.StatePath, st); err != nil {
		m.log.Warn("persist state failed", "err", err)
	}
}

// loadConfig resolves configuration with the precedence: CLI flag > env var >
// built-in default. A .env file in the project root (or any parent of cwd) is
// loaded automatically; env vars already set in the shell take precedence.
func loadConfig() (Config, error) {
	loadDotEnv()

	var (
		rpcFlag = flag.String("rpc",
			firstNonEmpty(os.Getenv("ETH_RPC_URLS"), os.Getenv("ETH_RPC_URL"), "http://127.0.0.1:8545"),
			"comma-separated RPC URLs (put ws:// or wss:// first for push). Env: ETH_RPC_URLS / ETH_RPC_URL")
		walletFlag = flag.String("wallet", os.Getenv("MONITOR_WALLET"),
			"wallet address to monitor. Env: MONITOR_WALLET")
		tokensFlag = flag.String("tokens", os.Getenv("MONITOR_TOKENS"),
			"comma-separated ERC-20 tokens as 0xADDR:SYMBOL. Env: MONITOR_TOKENS")
		stateFlag = flag.String("state", firstNonEmpty(os.Getenv("WALLETMON_STATE"), "walletmon-state.json"),
			"path to the persistent state file. Env: WALLETMON_STATE")
		balanceLogFlag = flag.String("balance-log", firstNonEmpty(os.Getenv("WALLETMON_BALANCE_LOG"), "walletmon-balance.log"),
			"append-only file for 1 Hz ETH balance samples. Env: WALLETMON_BALANCE_LOG")
		confFlag = flag.Uint64("confirmations", envUint64("WALLETMON_CONFIRMATIONS", 64),
			"confirmation depth used when the 'finalized' tag is unsupported. Env: WALLETMON_CONFIRMATIONS")
		pollFlag = flag.Duration("poll", envDuration("WALLETMON_POLL", 12*time.Second),
			"catch-up poll interval. Env: WALLETMON_POLL")
		staleFlag = flag.Duration("stale", envDuration("WALLETMON_STALE", 60*time.Second),
			"warn if the chain head is older than this. Env: WALLETMON_STALE")
		watchTxFlag = flag.Bool("watch-txs", envBool("WALLETMON_WATCH_TXS", false),
			"log every transaction in each new block. Env: WALLETMON_WATCH_TXS (true/1/yes)")
	)
	flag.Parse()

	var urls []string
	for _, u := range strings.Split(*rpcFlag, ",") {
		if u = strings.TrimSpace(u); u != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return Config{}, errors.New("at least one RPC URL is required (-rpc or ETH_RPC_URLS)")
	}

	walletRaw := strings.TrimSpace(*walletFlag)
	if walletRaw == "" {
		return Config{}, errors.New("wallet is required (-wallet or MONITOR_WALLET)")
	}
	if !common.IsHexAddress(walletRaw) {
		return Config{}, fmt.Errorf("invalid wallet address: %s", walletRaw)
	}

	tokens, err := parseTokens(*tokensFlag)
	if err != nil {
		return Config{}, err
	}

	return Config{
		RPCURLs:        urls,
		Wallet:         common.HexToAddress(walletRaw),
		Tokens:         tokens,
		StatePath:      *stateFlag,
		BalanceLogPath: *balanceLogFlag,
		ConfirmDepth:   *confFlag,
		PollInterval:   *pollFlag,
		StaleAfter:     *staleFlag,
		WatchAllTx:     *watchTxFlag,
	}, nil
}

// parseTokens parses a comma-separated list of "0xADDR:SYMBOL" token specs.
func parseTokens(raw string) ([]Token, error) {
	var tokens []Token
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 || !common.IsHexAddress(strings.TrimSpace(kv[0])) {
			return nil, fmt.Errorf("invalid token spec %q (want 0xADDR:SYMBOL)", part)
		}
		tokens = append(tokens, Token{
			Address: common.HexToAddress(strings.TrimSpace(kv[0])),
			Symbol:  strings.TrimSpace(kv[1]),
		})
	}
	return tokens, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// envDuration reads a time.Duration from the environment, falling back to def
// (with a stderr warning) when unset or malformed.
func envDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: invalid %s=%q (%v), using %s\n", key, v, err, def)
		return def
	}
	return d
}

// envBool reads a boolean from the environment. Truthy: 1, true, yes, on (any case).
func envBool(key string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		fmt.Fprintf(os.Stderr, "warning: invalid %s=%q, using %v\n", key, v, def)
		return def
	}
}

// envUint64 reads a uint64 from the environment, falling back to def (with a
// stderr warning) when unset or malformed.
func envUint64(key string, def uint64) uint64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: invalid %s=%q (%v), using %d\n", key, v, err, def)
		return def
	}
	return n
}
