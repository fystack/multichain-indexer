package indexer

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fystack/multichain-indexer/internal/rpc/sui"
	v2 "github.com/fystack/multichain-indexer/internal/rpc/sui/rpc/v2"
	"github.com/fystack/multichain-indexer/pkg/common/config"
	"github.com/fystack/multichain-indexer/pkg/common/constant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func strPtr(v string) *string                                      { return &v }
func txKindPtr(v v2.TransactionKind_Kind) *v2.TransactionKind_Kind { return &v }

func TestIsSuiNativeCoinType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		coinType string
		want     bool
	}{
		{
			name:     "canonical short address",
			coinType: "0x2::sui::SUI",
			want:     true,
		},
		{
			name:     "canonical full address",
			coinType: "0x0000000000000000000000000000000000000000000000000000000000000002::sui::SUI",
			want:     true,
		},
		{
			name:     "lowercase struct name",
			coinType: "0x2::sui::sui",
			want:     true,
		},
		{
			name:     "other coin parameterised by SUI",
			coinType: "0xe711::fake::FAKE<0x2::sui::SUI>",
			want:     false,
		},
		{
			name:     "non-native coin",
			coinType: "0x2::usdc::USDC",
			want:     false,
		},
		{
			name:     "empty",
			coinType: "",
			want:     false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, isSuiNativeCoinType(tc.coinType))
		})
	}
}

func TestConvertTransactionClassifiesNativeSuiTransfer(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{
		cfg: config.ChainConfig{InternalCode: "sui_testnet"},
	}

	from := "0xbd97a67763c8101771308f5a91311c2d826189cc471332d8a6cc5001c00946ee"
	to := "0x476268833af5d2280a1f31bc4a2787cbb37b71f89cb9cbee6662c44fa3091838"

	execTx := &v2.ExecutedTransaction{
		Digest:  strPtr("GMaQqzDioYJHQFseziR6xvWvAvuKaoPUWz3hCrXKhBYs"),
		Effects: suiSucceeded(),
		Transaction: &v2.Transaction{
			Sender: &from,
		},
		BalanceChanges: []*v2.BalanceChange{
			{
				Address:  &to,
				CoinType: strPtr("0x0000000000000000000000000000000000000000000000000000000000000002::sui::SUI"),
				Amount:   strPtr("125000000"),
			},
			{
				Address:  &from,
				CoinType: strPtr("0x2::sui::SUI"),
				Amount:   strPtr("-126997880"),
			},
		},
	}

	tx := s.convertTransaction(execTx, 304566255, 1772704618)
	require.Equal(t, constant.TxTypeNativeTransfer, tx.Type)
	require.Equal(t, "125000000", tx.Amount)
	require.Equal(t, "0x2::sui::SUI", tx.AssetAddress)
	require.Equal(t, to, tx.ToAddress)
}

func TestConvertTransactionClassifiesTokenTransfer(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{
		cfg: config.ChainConfig{InternalCode: "sui_testnet"},
	}

	from := "0xsender"
	to := "0xreceiver"

	execTx := &v2.ExecutedTransaction{
		Digest:  strPtr("digest"),
		Effects: suiSucceeded(),
		Transaction: &v2.Transaction{
			Sender: &from,
		},
		BalanceChanges: []*v2.BalanceChange{
			{
				Address:  &to,
				CoinType: strPtr("0x2::usdc::USDC"),
				Amount:   strPtr("500"),
			},
		},
	}

	tx := s.convertTransaction(execTx, 1, 1)
	require.Equal(t, constant.TxTypeTokenTransfer, tx.Type)
	require.Equal(t, "500", tx.Amount)
	require.Equal(t, "0x2::usdc::USDC", tx.AssetAddress)
}

func TestConvertTransactionsEmitsAllPositiveBalanceChanges(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{
		cfg: config.ChainConfig{InternalCode: "sui_mainnet"},
	}

	sender := "0xsender"
	r1 := "0xreceiver1"
	r2 := "0xreceiver2"

	execTx := &v2.ExecutedTransaction{
		Digest:  strPtr("multi-transfer"),
		Effects: suiSucceeded(),
		Transaction: &v2.Transaction{
			Sender: &sender,
		},
		BalanceChanges: []*v2.BalanceChange{
			{Address: &sender, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("-300")},
			{Address: &r1, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("100")},
			{Address: &r2, CoinType: strPtr("0x2::usdc::USDC"), Amount: strPtr("200")},
		},
	}

	txs := s.convertTransactions(execTx, 1, 1)
	require.Len(t, txs, 2)

	got := map[string]constant.TxType{}
	for _, tx := range txs {
		got[tx.ToAddress] = tx.Type
	}

	require.Equal(t, constant.TxTypeNativeTransfer, got[r1])
	require.Equal(t, constant.TxTypeTokenTransfer, got[r2])
}

func TestConvertTransactionsEmitsSameTokenMultiSend(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{
		cfg: config.ChainConfig{InternalCode: "sui_mainnet"},
	}

	sender := "0xsender"
	r1 := "0xreceiver1"
	r2 := "0xreceiver2"

	execTx := &v2.ExecutedTransaction{
		Digest:  strPtr("same-token-multi-send"),
		Effects: suiSucceeded(),
		Transaction: &v2.Transaction{
			Sender: &sender,
		},
		BalanceChanges: []*v2.BalanceChange{
			{Address: &sender, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("-1000")},
			{Address: &r1, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("600")},
			{Address: &r2, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("400")},
		},
	}

	txs := s.convertTransactions(execTx, 1, 1)
	require.Len(t, txs, 2)

	got := map[string]string{}
	for _, tx := range txs {
		got[tx.ToAddress] = tx.Amount
		require.Equal(t, constant.TxTypeNativeTransfer, tx.Type)
		require.Equal(t, "0x2::sui::SUI", tx.AssetAddress)
		require.Equal(t, sender, tx.FromAddress)
		require.NotEmpty(t, tx.TransferIndex)
	}

	require.Equal(t, "600", got[r1])
	require.Equal(t, "400", got[r2])
}

func TestConvertTransactionsInfersSenderFromBalanceChangesForSponsoredTransfer(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{
		cfg: config.ChainConfig{InternalCode: "sui_mainnet"},
	}

	sponsor := "0xsponsor"
	actualSender := "0xactualsender"
	receiver := "0xreceiver"

	execTx := &v2.ExecutedTransaction{
		Digest:  strPtr("sponsored-transfer"),
		Effects: suiSucceeded(),
		Transaction: &v2.Transaction{
			Sender: &sponsor,
		},
		BalanceChanges: []*v2.BalanceChange{
			{Address: &sponsor, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("-10")},
			{Address: &actualSender, CoinType: strPtr("0x2::usdc::USDC"), Amount: strPtr("-500")},
			{Address: &receiver, CoinType: strPtr("0x2::usdc::USDC"), Amount: strPtr("500")},
		},
	}

	txs := s.convertTransactions(execTx, 1, 1)
	require.Len(t, txs, 1)
	require.Equal(t, actualSender, txs[0].FromAddress)
	require.Equal(t, receiver, txs[0].ToAddress)
	require.Equal(t, "500", txs[0].Amount)
	require.Equal(t, constant.TxTypeTokenTransfer, txs[0].Type)
}

func TestConvertTransactionsKeepsMintToSenderBalanceChange(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{
		cfg: config.ChainConfig{InternalCode: "sui_mainnet"},
	}

	sender := "0xsender"

	execTx := &v2.ExecutedTransaction{
		Digest:  strPtr("mint-to-sender"),
		Effects: suiSucceeded(),
		Transaction: &v2.Transaction{
			Sender: &sender,
		},
		BalanceChanges: []*v2.BalanceChange{
			{Address: &sender, CoinType: strPtr("0x2::custom::COIN"), Amount: strPtr("700")},
		},
	}

	txs := s.convertTransactions(execTx, 1, 1)
	require.Len(t, txs, 1)
	require.Equal(t, sender, txs[0].ToAddress)
	require.Equal(t, sender, txs[0].FromAddress)
	require.Equal(t, "700", txs[0].Amount)
	require.Equal(t, constant.TxTypeTokenTransfer, txs[0].Type)
}

func TestConvertTransactionsCreditsOnlyBalanceChanges(t *testing.T) {
	t.Parallel()

	const usdc = "0xdba34672e30cb065b1f93e3ab55318768fd6fef66c15942c9f7cb846e2f900e7::usdc::USDC"
	sender, other := "0xa77ac", "0xbeef"

	event := func(eventType string, data map[string]any) *v2.Event {
		v, err := structpb.NewValue(data)
		require.NoError(t, err)
		return &v2.Event{EventType: &eventType, Json: v}
	}
	moveCall := func(pkg, module, function string) *v2.Command {
		return &v2.Command{Command: &v2.Command_MoveCall{MoveCall: &v2.MoveCall{Package: &pkg, Module: &module, Function: &function}}}
	}

	s := &SuiIndexer{cfg: config.ChainConfig{InternalCode: "sui_mainnet"}}
	execTx := &v2.ExecutedTransaction{
		Digest:  strPtr("events-and-calls"),
		Effects: suiSucceeded(),
		Transaction: &v2.Transaction{
			Sender: &sender,
			Kind: &v2.TransactionKind{
				Kind: txKindPtr(v2.TransactionKind_PROGRAMMABLE_TRANSACTION),
				Data: &v2.TransactionKind_ProgrammableTransaction{ProgrammableTransaction: &v2.ProgrammableTransaction{
					Commands: []*v2.Command{moveCall("0xe711", "pool", "swap"), moveCall("0x3", "sui_system", "request_withdraw_stake")},
				}},
			},
		},
		Events: &v2.TransactionEvents{Events: []*v2.Event{
			event("0xe711::x::TransferEvil", map[string]any{"to": other, "amount": "1000", "coinType": usdc}),
			event("0xe711::validator::StakingRequestEvent", map[string]any{"validator_address": other, "amount": "777"}),
			event("0xe711::validator::UnstakeEvent", map[string]any{"amount": "777"}),
			event("0xe711::x::SwapEvent", map[string]any{"amount": "1000", "coinType": usdc}),
		}},
	}
	require.Empty(t, s.convertTransactions(execTx, 1, 1))

	execTx.BalanceChanges = []*v2.BalanceChange{{Address: &other, CoinType: strPtr(usdc), Amount: strPtr("42")}}
	txs := s.convertTransactions(execTx, 1, 1)
	require.Len(t, txs, 1)
	assert.Equal(t, other, txs[0].ToAddress)
	assert.Equal(t, "42", txs[0].Amount)
	assert.Equal(t, usdc, txs[0].AssetAddress)
	assert.Equal(t, "balance:0", txs[0].TransferIndex)
}

func TestConvertTransactionsIgnoresFailedTransaction(t *testing.T) {
	t.Parallel()

	sender, failed := "0xsender", false
	s := &SuiIndexer{cfg: config.ChainConfig{InternalCode: "sui_mainnet"}}
	execTx := &v2.ExecutedTransaction{
		Digest:         strPtr("failed"),
		Transaction:    &v2.Transaction{Sender: &sender},
		Effects:        &v2.TransactionEffects{Status: &v2.ExecutionStatus{Success: &failed}},
		BalanceChanges: []*v2.BalanceChange{{Address: &sender, CoinType: strPtr(suiNativeCoinType), Amount: strPtr("5")}},
	}

	require.Empty(t, s.convertTransactions(execTx, 1, 1))
}

func TestConvertTransactionsIgnoresSystemEpochTransactions(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{
		cfg: config.ChainConfig{InternalCode: "sui_mainnet"},
	}

	systemSender := "0x0000000000000000000000000000000000000000000000000000000000000000"

	execTx := &v2.ExecutedTransaction{
		Digest:  strPtr("system-epoch-digest"),
		Effects: suiSucceeded(),
		Transaction: &v2.Transaction{
			Sender: &systemSender,
		},
		BalanceChanges: []*v2.BalanceChange{
			{Address: &systemSender, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("-1")},
		},
	}

	require.Nil(t, s.convertTransactions(execTx, 1, 1))
}

func TestConvertCheckpointSetsBlockHashOnTransactions(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{
		cfg: config.ChainConfig{InternalCode: "sui_mainnet"},
	}

	seq := uint64(42)
	digest := "checkpoint-digest"
	prevDigest := "prev-digest"
	sender := "0xsender"
	receiver := "0xreceiver"

	cp := &sui.Checkpoint{
		Checkpoint: &v2.Checkpoint{
			SequenceNumber: &seq,
			Digest:         &digest,
			Summary: &v2.CheckpointSummary{
				PreviousDigest: &prevDigest,
				Timestamp:      &timestamppb.Timestamp{Seconds: 1710000000},
			},
			Transactions: []*v2.ExecutedTransaction{
				{
					Digest:  strPtr("tx-digest"),
					Effects: suiSucceeded(),
					Transaction: &v2.Transaction{
						Sender: &sender,
					},
					BalanceChanges: []*v2.BalanceChange{
						{Address: &sender, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("-10")},
						{Address: &receiver, CoinType: strPtr("0x2::sui::SUI"), Amount: strPtr("10")},
					},
				},
			},
		},
	}

	block, err := s.convertCheckpoint(cp)
	require.NoError(t, err)
	require.Len(t, block.Transactions, 1)
	require.Equal(t, digest, block.Transactions[0].BlockHash)
}

func TestConvertCheckpointRejectsTransactionWithoutStatus(t *testing.T) {
	t.Parallel()

	s := &SuiIndexer{cfg: config.ChainConfig{InternalCode: "sui_mainnet"}}
	for name, effects := range map[string]*v2.TransactionEffects{
		"no effects": nil,
		"no status":  {},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.convertCheckpoint(&sui.Checkpoint{Checkpoint: &v2.Checkpoint{
				Transactions: []*v2.ExecutedTransaction{{Digest: strPtr("unknown"), Effects: effects}},
			}})
			require.ErrorContains(t, err, "tx unknown has no status")
		})
	}
}

func suiSucceeded() *v2.TransactionEffects {
	success := true
	return &v2.TransactionEffects{Status: &v2.ExecutionStatus{Success: &success}}
}

func TestSuiMainnetFetchAndParseTransactions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	rpcURL := "fullnode.mainnet.sui.io:443"

	testCases := []struct {
		name   string
		digest string
		want   constant.TxType
	}{
		{
			name:   "native transfer",
			digest: strings.TrimSpace("6uz8Evkkg5bzGC1P7omvzCdBwFSzeL6jHs7yTH1rgmWa"),
			want:   constant.TxTypeNativeTransfer,
		},
		{
			name:   "token transfer",
			digest: strings.TrimSpace("EWUh7soPhZk7sBCJQXZHn7fBkbk4gHPsePSKkHu9TBd6"),
			want:   constant.TxTypeTokenTransfer,
		},
		{
			name:   "swap movement",
			digest: strings.TrimSpace("9ygJwFE8zJ6jS6Qj2v4cDhZBzAtFP9t6aa1b89NeQ8vB"),
		},
		{
			name:   "stake movement",
			digest: strings.TrimSpace("7Nno5YH6oM2azMKkBoxAnKz1bVxPknUaUfz4saz8kiP6"),
		},
		{
			name:   "unstake movement",
			digest: strings.TrimSpace("Eu27uF1FMZRuKZnEaQrUUFQYApVeUmkELbU2s4gZJ9af"),
		},
	}

	enabled := false
	for _, tc := range testCases {
		if tc.digest != "" {
			enabled = true
			break
		}
	}
	if !enabled {
		t.Skip("hardcoded real mainnet test cases are empty")
	}

	client := sui.NewSuiClient(rpcURL)
	idx := &SuiIndexer{cfg: config.ChainConfig{InternalCode: "sui_mainnet"}}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			tx, err := client.GetTransaction(ctx, tc.digest)
			require.NoError(t, err, "should fetch real mainnet tx for digest %s", tc.digest)
			require.NotNil(t, tx)

			blockNumber := tx.GetCheckpoint()
			ts := uint64(0)
			if tx.GetTimestamp() != nil {
				ts = uint64(tx.GetTimestamp().Seconds)
			}

			parsed := idx.convertTransactions(tx.ExecutedTransaction, blockNumber, ts)
			require.NotEmpty(t, parsed, "should classify at least one semantic event from mainnet tx")

			if tc.want != "" {
				found := false
				for _, item := range parsed {
					if item.Type == tc.want {
						found = true
						break
					}
				}
				require.True(t, found, "expected tx type %s in parsed outputs", tc.want)
			}

			for _, item := range parsed {
				require.Contains(t, []constant.TxType{constant.TxTypeNativeTransfer, constant.TxTypeTokenTransfer}, item.Type)
				require.NotEmpty(t, item.Type)
				require.NotEmpty(t, item.TxHash)
				require.NotEmpty(t, item.FromAddress)
				require.NotEmpty(t, item.ToAddress)
			}
		})
	}
}
