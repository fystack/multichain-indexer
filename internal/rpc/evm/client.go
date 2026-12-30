package evm

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/fystack/multichain-indexer/internal/rpc"
	"github.com/fystack/multichain-indexer/pkg/common/logger"
	"github.com/fystack/multichain-indexer/pkg/common/utils"
	"github.com/fystack/multichain-indexer/pkg/ratelimiter"
)

type Client struct {
	*rpc.BaseClient
}

func NewEthereumClient(
	url string,
	auth *rpc.AuthConfig,
	timeout time.Duration,
	rateLimiter *ratelimiter.PooledRateLimiter,
) *Client {
	return &Client{
		BaseClient: rpc.NewBaseClient(
			url,
			rpc.NetworkEVM,
			rpc.ClientTypeRPC,
			auth,
			timeout,
			rateLimiter,
		),
	}
}

// GetBlockNumber returns the current block number
func (c *Client) GetBlockNumber(ctx context.Context) (uint64, error) {
	resp, err := c.CallRPC(ctx, "eth_blockNumber", nil)
	if err != nil {
		return 0, fmt.Errorf("eth_blockNumber failed: %w", err)
	}

	var blockHex string
	if err := json.Unmarshal(resp.Result, &blockHex); err != nil {
		return 0, fmt.Errorf("failed to unmarshal block number: %w", err)
	}

	blockHex = strings.TrimPrefix(blockHex, "0x")
	blockNum, err := strconv.ParseUint(blockHex, 16, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse block number: %w", err)
	}

	return blockNum, nil
}

// GetLatestBlockTimestamp decodes only the timestamp: hash-only transactions don't fit Block.Transactions.
func (c *Client) GetLatestBlockTimestamp(ctx context.Context) (uint64, error) {
	resp, err := c.CallRPC(ctx, "eth_getBlockByNumber", []any{"latest", false})
	if err != nil {
		return 0, fmt.Errorf("eth_getBlockByNumber failed: %w", err)
	}

	var header *struct {
		Timestamp string `json:"timestamp"`
	}
	if err := json.Unmarshal(resp.Result, &header); err != nil {
		return 0, fmt.Errorf("failed to unmarshal latest block: %w", err)
	}
	if header == nil {
		return 0, fmt.Errorf("latest block not found")
	}

	ts, err := utils.ParseHexUint64(header.Timestamp)
	if err != nil {
		return 0, fmt.Errorf("failed to parse block timestamp %q: %w", header.Timestamp, err)
	}
	return ts, nil
}

func (c *Client) GetCode(ctx context.Context, address, block string) (string, error) {
	resp, err := c.CallRPC(ctx, "eth_getCode", []any{address, block})
	if err != nil {
		return "", fmt.Errorf("eth_getCode failed: %w", err)
	}
	var code string
	if err := json.Unmarshal(resp.Result, &code); err != nil {
		return "", fmt.Errorf("failed to unmarshal code: %w", err)
	}
	return code, nil
}

func (c *Client) GetStorageAt(ctx context.Context, address, slot, block string) (string, error) {
	resp, err := c.CallRPC(ctx, "eth_getStorageAt", []any{address, slot, block})
	if err != nil {
		return "", fmt.Errorf("eth_getStorageAt failed: %w", err)
	}
	var word string
	if err := json.Unmarshal(resp.Result, &word); err != nil {
		return "", fmt.Errorf("failed to unmarshal storage word: %w", err)
	}
	return word, nil
}

func (c *Client) GetBalance(ctx context.Context, address, block string) (*big.Int, error) {
	resp, err := c.CallRPC(ctx, "eth_getBalance", []any{address, block})
	if err != nil {
		return nil, fmt.Errorf("eth_getBalance failed: %w", err)
	}
	var balance string
	if err := json.Unmarshal(resp.Result, &balance); err != nil {
		return nil, fmt.Errorf("failed to unmarshal balance: %w", err)
	}
	if balance == "" {
		return nil, fmt.Errorf("eth_getBalance returned no balance for %s", address)
	}
	return utils.ParseHexBigInt(balance)
}

// GetBlockByNumber returns a block with full transaction data
func (c *Client) GetBlockByNumber(
	ctx context.Context,
	blockNumber string,
	detail bool,
) (*Block, error) {
	if blockNumber == "" {
		blockNumber = "latest"
	}

	resp, err := c.CallRPC(ctx, "eth_getBlockByNumber", []any{blockNumber, detail})
	if err != nil {
		return nil, fmt.Errorf("eth_getBlockByNumber failed: %w", err)
	}

	var block Block
	if err := json.Unmarshal(resp.Result, &block); err != nil {
		return nil, fmt.Errorf("failed to unmarshal block: %w", err)
	}

	return &block, nil
}

// BatchGetBlocksByNumber gets multiple blocks efficiently
func (c *Client) BatchGetBlocksByNumber(
	ctx context.Context,
	blockNumbers []uint64,
	fullTxs bool,
) (map[uint64]*Block, error) {
	results := make(map[uint64]*Block)
	if len(blockNumbers) == 0 {
		return results, nil
	}

	ids := c.NextRequestIDs(len(blockNumbers))
	requests := make([]*rpc.RPCRequest, 0, len(blockNumbers))
	idToBlockNum := make(map[int64]uint64, len(blockNumbers))

	for i, n := range blockNumbers {
		hexNum := fmt.Sprintf("0x%x", n)
		id := ids[i]
		requests = append(requests, &rpc.RPCRequest{
			ID:      id,
			JSONRPC: "2.0",
			Method:  "eth_getBlockByNumber",
			Params:  []any{hexNum, fullTxs},
		})
		idToBlockNum[id] = n
	}

	rpcResponses, err := c.DoBatch(ctx, requests)
	if err != nil {
		return nil, fmt.Errorf("failed to post batch request: %w", err)
	}

	var batchErrs []string
	for _, r := range rpcResponses {
		if r.Error != nil {
			batchErrs = append(batchErrs, r.Error.Error())
			continue
		}
		if len(r.Result) == 0 || string(r.Result) == "null" {
			continue
		}

		id, ok := r.IDInt64()
		if !ok {
			continue
		}
		blockNum, ok := idToBlockNum[id]
		if !ok {
			continue
		}

		var block Block
		if err := json.Unmarshal(r.Result, &block); err != nil {
			batchErrs = append(batchErrs, fmt.Sprintf("block %d: unmarshal failed: %v", blockNum, err))
			continue
		}
		results[blockNum] = &block
	}

	if len(batchErrs) > 0 {
		return results, fmt.Errorf("batch get blocks failed (%d errors): %s", len(batchErrs), batchErrs[0])
	}

	return results, nil
}

// DebugTraceTransaction calls debug_traceTransaction with callTracer to get the full call tree.
func (c *Client) DebugTraceTransaction(ctx context.Context, txHash string) (*CallTrace, error) {
	tracerOpts := map[string]interface{}{
		"tracer": "callTracer",
		"tracerConfig": map[string]interface{}{
			"onlyTopCall": false,
		},
	}
	resp, err := c.CallRPC(ctx, "debug_traceTransaction", []any{txHash, tracerOpts})
	if err != nil {
		return nil, fmt.Errorf("debug_traceTransaction failed: %w", err)
	}
	var trace CallTrace
	if err := json.Unmarshal(resp.Result, &trace); err != nil {
		return nil, fmt.Errorf("failed to unmarshal trace: %w", err)
	}
	return &trace, nil
}

// FilterLogs queries event logs matching the filter criteria
func (c *Client) FilterLogs(ctx context.Context, query FilterQuery) ([]Log, error) {
	params := map[string]any{
		"fromBlock": query.FromBlock,
		"toBlock":   query.ToBlock,
	}

	if len(query.Addresses) > 0 {
		params["address"] = query.Addresses
	}

	if len(query.Topics) > 0 {
		params["topics"] = query.Topics
	}

	var logs []Log
	req := &rpc.RPCRequest{
		ID:      c.NextRequestIDs(1)[0],
		JSONRPC: "2.0",
		Method:  "eth_getLogs",
		Params:  []any{params},
	}

	responses, err := c.DoBatch(ctx, []*rpc.RPCRequest{req})
	if err != nil {
		return nil, fmt.Errorf("failed to filter logs: %w", err)
	}

	if len(responses) == 0 {
		return logs, nil
	}

	resp := responses[0]
	if resp.Error != nil {
		return nil, fmt.Errorf("rpc error: %s", resp.Error.Error())
	}

	if err := json.Unmarshal(resp.Result, &logs); err != nil {
		return nil, fmt.Errorf("unmarshal logs failed: %w", err)
	}

	return logs, nil
}

// BatchGetTransactionReceipts gets multiple transaction receipts for gas fee calculation
func (c *Client) BatchGetTransactionReceipts(
	ctx context.Context,
	txHashes []string,
) (map[string]*TxnReceipt, error) {
	results := make(map[string]*TxnReceipt)
	if len(txHashes) == 0 {
		return results, nil
	}

	// Generate unique IDs
	ids := c.NextRequestIDs(len(txHashes))
	requests := make([]*rpc.RPCRequest, 0, len(txHashes))
	idToHash := make(map[int64]string, len(txHashes))

	for i, h := range txHashes {
		id := ids[i]
		requests = append(requests, &rpc.RPCRequest{
			ID:      id,
			JSONRPC: "2.0",
			Method:  "eth_getTransactionReceipt",
			Params:  []any{h},
		})
		idToHash[id] = h
	}

	// Send batch request
	rpcResponses, err := c.DoBatch(ctx, requests)
	if err != nil {
		return nil, fmt.Errorf("failed to post batch request: %w", err)
	}

	// Collect all sub-errors
	var batchErrs []string
	for _, r := range rpcResponses {
		if r.Error != nil {
			batchErrs = append(batchErrs, r.Error.Error())
			continue
		}

		id, ok := r.IDInt64()
		if !ok {
			continue
		}
		hash, ok := idToHash[id]
		if !ok {
			continue
		}

		if len(r.Result) == 0 || string(r.Result) == "null" {
			continue
		}

		var receipt TxnReceipt
		if err := json.Unmarshal(r.Result, &receipt); err != nil {
			batchErrs = append(batchErrs, fmt.Sprintf("%s: unmarshal failed: %v", hash, err))
			continue
		}
		results[hash] = &receipt
	}

	// Log once if there are errors
	if len(batchErrs) > 0 {
		logger.Error("batch get transaction receipts failed",
			"count", len(batchErrs),
			"provider_url", c.GetURL(),
			"errors", strings.Join(batchErrs, " | "),
		)
		// Optionally return the combined error
		return results, fmt.Errorf("batch get receipts failed (%d errors): %s",
			len(batchErrs), batchErrs[0])
	}

	return results, nil
}
