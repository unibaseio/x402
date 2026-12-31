package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

const (
	sendGasLimit = 500000
	// How often a transaction gets a new nonce, or is offered again unchanged.
	nonceAttempts = 5
	offerAttempts = 3
)

var (
	offerDelay = 500 * time.Millisecond
	// How long a node may report fewer transactions than we sent before we
	// believe it. Behind a load balancer it lags for a moment; for longer, a
	// transaction was dropped and its nonce has to be used again.
	nonceLagLimit = 30 * time.Second
)

// SendTransaction signs and sends one transaction at a time per chain, so
// payments settled at the same moment never share a nonce. It does not wait
// for the transaction to be mined.
//
// If the node's answer is lost, the hash is returned as if it had been sent:
// waiting for the receipt then tells whether it was.
func (s *facilitatorEvmSigner) SendTransaction(ctx context.Context, to string, data []byte) (string, error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	gasPrice, err := s.client.SuggestGasPrice(ctx)
	if err != nil {
		return "", fmt.Errorf("suggest gas price: %w", err)
	}
	toAddr := common.HexToAddress(to)

	for i := 0; i < nonceAttempts; i++ {
		nonce, err := s.takeNonce(ctx)
		if err != nil {
			return "", fmt.Errorf("get nonce: %w", err)
		}
		tx, err := types.SignTx(
			types.NewTransaction(nonce, toAddr, big.NewInt(0), sendGasLimit, gasPrice, data),
			types.LatestSignerForChainID(s.chainID), s.privateKey,
		)
		if err != nil {
			return "", fmt.Errorf("sign tx: %w", err)
		}

		err = s.offer(ctx, tx)
		if err == nil {
			s.nextNonce = nonce + 1
			return tx.Hash().Hex(), nil
		}
		if !isNodeAnswer(err) {
			fmt.Printf("[send] no answer for %s: %v\n", tx.Hash().Hex(), err)
			return tx.Hash().Hex(), nil
		}
		if !isNonceTaken(err) {
			return "", fmt.Errorf("send tx: %w", err)
		}
		s.nextNonce = nonce + 1
	}
	return "", fmt.Errorf("send tx: no free nonce after %d attempts", nonceAttempts)
}

// takeNonce returns the next nonce: the node's, or ours while the node has not
// caught up with what we sent.
func (s *facilitatorEvmSigner) takeNonce(ctx context.Context) (uint64, error) {
	pending, err := s.client.PendingNonceAt(ctx, s.address)
	if err != nil {
		return 0, err
	}
	if pending >= s.nextNonce {
		s.nodeBehindSince = time.Time{}
		return pending, nil
	}
	if s.nodeBehindSince.IsZero() {
		s.nodeBehindSince = time.Now()
	}
	if time.Since(s.nodeBehindSince) > nonceLagLimit {
		s.nodeBehindSince = time.Time{}
		return pending, nil
	}
	return s.nextNonce, nil
}

// offer submits a signed transaction, again if the answer is lost: the same
// bytes can be mined only once.
func (s *facilitatorEvmSigner) offer(ctx context.Context, tx *types.Transaction) error {
	var err error
	for i := 0; i < offerAttempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(offerDelay):
			}
		}
		err = s.client.SendTransaction(ctx, tx)
		if err == nil || strings.Contains(strings.ToLower(err.Error()), "already known") {
			return nil
		}
		if !isNodeAnswer(err) {
			continue
		}
		if i > 0 && isNonceTaken(err) {
			// An earlier offer may be what used the nonce.
			if _, _, lookupErr := s.client.TransactionByHash(ctx, tx.Hash()); lookupErr == nil {
				return nil
			}
		}
		return err
	}
	return err
}

// isNodeAnswer tells a refusal by the node from a failure to reach it or to
// read its answer.
func isNodeAnswer(err error) bool {
	var answer rpc.Error
	return errors.As(err, &answer)
}

func isNonceTaken(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "nonce too low") || strings.Contains(msg, "replacement transaction underpriced")
}
