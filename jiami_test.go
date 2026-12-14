package jiami

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pkg/errors"

	"github.com/fumin/jiami/api"
	"github.com/fumin/jiami/config"
	"github.com/fumin/jiami/config/backendconfig"
	"github.com/fumin/jiami/util"
	"github.com/fumin/jiami/util/monero"
)

func TestMain(m *testing.M) {
	flag.Parse()
	log.SetFlags(log.Lmicroseconds | log.Llongfile | log.LstdFlags)

	m.Run()
}

type backend struct {
	s *Server

	hs *httptest.Server
	c  *api.Client

	ethDevAcc string
}

func newBackend(t *testing.T, fixtures func(context.Context, *sql.DB) error) *backend {
	backendCfg := backendconfig.Default
	devCfg, err := config.Dev()
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}

	// Setup server.
	b := &backend{}
	cfg := config.Config{
		Secret: config.Secret{
			Password: util.NewSecret("x"),
		},
		Addr:               ":0",
		Root:               t.TempDir(),
		DB:                 fmt.Sprintf("file:/%s?vfs=memdb", t.Name()),
		XMR:                backendCfg.TestXMR0,
		ETH:                "http://" + backendCfg.Geth,
		ETHAddr:            "0x2222222222222222222222222222222222222222",
		VMRoot:             devCfg.VMRoot,
		VMRam:              64 << 20,
		VMMaxNum:           2,
		VMUsageGranularity: 100 * time.Millisecond,
		VMKillOnClose:      true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := openDB(ctx, cfg.DB)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	defer db.Close()
	if fixtures != nil {
		if err = fixtures(ctx, db); err != nil {
			panic(fmt.Sprintf("%+v", err))
		}
	}
	b.s, err = NewServer(ctx, cfg)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}

	// Add some funds to TestXMR1 wallet.
	if err := fundXMRWallet(backendCfg.TestXMR1); err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	// Get the ETH developer account which is automatically funded.
	ethc, err := ethclient.DialContext(ctx, "http://"+backendconfig.Default.Geth)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	defer ethc.Close()
	var accounts []common.Address
	if err := ethc.Client().Call(&accounts, "eth_accounts"); err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	b.ethDevAcc = accounts[0].Hex()

	// Start server listening on random port.
	b.hs = httptest.NewServer(b.s.Server.Handler)
	b.c = api.NewClient(b.hs.Listener.Addr().String())
	return b
}

func (b *backend) Close() {
	b.hs.Close()
	b.s.Close()
}

func fundXMRWallet(wallet string) error {
	node, err := monero.NewNode(backendconfig.Default.Monerod)
	if err != nil {
		return errors.Wrap(err, "")
	}
	w := monero.NewWallet(wallet)

	// Make sure wallet has at least minUnlocked funds.
	minUnlocked := monero.Picos(1)

	// Return early if wallet has sufficient balance.
	addrResp, err := w.GetAddress(monero.GetAddressIn{AddressIndex: []int{0}})
	if err != nil {
		return errors.Wrap(err, "")
	}
	addr := addrResp.Address
	if _, err := w.Refresh(monero.RefreshIn{}); err != nil {
		return errors.Wrap(err, "")
	}
	balance, err := w.GetBalance(monero.GetBalanceIn{})
	if err != nil {
		return errors.Wrap(err, "")
	}
	if balance.UnlockedBalance >= minUnlocked {
		return nil
	}

	// Generate blocks to wallet.
	if _, err := node.Generateblocks(monero.GenerateblocksIn{AmountOfBlocks: 60, WalletAddress: addr}); err != nil {
		return errors.Wrap(err, "")
	}
	if _, err := w.Refresh(monero.RefreshIn{}); err != nil {
		return errors.Wrap(err, "")
	}
	balance, err = w.GetBalance(monero.GetBalanceIn{})
	if err != nil {
		return errors.Wrap(err, "")
	}
	if balance.UnlockedBalance < minUnlocked {
		return errors.Errorf("balance %d < %d", balance.UnlockedBalance, minUnlocked)
	}
	return nil
}

func transfer(dst, src string, amount monero.Piconero) string {
	dstWallet, srcWallet := monero.NewWallet(dst), monero.NewWallet(src)
	node, err := monero.NewNode(backendconfig.Default.Monerod)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}

	// Get addresses.
	srcAddrOut, err := srcWallet.GetAddress(monero.GetAddressIn{})
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	dstAddrOut, err := dstWallet.GetAddress(monero.GetAddressIn{})
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}

	// Do the transfer.
	transferIn := monero.TransferIn{Destinations: []monero.Destination{
		{
			Address: dstAddrOut.Address,
			Amount:  amount,
		},
	}}
	transferOut, err := srcWallet.Transfer(transferIn)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}

	if err := genBlocksUntilConfirm(node, srcAddrOut.Address, dstWallet, transferOut.TxHash); err != nil {
		panic(fmt.Sprintf("%+v", err))
	}

	return transferOut.TxHash
}

func genBlocksUntilConfirm(node *monero.Node, addr string, w *monero.Wallet, txid string) error {
	for range 10 {
		if transferConfirmed(w, txid) {
			return nil
		}
		if _, err := node.Generateblocks(monero.GenerateblocksIn{AmountOfBlocks: 1, WalletAddress: addr}); err != nil {
			continue
		}
		if _, err := w.Refresh(monero.RefreshIn{}); err != nil {
			continue
		}
	}
	return errors.Errorf("transfer not confirmed")
}

func transferConfirmed(w *monero.Wallet, txid string) bool {
	out, err := w.GetTransferByTxid(monero.GetTransferByTxidIn{Txid: txid})
	if err != nil || len(out.Transfers) == 0 {
		return false
	}
	for _, tx := range out.Transfers {
		if tx.Type != monero.TxTypeIn || tx.Confirmations < tx.SuggestedConfirmationsThreshold {
			return false
		}
	}
	return true
}

func ethTransfer(dst, src string, amount *big.Int) common.Hash {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := ethclient.DialContext(ctx, "http://"+backendconfig.Default.Geth)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	defer c.Close()

	txid, err := transferETHOnce(ctx, c, common.HexToAddress(dst), common.HexToAddress(src), amount)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	if err := finalizeETH(ctx, c, txid); err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	return txid
}

// ethSendMu serializes transferETHOnce.
var ethSendMu sync.Mutex

func transferETHOnce(ctx context.Context, c *ethclient.Client, dst, src common.Address, amount *big.Int) (common.Hash, error) {
	// Parallel tests send from the same account, so choose nonces one transaction at a time.
	ethSendMu.Lock()
	defer ethSendMu.Unlock()

	tx, err := ethSignTx(ctx, c, dst, src, amount)
	if err != nil {
		return common.Hash{}, errors.Wrap(err, "")
	}
	receipt, err := c.SendTransactionSync(ctx, tx, nil)
	if err != nil {
		return common.Hash{}, errors.Wrap(err, "")
	}

	return receipt.TxHash, nil
}

func ethSignTx(ctx context.Context, c *ethclient.Client, dst, src common.Address, amount *big.Int) (*types.Transaction, error) {
	nonce, err := c.PendingNonceAt(ctx, src)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	tip, err := c.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	head, err := c.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	maxFee := new(big.Int).Add(new(big.Int).Mul(head.BaseFee, big.NewInt(2)), tip)

	// Have the node sign the transaction, since it holds the key of src.
	args := map[string]any{
		"from":                 src,
		"to":                   dst,
		"value":                (*hexutil.Big)(amount),
		"gas":                  hexutil.Uint64(params.TxGas),
		"nonce":                hexutil.Uint64(nonce),
		"maxFeePerGas":         (*hexutil.Big)(maxFee),
		"maxPriorityFeePerGas": (*hexutil.Big)(tip),
	}
	var signed struct {
		Tx *types.Transaction `json:"tx"`
	}
	if err := c.Client().CallContext(ctx, &signed, "eth_signTransaction", args); err != nil {
		return nil, errors.Wrap(err, "")
	}
	return signed.Tx, nil
}

func ethSign(account string, message []byte) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := ethclient.DialContext(ctx, "http://"+backendconfig.Default.Geth)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	defer c.Close()

	var sig hexutil.Bytes
	if err := c.Client().CallContext(ctx, &sig, "eth_sign", common.HexToAddress(account), hexutil.Bytes(message)); err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	return sig.String()
}

func isFinalizedETH(ctx context.Context, c *ethclient.Client, txid common.Hash) (bool, error) {
	receipt, err := c.TransactionReceipt(ctx, txid)
	if err != nil {
		return false, errors.Wrap(err, "")
	}
	finalized, err := c.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil {
		return false, errors.Wrap(err, "")
	}
	return receipt.BlockNumber.Cmp(finalized.Number) <= 0, nil
}

func finalizeETH(ctx context.Context, c *ethclient.Client, txid common.Hash) error {
	// Mine blocks by having the dev account pay nothing to itself.
	var accounts []common.Address
	if err := c.Client().CallContext(ctx, &accounts, "eth_accounts"); err != nil {
		return errors.Wrap(err, "")
	}
	if len(accounts) == 0 {
		return errors.Errorf("no accounts")
	}
	dev := accounts[0]
	// geth --dev finalizes every 32 blocks.
	for range 100 {
		ok, err := isFinalizedETH(ctx, c, txid)
		if err != nil {
			return errors.Wrap(err, "")
		}
		if ok {
			return nil
		}
		if _, err := transferETHOnce(ctx, c, dev, dev, new(big.Int)); err != nil {
			return errors.Wrap(err, "")
		}
	}
	return errors.Errorf("transaction %s not finalized", txid)
}
