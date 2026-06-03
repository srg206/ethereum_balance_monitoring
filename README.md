# walletmon — Ethereum wallet balance monitor

Production-grade monitor for the **ETH and ERC‑20 balances** of any Ethereum
address — including the address of a wallet you created in **Trust Wallet**.

It reports every balance change at two confidence levels:

| Level | Meaning | Speed | Can it be reversed? |
|-------|---------|-------|---------------------|
| **LIVE** | balance at the latest block | instant | yes — a reorg can undo it |
| **CONFIRMED** | balance at the *finalized* block | ~13 min behind the tip on mainnet | no — mathematically final |

Only `CONFIRMED` numbers are written to disk, so after a restart the monitor
reports exactly what changed while it was down — no double counting, no
phantom (reorged‑away) entries.

---

## 🔒 Security first — read this

Monitoring a balance is a **read‑only** operation. It needs **only your public
address** (the `0x…` string).

- ✅ **You need:** your public address, e.g. `0x70997970C51812dc3A010C7d01b50e0d17dc79C8`.
- ❌ **You never need, and must never paste anywhere:** your **12‑word recovery
  (seed) phrase** or any **private key**. No balance monitor requires them.
  Anyone who has them can drain your funds.

This program has no way to *move* funds — it only ever calls read methods
(`eth_getBalance`, `eth_call` → `balanceOf`). There is no signing code in it
on purpose.

### Where to find your Trust Wallet address
A Trust Wallet "Ethereum" address is a standard EVM address. In the app:
**Trust Wallet → Ethereum → Receive** (or tap **Copy**). That `0x…` string is
what you pass to `-wallet`. Sharing it only lets people *see* the balance, which
is already public on‑chain.

---

## Requirements

- Go 1.23+ (developed on 1.25).
- An Ethereum RPC endpoint. Any of:
  - A hosted provider: **Alchemy**, **Infura**, **QuickNode**, etc. (free tiers work).
  - A public endpoint, e.g. `https://ethereum-rpc.publicnode.com` (fine for testing,
    rate‑limited; don't depend on it in production).
  - Your own node (geth/erigon/nethermind) or a local `anvil`/`hardhat` devnet.

> **Tip:** provide a `wss://` (WebSocket) URL to get instant push updates on every
> new block. With only `http(s)://`, the monitor falls back to polling.

---

## Quick start

```bash
# build
go build -o bin/walletmon ./cmd/walletmon

# monitor an address on mainnet via a public node
ETH_RPC_URLS="https://ethereum-rpc.publicnode.com" \
  bin/walletmon -wallet 0xYOUR_TRUST_WALLET_ADDRESS
```

With a WebSocket provider and a couple of tokens (USDT, USDC):

```bash
ETH_RPC_URLS="wss://eth-mainnet.g.alchemy.com/v2/YOUR_KEY" \
  bin/walletmon \
    -wallet 0xYOUR_TRUST_WALLET_ADDRESS \
    -tokens 0xdAC17F958D2ee523a2206206994597C13D831ec7:USDT,0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48:USDC
```

Failover across multiple endpoints (put the `wss://` first for push):

```bash
ETH_RPC_URLS="wss://eth-mainnet.g.alchemy.com/v2/KEY,https://mainnet.infura.io/v3/KEY,https://ethereum-rpc.publicnode.com" \
  bin/walletmon -wallet 0xYOUR_TRUST_WALLET_ADDRESS
```

Sample output:

```
level=INFO msg="monitoring started" chain_id=1 wallet=0x… tokens=2 state_file=walletmon-state.json
level=INFO msg="LIVE balance" asset=ETH block=20010101 balance=12.3456 status=initial
level=INFO msg="CONFIRMED balance baseline" asset=ETH finalized_block=20010069 balance=12.3456 status=finalized
level=INFO msg="LIVE balance changed" asset=ETH block=20010102 balance=12.8456 delta=+0.5 status=unconfirmed
level=INFO msg="CONFIRMED balance changed" asset=ETH finalized_block=20010101 balance=12.8456 delta=+0.5 status=finalized
```

---

## Configuration

Every option can be set by CLI flag or environment variable. **The flag wins**
if both are set; otherwise the env var is used; otherwise the built‑in default.

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `-rpc` | `ETH_RPC_URLS` (or `ETH_RPC_URL`) | `http://127.0.0.1:8545` | Comma‑separated RPC URLs. Put `ws://`/`wss://` first for push updates. |
| `-wallet` | `MONITOR_WALLET` | — (**required**) | The `0x…` address to watch. |
| `-tokens` | `MONITOR_TOKENS` | none | Comma‑separated ERC‑20s as `0xADDR:SYMBOL`. |
| `-state` | `WALLETMON_STATE` | `walletmon-state.json` | Path to the persistent state file. |
| `-poll` | `WALLETMON_POLL` | `12s` | Catch‑up poll interval (also the primary driver without WebSocket). |
| `-confirmations` | `WALLETMON_CONFIRMATIONS` | `64` | Confirmation depth used only when the node lacks the `finalized` tag. |
| `-stale` | `WALLETMON_STALE` | `60s` | Warn if the chain head is older than this (node stuck / not syncing). |

Secrets in RPC URLs (API keys) are redacted in logs.

---

## How it stays correct and resilient

- **Multi‑endpoint failover** with retry and exponential backoff + jitter.
- **WebSocket new‑head subscription** with auto‑reconnect, **plus** a slow
  catch‑up poller as a safety net — it never relies on push alone.
- **Block‑pinned reads:** ETH and every token balance in one report are read at
  the *same* block, so amounts can't drift relative to each other.
- **`finalized` tag** auto‑detection, with a confirmation‑depth fallback for
  nodes that don't support it (e.g. `anvil`).
- **Crash‑safe state:** written atomically (temp file + `fsync` + `rename`).
- **Graceful shutdown** on `SIGINT`/`SIGTERM`, persisting a final baseline.
- **Exact arithmetic:** Wei→decimal formatting uses integer math only — no
  float precision loss, even for max‑`uint256` values.

---

## Run it as a service (systemd)

```ini
# /etc/systemd/system/walletmon.service
[Unit]
Description=Ethereum wallet balance monitor
After=network-online.target
Wants=network-online.target

[Service]
Environment=ETH_RPC_URLS=wss://eth-mainnet.g.alchemy.com/v2/YOUR_KEY
Environment=MONITOR_WALLET=0xYOUR_TRUST_WALLET_ADDRESS
Environment=MONITOR_TOKENS=0xdAC17F958D2ee523a2206206994597C13D831ec7:USDT
Environment=WALLETMON_STATE=/var/lib/walletmon/state.json
ExecStart=/usr/local/bin/walletmon
Restart=on-failure
RestartSec=5
DynamicUser=yes
StateDirectory=walletmon

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now walletmon
journalctl -u walletmon -f
```

## Run it with Docker

```bash
docker build -t walletmon .
docker run --rm \
  -e ETH_RPC_URLS="wss://eth-mainnet.g.alchemy.com/v2/YOUR_KEY" \
  -e MONITOR_WALLET="0xYOUR_TRUST_WALLET_ADDRESS" \
  -v "$PWD/data:/data" -e WALLETMON_STATE=/data/state.json \
  walletmon
```

---

## Development

```bash
make build   # compile to bin/walletmon
make test    # run unit tests
make vet     # go vet + gofmt check
make run     # run against a local anvil at 127.0.0.1:8545
```

### Try it locally with anvil (no real funds, instant blocks)

```bash
anvil                          # terminal 1: a local devnet on :8545
bin/walletmon \                # terminal 2
  -wallet 0x70997970C51812dc3A010C7d01b50e0d17dc79C8
# then send some ETH to that address and watch the LIVE/CONFIRMED lines appear
```

---

## Layout

```
cmd/walletmon/
  main.go       orchestration: config, run loop, LIVE vs CONFIRMED reporting
  pool.go       resilient multi-endpoint RPC pool (failover, retry, backoff)
  erc20.go      minimal ERC-20 reads (balanceOf, decimals)
  snapshot.go   block-pinned ETH + token balance snapshot
  state.go      crash-safe persistence of the confirmed baseline
  format.go     exact Wei->decimal formatting
```
