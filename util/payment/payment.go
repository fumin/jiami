// Package payment processes cryptocurrency payments.
package payment

import (
	"context"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pkg/errors"

	"github.com/fumin/jiami/util/monero"
)

type PaymentMethod string

const (
	MethodXMR PaymentMethod = "xmr"
	MethodETH PaymentMethod = "eth"
)

type Processor struct {
	xmr     *monero.Wallet
	xmrAddr string

	eth     *ethclient.Client
	ethAddr common.Address
}

func NewProcessor(ctx context.Context, xmr, eth, ethAddr string) (*Processor, error) {
	p := &Processor{}

	// Monero.
	p.xmr = monero.NewWallet(xmr)
	addrOut, err := p.xmr.GetAddress(monero.GetAddressIn{AddressIndex: []int{0}})
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	p.xmrAddr = addrOut.Address

	// Ethereum.
	if !common.IsHexAddress(ethAddr) {
		return nil, errors.Errorf("invalid ETH address %q", ethAddr)
	}
	p.ethAddr = common.HexToAddress(ethAddr)
	p.eth, err = ethclient.DialContext(ctx, eth)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	if _, err := p.eth.ChainID(ctx); err != nil {
		return nil, errors.Wrap(err, "")
	}
	return p, nil
}

func (p *Processor) Close() error {
	p.eth.Close()
	return nil
}

// Received returns the amount received in the transaction.
// - XMR: Piconero, 1e12
// - ETH: Wei, 1e18
func (p *Processor) Received(ctx context.Context, method, txid, signature string) (PaymentMethod, *big.Int, error) {
	m := PaymentMethod(method)
	var amount *big.Int
	var err error
	switch m {
	case MethodXMR:
		amount, err = p.xmrReceived(txid)
	case MethodETH:
		amount, err = p.ethReceived(ctx, txid, signature)
	default:
		err = errors.Errorf("unknown payment method %q", method)
	}
	if err != nil {
		return "", nil, errors.Wrap(err, "")
	}
	return m, amount, nil
}

func (p *Processor) xmrReceived(txid string) (*big.Int, error) {
	if txid != strings.ToLower(txid) {
		return nil, errors.Errorf("txid \"%s\" not lowercase", txid)
	}

	out, err := p.xmr.GetTransferByTxid(monero.GetTransferByTxidIn{Txid: txid})
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	var amount monero.Piconero
	for i, tx := range out.Transfers {
		if tx.Address != p.xmrAddr {
			return nil, errors.Errorf("address got %s want %s at %d tx", tx.Address, p.xmrAddr, i)
		}
		if tx.Type != monero.TxTypeIn {
			return nil, errors.Errorf("tx type got %s want %s at %d tx", tx.Type, monero.TxTypeIn, i)
		}
		if tx.UnlockTime != 0 {
			return nil, errors.Errorf("unlock_time got %d want %d at %d tx", tx.UnlockTime, 0, i)
		}
		if tx.Confirmations < tx.SuggestedConfirmationsThreshold {
			return nil, errors.Errorf("confirmations got %d want %d %d tx", tx.Confirmations, tx.SuggestedConfirmationsThreshold, i)
		}
		amount += tx.Amount
	}
	return big.NewInt(int64(amount)), nil
}

func (p *Processor) ethReceived(ctx context.Context, txid, sig string) (*big.Int, error) {
	txHash := common.HexToHash(txid)
	if txHash.Hex() != txid {
		return nil, errors.Errorf("txid \"%s\" is not 0x followed by lowercase hex digits", txid)
	}

	// Check that we are the receiver of the transaction.
	tx, isPending, err := p.eth.TransactionByHash(ctx, txHash)
	if errors.Is(err, ethereum.NotFound) {
		return nil, errors.Errorf("transaction %s not found", txid)
	}
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	if to := tx.To(); to == nil || *to != p.ethAddr {
		return nil, errors.Errorf("address got %v want %s", to, p.ethAddr)
	}

	// Check that the transaction is finalized.
	if isPending {
		return nil, errors.Errorf("transaction %s is pending", txid)
	}
	receipt, err := p.eth.TransactionReceipt(ctx, txHash)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		return nil, errors.Errorf("transaction status got %d want %d", receipt.Status, types.ReceiptStatusSuccessful)
	}
	finalized, err := p.eth.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	if receipt.BlockNumber.Cmp(finalized.Number) > 0 {
		return nil, errors.Errorf("transaction block %s is not finalized, latest finalized block is %s", receipt.BlockNumber, finalized.Number)
	}

	// Check the sender against the signature.
	chainID, err := p.eth.ChainID(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	sender, err := types.Sender(types.LatestSignerForChainID(chainID), tx)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	signer, err := signaturePubKey(txHash.Bytes(), sig)
	if err != nil {
		return nil, errors.Wrap(err, "invalid signature")
	}
	if signer != sender {
		return nil, errors.Errorf("signer %s is not the sender %s", signer, sender)
	}

	amount := tx.Value()
	if amount.Sign() <= 0 {
		return nil, errors.Errorf("transaction value %s is not positive", amount)
	}
	return amount, nil
}

func signaturePubKey(message []byte, sig string) (common.Address, error) {
	b, err := hexutil.Decode(sig)
	if err != nil {
		return common.Address{}, errors.Wrap(err, "")
	}

	// Follow the ethereum ecrecover convention of subtracting 27.
	// https://github.com/ethereum/go-ethereum/blob/5bfd5e211de24477d7c9ad43106eb8705bd161d7/core/vm/contracts.go#L320
	if len(b) <= crypto.RecoveryIDOffset {
		return common.Address{}, errors.Errorf("signature too short")
	}
	b[crypto.RecoveryIDOffset] -= 27

	pub, err := crypto.SigToPub(accounts.TextHash(message), b)
	if err != nil {
		return common.Address{}, errors.Wrap(err, "")
	}
	return crypto.PubkeyToAddress(*pub), nil
}
