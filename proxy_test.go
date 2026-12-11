package jiami

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/errors"

	"github.com/fumin/jiami/api"
	"github.com/fumin/jiami/config/backendconfig"
	"github.com/fumin/jiami/util/monero"
	"github.com/fumin/jiami/util/publicdialer"
)

func TestProxyTopup(t *testing.T) {
	t.Parallel()
	b := newBackend(t, nil)
	t.Cleanup(b.Close)

	// Start target server.
	const body = "hello"
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("Proxy-Authorization"); v != "" {
			panic("credentials leaked")
		}
		io.WriteString(w, body)
	}))
	defer target.Close()
	targetHost := target.Listener.Addr().String()
	b.s.proxyDialer = dialerAllowing(targetHost)

	// Send money.
	const usageLimit = 1e9
	amount := monero.Piconero(usageLimit * api.ProxyPriceXMRPicoPerByte)
	txid := transfer(b.s.C.XMR, backendconfig.Default.TestXMR1, amount)

	// Top up.
	topupIn := api.ProxyTopupIn{Method: api.MethodXMR, PaymentTx: txid}
	topupOut, err := b.c.ProxyTopup(topupIn)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	// The same payment cannot be redeemed again, whatever its spelling.
	replays := []api.ProxyTopupIn{
		{Method: api.MethodXMR, PaymentTx: txid},
		{Method: "xmr1", PaymentTx: txid},
		{Method: "XMR", PaymentTx: txid},
		{Method: api.MethodXMR, PaymentTx: strings.ToUpper(txid)},
		{Method: api.MethodXMR, PaymentTx: " " + txid},
	}
	for _, in := range replays {
		if out, err := b.c.ProxyTopup(in); err == nil {
			t.Errorf("replay %+v succeeded %+v", in, out)
		}
	}

	// Check usage limit.
	usageOut0, err := b.c.ProxyUsage(api.ProxyUsageIn{SessionID: topupOut.ID})
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if !(usageOut0.UsageLimit == usageLimit && usageOut0.Usage == 0) {
		t.Errorf("%+v", usageOut0)
	}

	// Use proxy and check usage.
	code, got, err := useProxy(b.hs.Listener.Addr().String(), topupOut.ID, targetHost)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if code != http.StatusOK || got != body {
		t.Fatalf("got %d %q want %d %q", code, got, http.StatusOK, body)
	}
	usageOut1, err := b.c.ProxyUsage(api.ProxyUsageIn{SessionID: topupOut.ID})
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if usageOut1.Usage <= usageOut0.Usage {
		t.Errorf("%+v %+v", usageOut1, usageOut0)
	}

	// Use proxy for plain HTTP and check usage.
	code, got, err = useHTTPProxy(b.hs.Listener.Addr().String(), topupOut.ID, target.URL)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if code != http.StatusOK || got != body {
		t.Fatalf("got %d %q want %d %q", code, got, http.StatusOK, body)
	}
	usageOut2, err := b.c.ProxyUsage(api.ProxyUsageIn{SessionID: topupOut.ID})
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if usageOut2.Usage <= usageOut1.Usage {
		t.Errorf("%+v %+v", usageOut2, usageOut1)
	}
}

func TestProxyTopupETH(t *testing.T) {
	t.Parallel()
	b := newBackend(t, nil)
	t.Cleanup(b.Close)

	// Send money.
	const usageLimit = 1e6
	amount := big.NewInt(usageLimit * api.ProxyPriceETHWeiPerByte)
	txid := ethTransfer(b.s.C.ETHAddr, b.ethDevAcc, amount)
	sig := ethSign(b.ethDevAcc, txid.Bytes())

	// Top up.
	topupIn := api.ProxyTopupIn{Method: api.MethodETH, PaymentTx: txid.Hex(), Signature: sig}
	topupOut, err := b.c.ProxyTopup(topupIn)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if !(topupOut.UsageLimit == usageLimit && topupOut.Usage == 0) {
		t.Errorf("%+v", topupOut)
	}
}

func TestProxyNonPublicDsts(t *testing.T) {
	b := newBackend(t, nil)
	t.Cleanup(b.Close)

	loopbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "reached")
	}))
	t.Cleanup(loopbackSrv.Close)

	proxyAddr := b.hs.Listener.Addr().String()
	xmrPort := strings.Split(b.s.C.XMR, ":")[1]

	tests := []struct {
		Dst string
	}{
		{Dst: b.s.C.XMR},
		{Dst: "localhost:" + xmrPort},
		{Dst: loopbackSrv.Listener.Addr().String()},
	}
	for i, test := range tests {
		t.Run(fmt.Sprintf("%d", i), func(t *testing.T) {
			t.Parallel()
			// Send money.
			const usageLimit = 1e9
			amount := monero.Piconero(usageLimit * api.ProxyPriceXMRPicoPerByte)
			txid := transfer(b.s.C.XMR, backendconfig.Default.TestXMR1, amount)
			// Top up.
			topupIn := api.ProxyTopupIn{Method: api.MethodXMR, PaymentTx: txid}
			topupOut, err := b.c.ProxyTopup(topupIn)
			if err != nil {
				t.Fatalf("%+v", err)
			}

			code, got, err := useProxy(proxyAddr, topupOut.ID, test.Dst)
			if err != nil || code != http.StatusBadGateway {
				t.Errorf("%s: got %d %q %v want %d", test.Dst, code, got, err, http.StatusBadGateway)
			}
			code, got, err = useHTTPProxy(proxyAddr, topupOut.ID, "http://"+test.Dst)
			if err != nil || code != http.StatusBadGateway {
				t.Errorf("%s: got %d %q %v want %d", test.Dst, code, got, err, http.StatusBadGateway)
			}
		})
	}
}

func useProxy(proxyAddr, sessionID, targetHost string) (int, string, error) {
	// Connect to proxy.
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	br := bufio.NewReader(conn)

	// Do a CONNECT request.
	proxyAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(sessionID+":"))
	connectReq := fmt.Sprintf("CONNECT %s HTTP/1.1\nHost: %s\nProxy-Authorization: %s\n\n", targetHost, targetHost, proxyAuth)
	if _, err := io.WriteString(conn, connectReq); err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	connectResp, err := http.ReadResponse(br, nil)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	if connectResp.StatusCode != http.StatusOK {
		b, err := io.ReadAll(connectResp.Body)
		if err != nil {
			return 0, "", errors.Wrap(err, "")
		}
		return connectResp.StatusCode, string(b), nil
	}

	// Do a request to target through the proxy.
	req, err := http.NewRequest(http.MethodGet, "http://"+targetHost+"/", nil)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	req.Close = true
	if err := req.Write(conn); err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}

	// Wait till the proxy http.Handler has returned, so that we can be sure usage has been recorded.
	// This is achieved by waiting for the connection to be closed, since this only happens when a http.Handler has returned.
	if _, err := io.Copy(io.Discard, br); err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	return resp.StatusCode, string(b), nil
}

func useHTTPProxy(proxyAddr, sessionID, targetURL string) (int, string, error) {
	// Send an absolute-form request to the proxy.
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	br := bufio.NewReader(conn)
	req, err := http.NewRequest(http.MethodGet, targetURL+"/", nil)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	req.Close = true
	req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(sessionID+":")))
	if err := req.WriteProxy(conn); err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", errors.Wrap(err, "")
	}

	// Wait till the proxy http.Handler has returned, so that we can be sure usage has been recorded.
	if _, err := io.Copy(io.Discard, br); err != nil {
		return 0, "", errors.Wrap(err, "")
	}
	return resp.StatusCode, string(b), nil
}

func dialerAllowing(allowed string) net.Dialer {
	d := publicdialer.NewPublicDialer()
	control := d.Control
	d.Control = func(network, address string, c syscall.RawConn) error {
		if address == allowed {
			return nil
		}
		return control(network, address, c)
	}
	return d
}
