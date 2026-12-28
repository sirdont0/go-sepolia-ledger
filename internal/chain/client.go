package chain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

var ErrResponseTooLarge = errors.New("RPC response exceeds configured limit")

type Endpoint struct {
	name string
	url  string
	rpc  *rpc.Client
	eth  *ethclient.Client
}

func DialEndpoint(ctx context.Context, name, endpointURL string, timeout time.Duration, maxResponseBytes int64) (*Endpoint, error) {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		MaxConnsPerHost:       4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	client := &http.Client{
		Transport: &responseLimitTransport{next: transport, maxBytes: maxResponseBytes},
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	rpcClient, err := rpc.DialOptions(ctx, endpointURL, rpc.WithHTTPClient(client))
	if err != nil {
		return nil, fmt.Errorf("%w: connect %s", ErrUnavailable, name)
	}
	return &Endpoint{name: name, url: endpointURL, rpc: rpcClient, eth: ethclient.NewClient(rpcClient)}, nil
}

func (e *Endpoint) Close() { e.rpc.Close() }

// headerByNumber decodes the consensus header and independently compares its
// computed hash with the hash explicitly claimed by the JSON-RPC response.
// ethclient.HeaderByNumber decodes only types.Header and does not expose that
// claimed hash, so the raw response is required for this trust boundary.
func (e *Endpoint) headerByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	argument, err := rpcBlockNumberArgument(number)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := e.rpc.CallContext(ctx, &raw, "eth_getBlockByNumber", argument, false); err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		return nil, nil
	}
	var header *types.Header
	if err := json.Unmarshal(raw, &header); err != nil || header == nil {
		return nil, fmt.Errorf("%w: %s returned malformed block header", ErrIntegrity, e.name)
	}
	var response struct {
		Hash *common.Hash `json:"hash"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || response.Hash == nil {
		return nil, fmt.Errorf("%w: %s omitted the declared block hash", ErrIntegrity, e.name)
	}
	if *response.Hash != header.Hash() {
		return nil, fmt.Errorf("%w: %s declared block hash differs from the decoded header", ErrIntegrity, e.name)
	}
	return header, nil
}

func rpcBlockNumberArgument(number *big.Int) (string, error) {
	if number == nil {
		return "latest", nil
	}
	if number.Sign() < 0 {
		switch number.Int64() {
		case int64(rpc.LatestBlockNumber):
			return "latest", nil
		case int64(rpc.PendingBlockNumber):
			return "pending", nil
		case int64(rpc.FinalizedBlockNumber):
			return "finalized", nil
		case int64(rpc.SafeBlockNumber):
			return "safe", nil
		default:
			return "", fmt.Errorf("%w: unsupported negative block number", ErrIntegrity)
		}
	}
	return hexutil.EncodeBig(number), nil
}

func (e *Endpoint) Identity(ctx context.Context) (common.Hash, error) {
	chainID, err := e.eth.ChainID(ctx)
	if err != nil {
		return common.Hash{}, fmt.Errorf("%w: %s chain id", ErrUnavailable, e.name)
	}
	if chainID == nil || chainID.Cmp(sepoliaChainID) != 0 {
		return common.Hash{}, fmt.Errorf("%w: %s returned unexpected chain id", ErrIntegrity, e.name)
	}
	genesis, err := e.headerByNumber(ctx, new(big.Int))
	if err != nil {
		if errors.Is(err, ErrIntegrity) {
			return common.Hash{}, err
		}
		return common.Hash{}, fmt.Errorf("%w: %s genesis header", ErrUnavailable, e.name)
	}
	if genesis == nil || genesis.Number == nil || genesis.Number.Sign() != 0 {
		return common.Hash{}, fmt.Errorf("%w: %s returned an invalid genesis header", ErrIntegrity, e.name)
	}
	return genesis.Hash(), nil
}

type responseLimitTransport struct {
	next     http.RoundTripper
	maxBytes int64
}

func (t *responseLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil || t.maxBytes <= 0 {
		return resp, err
	}
	resp.Body = &limitedResponseBody{body: resp.Body, max: t.maxBytes}
	return resp, nil
}

type limitedResponseBody struct {
	body io.ReadCloser
	read int64
	max  int64
}

func (b *limitedResponseBody) Read(p []byte) (int, error) {
	if b.read >= b.max {
		var probe [1]byte
		n, err := b.body.Read(probe[:])
		if n > 0 {
			return 0, ErrResponseTooLarge
		}
		return 0, err
	}
	remaining := b.max - b.read
	if int64(len(p)) > remaining {
		p = p[:remaining+1]
	}
	n, err := b.body.Read(p)
	b.read += int64(n)
	if b.read > b.max {
		return 0, ErrResponseTooLarge
	}
	return n, err
}

func (b *limitedResponseBody) Close() error { return b.body.Close() }
