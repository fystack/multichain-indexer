package indexer

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/fystack/multichain-indexer/pkg/common/config"
	"github.com/fystack/multichain-indexer/pkg/common/enum"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	tonlib "github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

const (
	tonCreditWallet         = "0:1111111111111111111111111111111111111111111111111111111111111111"
	tonCreditSender         = "0:2222222222222222222222222222222222222222222222222222222222222222"
	tonCreditFakeJetton     = "0:3333333333333333333333333333333333333333333333333333333333333333"
	tonCreditMaster         = "0:4444444444444444444444444444444444444444444444444444444444444444"
	tonCreditJettonWallet   = "0:5555555555555555555555555555555555555555555555555555555555555555"
	tonCreditSenderJetton   = "0:6666666666666666666666666666666666666666666666666666666666666666"
	tonCreditOtherRecipient = "0:7777777777777777777777777777777777777777777777777777777777777777"

	tonBurnNotificationOpcodeTest uint64 = 0x7bdd97de
)

type tonCreditTx struct {
	masterSeq uint32
	tx        *tlb.Transaction
}

type tonCreditAPI struct {
	*tonAPIStub
	txs           []tonCreditTx
	walletDataErr error
}

func (a *tonCreditAPI) GetBlockTransactionsV2(_ context.Context, _ uint32, block *tonlib.BlockIDExt, _ uint32, _ *tonlib.TransactionID3) ([]tonlib.TransactionShortInfo, bool, error) {
	var out []tonlib.TransactionShortInfo
	for _, entry := range a.txs {
		if entry.masterSeq == block.SeqNo {
			out = append(out, tonlib.TransactionShortInfo{Account: entry.tx.AccountAddr, LT: entry.tx.LT, Hash: entry.tx.Hash})
		}
	}
	return out, false, nil
}

func (a *tonCreditAPI) GetTransaction(_ context.Context, _ *tonlib.BlockIDExt, _ *address.Address, lt uint64) (*tlb.Transaction, error) {
	for _, entry := range a.txs {
		if entry.tx.LT == lt {
			return entry.tx, nil
		}
	}
	return nil, errors.New("transaction not found")
}

func (a *tonCreditAPI) ResolveJettonWalletData(ctx context.Context, wallet string) (string, string, error) {
	if a.walletDataErr != nil {
		return "", "", a.walletDataErr
	}
	return a.tonAPIStub.ResolveJettonWalletData(ctx, wallet)
}

type tonCreditStore struct{ tonPubkeyStoreStub }

func (s tonCreditStore) ExistBatch(network enum.NetworkType, addresses []string) []bool {
	out := make([]bool, len(addresses))
	for i, addr := range addresses {
		out[i] = s.Exist(network, addr)
	}
	return out
}

func tonCreditTestTx(t *testing.T, lt uint64, src, dst string, amountTON uint64, body *cell.Cell, description any) *tlb.Transaction {
	t.Helper()
	tx := testTONInboundTx(mustTONAddress(t, src), mustTONAddress(t, dst), amountTON, body)
	tx.LT = lt
	tx.AccountAddr = mustTONAddress(t, dst).Data()
	tx.Hash = binary.BigEndian.AppendUint64(nil, lt)
	tx.Description = description
	return tx
}

func tonCreditBody(t *testing.T, opcode, queryID uint64, addrs ...string) *cell.Cell {
	t.Helper()
	builder := cell.BeginCell().MustStoreUInt(opcode, 32).MustStoreUInt(queryID, 64).MustStoreVarUInt(1000, 16)
	for _, addr := range addrs {
		builder.MustStoreAddr(mustTONAddress(t, addr))
	}
	return builder.MustStoreVarUInt(1, 16).MustStoreBoolBit(false).EndCell()
}

func newTonCreditIndexer(tracked []string, walletDataErr error, twoWay bool, txs ...tonCreditTx) *TonIndexer {
	shard := int64(-1 << 63)
	api := &tonCreditAPI{
		tonAPIStub: &tonAPIStub{
			masterBySeq:       map[uint32]*tonlib.BlockIDExt{100: testMasterBlockID(100), 101: testMasterBlockID(101)},
			shardsByMasterSeq: map[uint32][]*tonlib.BlockIDExt{100: {testShardBlockID(0, shard, 100)}, 101: {testShardBlockID(0, shard, 101)}},
			blockDataBySeq:    map[uint32]*tlb.Block{101: testLinearParentBlock(0, shard, 100)},
			// The fake jetton wallet claims the real master; only the master knows the real wallets.
			jettonMasterByWallet: map[string]string{tonCreditFakeJetton: tonCreditMaster, tonCreditJettonWallet: tonCreditMaster, tonCreditSenderJetton: tonCreditMaster},
			jettonOwnerByWallet:  map[string]string{tonCreditFakeJetton: tonCreditWallet, tonCreditJettonWallet: tonCreditWallet, tonCreditSenderJetton: tonCreditSender},
			jettonWalletByPair: map[string]string{
				tonCreditMaster + "|" + tonCreditWallet: tonCreditJettonWallet,
				tonCreditMaster + "|" + tonCreditSender: tonCreditSenderJetton,
			},
		},
		txs:           txs,
		walletDataErr: walletDataErr,
	}
	store := tonCreditStore{tonPubkeyStoreStub{tonCreditWallet: {}}}
	cfg := config.ChainConfig{InternalCode: "TON_MAINNET", TwoWayIndexing: twoWay}
	return NewTonIndexer("ton_mainnet", cfg, api, store, tracked)
}

func TestTonCreditsOnlyProvenTransfers(t *testing.T) {
	t.Parallel()

	accepted := tlb.TransactionDescriptionOrdinary{}
	rejected := tlb.TransactionDescriptionOrdinary{Aborted: true, BouncePhase: &tlb.BouncePhase{Phase: tlb.BouncePhaseOk{}}}
	keptByUndeployedWallet := tlb.TransactionDescriptionOrdinary{Aborted: true}

	notification := func(queryID uint64) *cell.Cell {
		return tonCreditBody(t, tonJettonTransferNotificationOpcode, queryID, tonCreditSender)
	}
	internalTransfer := func(queryID uint64) *cell.Cell {
		return tonCreditBody(t, tonJettonInternalTransferOpcode, queryID, tonCreditSender, tonCreditSender)
	}
	transfer := testJettonTransferBody(7, 1000, mustTONAddress(t, tonCreditWallet), mustTONAddress(t, tonCreditSender), nil)
	tracked := []string{tonCreditJettonWallet}

	cases := map[string]struct {
		tracked []string
		txs     []tonCreditTx
		want    []string
	}{
		"forged notification":                    {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditFakeJetton, tonCreditWallet, 0, notification(7), accepted)}}, nil},
		"forged burn notification":               {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditFakeJetton, tonCreditWallet, 0, tonCreditBody(t, tonBurnNotificationOpcodeTest, 7, tonCreditSender, tonCreditSender), accepted)}}, nil},
		"notification of another owner's wallet": {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditSenderJetton, tonCreditWallet, 0, notification(7), accepted)}}, nil},
		"rejected internal transfer":             {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditSender, tonCreditJettonWallet, 1, internalTransfer(7), rejected)}}, nil},
		"rejected transfer":                      {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditSender, tonCreditJettonWallet, 1, transfer, rejected)}}, nil},
		"internal transfer sent to the owner":    {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditSender, tonCreditWallet, 1, internalTransfer(7), accepted)}}, nil},
		"transfer sent to the owner":             {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditSender, tonCreditWallet, 1, transfer, accepted)}}, nil},
		"bounced native TON":                     {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditSender, tonCreditWallet, 5, nil, rejected)}}, nil},
		"bounced excesses":                       {tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditSender, tonCreditWallet, 5, testOpcodeWithQueryBody(tonJettonExcessesOpcode, 7), rejected)}}, nil},
		"native TON kept by an undeployed wallet": {
			tracked, []tonCreditTx{{100, tonCreditTestTx(t, 1, tonCreditSender, tonCreditWallet, 5, nil, keptByUndeployedWallet)}},
			[]string{"5000000000||transfer"},
		},
		"tracked wallet, both messages in one block": {
			tracked, []tonCreditTx{
				{100, tonCreditTestTx(t, 1, tonCreditSenderJetton, tonCreditJettonWallet, 1, internalTransfer(0), accepted)},
				{100, tonCreditTestTx(t, 2, tonCreditJettonWallet, tonCreditWallet, 0, notification(0), accepted)},
			},
			[]string{"1000|" + tonCreditMaster + "|internal_transfer"},
		},
		"tracked wallet, messages in two blocks": {
			tracked, []tonCreditTx{
				{100, tonCreditTestTx(t, 1, tonCreditSenderJetton, tonCreditJettonWallet, 1, internalTransfer(7), accepted)},
				{101, tonCreditTestTx(t, 2, tonCreditJettonWallet, tonCreditWallet, 0, notification(7), accepted)},
			},
			[]string{"1000|" + tonCreditMaster + "|internal_transfer"},
		},
		"untracked wallet": {
			nil, []tonCreditTx{
				{100, tonCreditTestTx(t, 1, tonCreditSenderJetton, tonCreditJettonWallet, 1, internalTransfer(7), accepted)},
				{101, tonCreditTestTx(t, 2, tonCreditJettonWallet, tonCreditWallet, 0, notification(7), accepted)},
			},
			[]string{"1000|" + tonCreditMaster + "|transfer_notification"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			idx := newTonCreditIndexer(tc.tracked, nil, false, tc.txs...)
			var got []string
			for _, number := range []uint64{100, 101} {
				block, err := idx.GetBlock(context.Background(), number)
				require.NoError(t, err)
				for _, tx := range block.Transactions {
					assert.Equal(t, tonCreditWallet, tx.ToAddress)
					got = append(got, tx.Amount+"|"+tx.AssetAddress+"|"+tx.GetMetadataString("subtype"))
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestTonOutgoingJettonTransferIsRecordedOnce(t *testing.T) {
	t.Parallel()

	body := testJettonTransferBody(7, 1000, mustTONAddress(t, tonCreditOtherRecipient), mustTONAddress(t, tonCreditWallet), nil)
	idx := newTonCreditIndexer([]string{tonCreditJettonWallet}, nil, true,
		tonCreditTx{100, tonCreditTestTx(t, 1, tonCreditWallet, tonCreditJettonWallet, 1, body, tlb.TransactionDescriptionOrdinary{})})

	block, err := idx.GetBlock(context.Background(), 100)
	require.NoError(t, err)
	require.Len(t, block.Transactions, 1)
	assert.Equal(t, tonCreditWallet, block.Transactions[0].FromAddress)
	assert.Equal(t, tonCreditOtherRecipient, block.Transactions[0].ToAddress)
}

func TestTonUnverifiableJettonWallet(t *testing.T) {
	t.Parallel()

	notification := func() tonCreditTx {
		body := tonCreditBody(t, tonJettonTransferNotificationOpcode, 7, tonCreditSender)
		return tonCreditTx{100, tonCreditTestTx(t, 1, tonCreditJettonWallet, tonCreditWallet, 0, body, tlb.TransactionDescriptionOrdinary{})}
	}

	_, err := newTonCreditIndexer(nil, context.DeadlineExceeded, false, notification()).GetBlock(context.Background(), 100)
	require.Error(t, err, "a node failure must retry the block")

	block, err := newTonCreditIndexer(nil, tonlib.ContractExecError{Code: 11}, false, notification()).GetBlock(context.Background(), 100)
	require.NoError(t, err, "a hostile contract must not stall the indexer")
	assert.Empty(t, block.Transactions)
}
