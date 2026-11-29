package jiami

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"net/http/httptest"
	"testing"
	"time"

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

	xmrNode *monero.Node
	xmr     *monero.Wallet
	xmrAddr string

	hs *httptest.Server
	c  *api.Client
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
		VMRoot:             devCfg.VMRoot,
		VMRam:              64 << 20,
		VMMaxNum:           2,
		VMUsageGranularity: 100 * time.Millisecond,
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

	// Setup monero wallet.
	b.xmrNode, err = monero.NewNode(backendCfg.Monerod)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	b.xmr = monero.NewWallet(backendCfg.TestXMR1)
	addrResp, err := b.xmr.GetAddress(monero.GetAddressIn{AddressIndex: []int{0}})
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	b.xmrAddr = addrResp.Address
	if err := fundXMRWallet(b.xmrNode, b.xmr); err != nil {
		panic(fmt.Sprintf("%+v", err))
	}

	// Start server listening on random port.
	b.hs = httptest.NewServer(b.s.Server.Handler)
	b.c = api.NewClient(b.hs.Listener.Addr().String())
	return b
}

func (b *backend) Close() {
	b.hs.Close()
	b.s.Close()
}

func fundXMRWallet(node *monero.Node, w *monero.Wallet) error {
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

func transfer(dst, src *monero.Wallet, amount monero.Piconero, node *monero.Node) string {
	// Get addresses.
	srcAddrOut, err := src.GetAddress(monero.GetAddressIn{})
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	dstAddrOut, err := dst.GetAddress(monero.GetAddressIn{})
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
	transferOut, err := src.Transfer(transferIn)
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}

	if err := genBlocksUntilConfirm(node, srcAddrOut.Address, dst, transferOut.TxHash); err != nil {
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
