package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/node"
	x402 "github.com/x402-foundation/x402/go/v2"
	evmmech "github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	exactfac "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/facilitator"
)

// Built from ../tools/test-token (solc 0.8.28, optimizer 200 runs, paris).
//
//go:embed testdata/TestToken3009.json
var tokenArtifact []byte

const simChainID = 1337

// testChain is a real EVM chain behind a proxy that can lose or falsify
// answers, a facilitator that settles on it, and a funded payer.
type testChain struct {
	t       *testing.T
	backend *simulated.Backend
	token   common.Address
	abi     abi.ABI
	payer   *ecdsa.PrivateKey
	payee   common.Address
	signer  *facilitatorEvmSigner
	settle  func(context.Context, []byte, []byte) (*x402.SettleResponse, error)
	// tamper may change or lose the node's answer to a method.
	tamper atomic.Value // func(method string, answer []byte) (changed []byte, lose bool)
	sent   atomic.Int64 // eth_sendRawTransaction calls
}

func newTestChain(t *testing.T) *testChain {
	t.Helper()
	facKey, _ := crypto.GenerateKey()
	payer, _ := crypto.GenerateKey()
	facAddr := crypto.PubkeyToAddress(facKey.PublicKey)

	port := freePort(t)
	backend := simulated.NewBackend(
		types.GenesisAlloc{facAddr: {Balance: new(big.Int).Exp(big.NewInt(10), big.NewInt(21), nil)}},
		func(n *node.Config, _ *ethconfig.Config) {
			n.HTTPHost, n.HTTPPort, n.HTTPModules = "127.0.0.1", port, []string{"eth"}
		},
	)
	t.Cleanup(func() { _ = backend.Close() })
	c := &testChain{t: t, backend: backend, payer: payer, payee: common.HexToAddress("0x00000000000000000000000000000000000000aa")}

	var artifact struct {
		ABI      json.RawMessage `json:"abi"`
		Bytecode string          `json:"bytecode"`
	}
	must(t, json.Unmarshal(tokenArtifact, &artifact))
	parsed, err := abi.JSON(bytes.NewReader(artifact.ABI))
	must(t, err)
	c.abi = parsed

	// Deploy the token and fund the payer with a throwaway sender nonce range.
	args, err := parsed.Pack("", "TestUSD", "TUSD")
	must(t, err)
	deploy := func(nonce uint64, to *common.Address, data []byte) {
		tx, err := types.SignNewTx(facKey, types.LatestSignerForChainID(big.NewInt(simChainID)), &types.LegacyTx{
			Nonce: nonce, To: to, Gas: 3_000_000, GasPrice: big.NewInt(2_000_000_000), Data: data,
		})
		must(t, err)
		must(t, backend.Client().SendTransaction(context.Background(), tx))
		backend.Commit()
	}
	deploy(0, nil, append(common.FromHex(artifact.Bytecode), args...))
	c.token = crypto.CreateAddress(facAddr, 0)
	mint, _ := parsed.Pack("mint", crypto.PubkeyToAddress(payer.PublicKey), big.NewInt(1_000_000))
	deploy(1, &c.token, mint)

	proxy := httptest.NewServer(c.proxy(fmt.Sprintf("http://127.0.0.1:%d", port)))
	t.Cleanup(proxy.Close)
	c.signer, err = newFacilitatorEvmSigner(common.Bytes2Hex(crypto.FromECDSA(facKey)), proxy.URL)
	must(t, err)
	facilitator := x402.Newx402Facilitator()
	facilitator.Register([]x402.Network{c.network()}, exactfac.NewExactEvmScheme(c.signer, nil))
	c.settle = facilitator.Settle

	delay := offerDelay
	offerDelay = 10 * time.Millisecond
	t.Cleanup(func() { offerDelay = delay })
	return c
}

func (c *testChain) network() x402.Network { return x402.Network(fmt.Sprintf("eip155:%d", simChainID)) }

func (c *testChain) proxy(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var call struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &call)
		if call.Method == "eth_sendRawTransaction" {
			c.sent.Add(1)
		}
		resp, err := http.Post(target, "application/json", bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		answer, _ := io.ReadAll(resp.Body)
		if tamper, ok := c.tamper.Load().(func(string, []byte) ([]byte, bool)); ok {
			var lose bool
			if answer, lose = tamper(call.Method, answer); lose {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer)
	}
}

// mine makes a block every 100ms until the test ends.
func (c *testChain) mine() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
				c.backend.Commit()
			}
		}
	}()
	c.t.Cleanup(func() { close(stop); <-done })
}

// payment is a signed settle request for `value` base units.
func (c *testChain) payment(value int64) []byte {
	c.t.Helper()
	from := crypto.PubkeyToAddress(c.payer.PublicKey)
	nonce := crypto.Keccak256([]byte(fmt.Sprintf("%s-%d", c.t.Name(), value)))
	auth := map[string]string{
		"from": from.Hex(), "to": c.payee.Hex(), "value": fmt.Sprint(value),
		"validAfter": "0", "validBefore": fmt.Sprint(time.Now().Add(time.Hour).Unix()), "nonce": "0x" + common.Bytes2Hex(nonce),
	}
	message := map[string]interface{}{}
	for k, v := range auth {
		message[k] = v
	}
	td := buildTypedData(
		evmmech.TypedDataDomain{Name: "TestUSD", Version: "1", ChainID: big.NewInt(simChainID), VerifyingContract: c.token.Hex()},
		map[string][]evmmech.TypedDataField{"TransferWithAuthorization": {
			{Name: "from", Type: "address"}, {Name: "to", Type: "address"}, {Name: "value", Type: "uint256"},
			{Name: "validAfter", Type: "uint256"}, {Name: "validBefore", Type: "uint256"}, {Name: "nonce", Type: "bytes32"},
		}},
		"TransferWithAuthorization", message,
	)
	hash, err := td.HashStruct(td.PrimaryType, td.Message)
	must(c.t, err)
	domain, err := td.HashStruct("EIP712Domain", td.Domain.Map())
	must(c.t, err)
	sig, err := crypto.Sign(crypto.Keccak256([]byte{0x19, 0x01}, domain, hash), c.payer)
	must(c.t, err)
	sig[64] += 27

	requirements := map[string]any{
		"scheme": "exact", "network": c.network(), "amount": fmt.Sprint(value), "asset": c.token.Hex(),
		"payTo": c.payee.Hex(), "maxTimeoutSeconds": 600, "extra": map[string]string{"name": "TestUSD", "version": "1"},
	}
	body, err := json.Marshal(map[string]any{
		"paymentRequirements": requirements,
		"paymentPayload": map[string]any{
			"x402Version": 2, "accepted": requirements,
			"payload": map[string]any{"signature": "0x" + common.Bytes2Hex(sig), "authorization": auth},
		},
	})
	must(c.t, err)
	return body
}

type answer struct {
	x402.SettleResponse
	Error string `json:"error"`
	code  int
}

func (c *testChain) post(ctx context.Context, body []byte, timeout time.Duration) answer {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/settle", bytes.NewReader(body)).WithContext(ctx)
	settleHandler(c.settle, timeout)(rec, req)
	a := answer{code: rec.Code}
	_ = json.Unmarshal(rec.Body.Bytes(), &a)
	return a
}

func (c *testChain) received() int64 {
	c.t.Helper()
	out, err := c.signer.ReadContract(context.Background(), c.token.Hex(), tokenABI(c.t), "balanceOf", c.payee)
	must(c.t, err)
	return out.(*big.Int).Int64()
}

func tokenABI(t *testing.T) []byte {
	t.Helper()
	var artifact struct {
		ABI json.RawMessage `json:"abi"`
	}
	must(t, json.Unmarshal(tokenArtifact, &artifact))
	return artifact.ABI
}

func TestPaymentsAtTheSameMomentAllSettle(t *testing.T) {
	c := newTestChain(t)
	c.mine()
	const n = 20
	answers := make([]answer, n)
	var wg sync.WaitGroup
	for i := range n {
		body := c.payment(int64(i + 1))
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = c.post(context.Background(), body, settleTimeout)
		}()
	}
	wg.Wait()

	hashes := map[string]bool{}
	for i, a := range answers {
		if !a.Success || a.Transaction == "" {
			t.Errorf("payment %d: %+v", i, a)
		}
		hashes[a.Transaction] = true
	}
	if len(hashes) != n || c.received() != n*(n+1)/2 {
		t.Fatalf("%d transactions, %d received", len(hashes), c.received())
	}
}

func TestUnminedPaymentIsPendingWithItsHash(t *testing.T) {
	c := newTestChain(t)
	a := c.post(context.Background(), c.payment(5), 2*time.Second)
	if a.code != http.StatusOK || a.Success || a.ErrorReason != reasonPending || a.Transaction == "" || a.Network != c.network() {
		t.Fatalf("got %+v", a)
	}
	// It was sent: it goes through later, under the hash that was reported.
	c.backend.Commit()
	receipt, err := c.backend.Client().TransactionReceipt(context.Background(), common.HexToHash(a.Transaction))
	must(t, err)
	if receipt.Status != types.ReceiptStatusSuccessful || c.received() != 5 {
		t.Fatalf("status %d, received %d", receipt.Status, c.received())
	}
}

func TestLostAnswerDoesNotLoseThePayment(t *testing.T) {
	for _, lost := range []int64{1, 100} { // the first answer, or all of them
		t.Run(fmt.Sprint(lost), func(t *testing.T) {
			c := newTestChain(t)
			c.mine()
			var seen atomic.Int64
			c.tamper.Store(func(method string, body []byte) ([]byte, bool) {
				return body, method == "eth_sendRawTransaction" && seen.Add(1) <= lost
			})
			if a := c.post(context.Background(), c.payment(5), settleTimeout); !a.Success {
				t.Fatalf("got %+v", a)
			}
			if a := c.post(context.Background(), c.payment(6), settleTimeout); !a.Success {
				t.Fatalf("next payment: %+v", a)
			}
			if c.received() != 11 {
				t.Fatalf("received %d", c.received())
			}
		})
	}
}

func TestNodeThatReportsAnOldNonce(t *testing.T) {
	c := newTestChain(t)
	c.mine()
	// Two transactions were mined before; this node never sees more.
	c.tamper.Store(func(method string, body []byte) ([]byte, bool) {
		if method != "eth_getTransactionCount" {
			return body, false
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		m["result"] = "0x2"
		body, _ = json.Marshal(m)
		return body, false
	})
	for v := int64(1); v <= 3; v++ {
		if a := c.post(context.Background(), c.payment(v), settleTimeout); !a.Success {
			t.Fatalf("payment %d: %+v", v, a)
		}
	}
	if c.sent.Load() != 3 {
		t.Fatalf("%d sends for 3 payments", c.sent.Load())
	}
}

func TestNonceOfADroppedTransactionIsUsedAgain(t *testing.T) {
	limit := nonceLagLimit
	nonceLagLimit = 50 * time.Millisecond
	t.Cleanup(func() { nonceLagLimit = limit })
	c := newTestChain(t)
	c.signer.nextNonce = 3 // the node forgot number 2
	if n, err := c.signer.takeNonce(context.Background()); err != nil || n != 3 {
		t.Fatalf("a node that is briefly behind: %d, %v", n, err)
	}
	time.Sleep(2 * nonceLagLimit)
	c.mine()
	if a := c.post(context.Background(), c.payment(5), settleTimeout); !a.Success {
		t.Fatalf("got %+v", a)
	}
}

func TestCallerThatHangsUpDoesNotStopThePayment(t *testing.T) {
	c := newTestChain(t)
	c.mine()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if a := c.post(ctx, c.payment(5), settleTimeout); !a.Success || c.received() != 5 {
		t.Fatalf("got %+v, received %d", a, c.received())
	}
}

func TestRefusedPaymentIsAFailure(t *testing.T) {
	c := newTestChain(t)
	c.tamper.Store(func(method string, body []byte) ([]byte, bool) {
		if method != "eth_sendRawTransaction" {
			return body, false
		}
		return []byte(`{"jsonrpc":"2.0","id":` + idOf(body) + `,"error":{"code":-32000,"message":"insufficient funds for gas"}}`), false
	})
	a := c.post(context.Background(), c.payment(5), settleTimeout)
	if a.code != http.StatusInternalServerError || !strings.Contains(a.Error, "insufficient funds") || a.Transaction != "" {
		t.Fatalf("got %+v", a)
	}
}

func idOf(body []byte) string {
	var m struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(body, &m)
	return string(m.ID)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
