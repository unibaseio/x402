package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	x402 "github.com/x402-foundation/x402/go/v2"
)

// reasonPending is the errorReason of a settlement whose transaction was sent
// but not confirmed in time. It may still succeed, so `transaction` must be
// checked on chain before paying again.
const reasonPending = "settlement_pending"

const settleTimeout = 60 * time.Second

// unconfirmedTx carries the hash of a transaction that was sent but not seen
// in a block out of the SDK, whose errors do not report it reliably.
type unconfirmedTx struct{ hash string }

type unconfirmedKey struct{}

func markUnconfirmed(ctx context.Context, hash string) {
	if tx, ok := ctx.Value(unconfirmedKey{}).(*unconfirmedTx); ok {
		tx.hash = hash
	}
}

// settleHandler serves POST /settle. For batch-settlement the resource server
// drives it via its ChannelManager (deposit on first request, then batched
// claim/settle, and refunds on cancellation).
func settleHandler(
	settle func(ctx context.Context, payload, requirements []byte) (*x402.SettleResponse, error),
	timeout time.Duration,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		payload, requirements, err := readVerifyBody(r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		// A caller that hangs up must not stop a settlement halfway.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
		defer cancel()
		unconfirmed := &unconfirmedTx{}
		result, err := settle(context.WithValue(ctx, unconfirmedKey{}, unconfirmed), payload, requirements)
		if err != nil && unconfirmed.hash != "" {
			fmt.Printf("[settle] pending tx=%s\n", unconfirmed.hash)
			writeJSON(w, http.StatusOK, x402.SettleResponse{
				ErrorReason:  reasonPending,
				ErrorMessage: "The transaction was sent but is not confirmed yet. Check it on chain before paying again.",
				Transaction:  unconfirmed.hash,
				Network:      networkOf(requirements),
			})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": errorMessage(err)})
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func networkOf(requirements json.RawMessage) x402.Network {
	var body struct {
		Network x402.Network `json:"network"`
	}
	_ = json.Unmarshal(requirements, &body)
	return body.Network
}
