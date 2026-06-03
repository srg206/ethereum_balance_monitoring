package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"math/rand"
	"net/url"
	"strings"
	"sync"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

// Pool is a small, resilient wrapper around one or more Ethereum RPC endpoints.
//
// Design goals (the "production" part):
//   - Failover: every read call is tried against the current endpoint and, on
//     error, rotated to the next one.
//   - Retry with exponential backoff + jitter, bounded by the parent context.
//   - Per-call timeouts so a single slow node can never wedge the monitor.
//   - A dedicated WebSocket client (if any ws:// / wss:// URL is supplied) used
//     only for new-head subscriptions.
//
// All methods are safe for concurrent use, though the monitor drives it from a
// single goroutine.
type Pool struct {
	log         *slog.Logger
	clients     []*namedClient
	ws          *ethclient.Client // first ws endpoint, used for subscriptions
	callTimeout time.Duration

	mu  sync.Mutex
	idx int // index of the currently preferred endpoint
}

type namedClient struct {
	url  string
	isWS bool
	c    *ethclient.Client
}

const (
	dialTimeout        = 15 * time.Second
	defaultCallTimeout = 15 * time.Second
	backoffBase        = 200 * time.Millisecond
	backoffMax         = 5 * time.Second
)

// NewPool dials every URL and returns a pool over the ones that came up. It is
// an error only if none of them connect. WebSocket URLs are additionally kept
// aside for new-head subscriptions.
func NewPool(ctx context.Context, log *slog.Logger, urls []string) (*Pool, error) {
	p := &Pool{log: log, callTimeout: defaultCallTimeout}

	for _, u := range urls {
		dctx, cancel := context.WithTimeout(ctx, dialTimeout)
		c, err := ethclient.DialContext(dctx, u)
		cancel()
		if err != nil {
			log.Warn("dial endpoint failed, skipping", "url", redactURL(u), "err", err)
			continue
		}
		isWS := strings.HasPrefix(u, "ws://") || strings.HasPrefix(u, "wss://")
		p.clients = append(p.clients, &namedClient{url: u, isWS: isWS, c: c})
		if isWS && p.ws == nil {
			p.ws = c
		}
		log.Info("connected RPC endpoint", "url", redactURL(u), "websocket", isWS)
	}

	if len(p.clients) == 0 {
		return nil, errors.New("no usable RPC endpoints (all dials failed)")
	}
	return p, nil
}

// Close releases every underlying client.
func (p *Pool) Close() {
	for _, nc := range p.clients {
		nc.c.Close()
	}
}

// do runs fn against the current endpoint with a per-call timeout, retrying on
// failure across endpoints with exponential backoff. It stops early if the
// parent context is cancelled.
func (p *Pool) do(ctx context.Context, op string, fn func(context.Context, *ethclient.Client) error) error {
	maxAttempts := len(p.clients) * 2
	if maxAttempts < 3 {
		maxAttempts = 3
	}

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		nc := p.current()
		cctx, cancel := context.WithTimeout(ctx, p.callTimeout)
		err := fn(cctx, nc.c)
		cancel()
		if err == nil {
			return nil
		}
		// A cancelled parent context is a shutdown, not an endpoint fault.
		if ctx.Err() != nil {
			return ctx.Err()
		}

		lastErr = err
		p.log.Debug("rpc call failed, rotating endpoint",
			"op", op, "url", redactURL(nc.url), "attempt", attempt+1, "err", err)
		p.rotate()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoffFor(attempt)):
		}
	}
	return fmt.Errorf("%s: failed after %d attempts: %w", op, maxAttempts, lastErr)
}

func (p *Pool) current() *namedClient {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.clients[p.idx%len(p.clients)]
}

func (p *Pool) rotate() {
	p.mu.Lock()
	p.idx = (p.idx + 1) % len(p.clients)
	p.mu.Unlock()
}

// ChainID returns the network's chain id.
func (p *Pool) ChainID(ctx context.Context) (*big.Int, error) {
	var out *big.Int
	err := p.do(ctx, "ChainID", func(ctx context.Context, c *ethclient.Client) error {
		v, err := c.ChainID(ctx)
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	return out, err
}

// BlockByNumber returns the full block (including transactions) at number.
// A nil number means "latest".
func (p *Pool) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	var out *types.Block
	err := p.do(ctx, "BlockByNumber", func(ctx context.Context, c *ethclient.Client) error {
		b, err := c.BlockByNumber(ctx, number)
		if err != nil {
			return err
		}
		out = b
		return nil
	})
	return out, err
}

// HeaderByNumber returns the header at the given block number. A nil number
// means "latest"; negative sentinel values (e.g. rpc.FinalizedBlockNumber) are
// resolved to their tags by the underlying client.
func (p *Pool) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	var out *types.Header
	err := p.do(ctx, "HeaderByNumber", func(ctx context.Context, c *ethclient.Client) error {
		h, err := c.HeaderByNumber(ctx, number)
		if err != nil {
			return err
		}
		out = h
		return nil
	})
	return out, err
}

// BalanceAt returns the wei balance of account at the given block.
func (p *Pool) BalanceAt(ctx context.Context, account common.Address, block *big.Int) (*big.Int, error) {
	var out *big.Int
	err := p.do(ctx, "BalanceAt", func(ctx context.Context, c *ethclient.Client) error {
		v, err := c.BalanceAt(ctx, account, block)
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	return out, err
}

// CallContract performs an eth_call against the given block.
func (p *Pool) CallContract(ctx context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	var out []byte
	err := p.do(ctx, "CallContract", func(ctx context.Context, c *ethclient.Client) error {
		v, err := c.CallContract(ctx, msg, block)
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	return out, err
}

// SubscribeNewHead subscribes to new chain heads over WebSocket.
//
// The bool reports whether a WebSocket endpoint is configured at all: callers
// use it to decide between push mode and pure polling. When no ws endpoint
// exists it returns (nil, false, nil); when one exists but the subscribe call
// fails it returns (nil, true, err).
func (p *Pool) SubscribeNewHead(ctx context.Context, ch chan<- *types.Header) (ethereum.Subscription, bool, error) {
	if p.ws == nil {
		return nil, false, nil
	}
	sub, err := p.ws.SubscribeNewHead(ctx, ch)
	if err != nil {
		return nil, true, err
	}
	return sub, true, nil
}

// backoffFor returns an exponentially growing delay with ±25% jitter, capped at
// backoffMax. Jitter spreads retries so multiple failing calls don't stampede.
func backoffFor(attempt int) time.Duration {
	d := backoffBase << attempt
	if d <= 0 || d > backoffMax { // <=0 guards against shift overflow
		d = backoffMax
	}
	jitter := time.Duration(rand.Int63n(int64(d)/2 + 1))
	return d*3/4 + jitter
}

// redactURL strips secrets (API keys live in the path/query/userinfo of most
// hosted providers) so endpoints can be logged safely. It builds the result by
// hand rather than via url.String() to avoid percent-encoding the mask.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "invalid-url"
	}

	s := u.Scheme + "://"
	if u.User != nil {
		s += "***@"
	}
	s += u.Host

	hasPath := u.Path != "" && u.Path != "/"
	if hasPath {
		s += "/***"
	}
	if u.RawQuery != "" {
		if hasPath {
			s += "?***"
		} else {
			s += "/?***"
		}
	}
	return s
}
